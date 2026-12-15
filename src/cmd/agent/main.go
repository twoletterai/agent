// Command agent runs the edge agent server.
//
//	agent [-config agent.yaml]                     serve
//	agent [-config agent.yaml] tool list           list tool packages found
//	agent [-config agent.yaml] tool setup NAME     show and run a tool package's setup script
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"

	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/server"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/toolpkg"
	"github.com/twoletterai/agent/src/internal/tools"
)

func main() {
	cfgPath := flag.String("config", "", "path to agent.yaml (default: agent.yaml if present)")
	flag.Parse()
	if *cfgPath == "" {
		if _, err := os.Stat("agent.yaml"); err == nil {
			*cfgPath = "agent.yaml"
		}
	}
	log := slog.New(slog.NewTextHandler(os.Stderr, nil))

	cfg, err := config.Load(*cfgPath)
	if err != nil {
		fail(err)
	}

	args := flag.Args()
	if len(args) > 0 && args[0] == "tool" {
		toolCmd(cfg, args[1:])
		return
	}
	if len(args) > 0 && args[0] != "serve" {
		fail(fmt.Errorf("unknown command %q", args[0]))
	}
	if err := serve(cfg, log); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, "agent:", err)
	os.Exit(1)
}

func serve(cfg *config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	reg := tools.NewRegistry()

	mem, err := tools.NewMemory(cfg.MemoryDir)
	if err != nil {
		return err
	}
	if err := reg.Add(mem.Tools()...); err != nil {
		return err
	}

	var fsys *tools.FS
	if len(cfg.Files) > 0 {
		fsys, err = tools.NewFS(cfg.Files, cfg.MaxReadBytes)
		if err != nil {
			return err
		}
		if err := reg.Add(tools.FileTools(fsys)...); err != nil {
			return err
		}
	}

	pkgs, err := toolpkg.LoadAll(cfg.Tools.Dir, cfg.Tools.Enabled)
	if err != nil {
		return err
	}
	for _, p := range pkgs {
		ts, err := p.Start(ctx, log)
		if err != nil {
			return err
		}
		if err := reg.Add(ts...); err != nil {
			return err
		}
		defer p.Close()
		log.Info("tool package loaded", "package", p.Name, "kind", p.Kind, "tools", len(ts))
	}

	models, err := llm.NewModels(cfg.Models, cfg.DefaultModel)
	if err != nil {
		return err
	}

	agent := &session.Agent{
		Models:    models,
		Tools:     reg,
		MaxSteps:  cfg.MaxSteps,
		MaxEvents: cfg.MaxEvents,
		System:    func() string { return systemPrompt(cfg, mem, fsys, pkgs) },
	}
	var store *session.Store
	if cfg.SessionsDir != "" {
		if store, err = session.OpenStore(cfg.SessionsDir); err != nil {
			return err
		}
	}
	hub := session.NewHub(agent, store)
	defer hub.Close()
	loaded, errs := hub.Restore()
	for _, err := range errs {
		log.Warn("could not load saved session", "err", err)
	}
	if store != nil {
		log.Info("sessions saved to disk", "dir", cfg.SessionsDir, "restored", loaded)
	} else {
		log.Info("sessions kept in memory only")
	}

	if cfg.Token == "" {
		log.Warn("no client token set; only local connections are accepted", "env", cfg.TokenEnv)
	}
	srv := &http.Server{
		Addr:              cfg.Listen,
		Handler:           (&server.Server{Hub: hub, Tools: reg, Models: models, Token: cfg.Token, Log: log}).Handler(),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdown, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdown)
	}()
	log.Info("listening", "addr", cfg.Listen, "models", models.Names(), "default_model", models.Default(), "tools", len(reg.List()))
	if err := srv.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func systemPrompt(cfg *config.Config, mem *tools.Memory, fsys *tools.FS, pkgs []*toolpkg.Package) string {
	host, _ := os.Hostname()
	var b strings.Builder
	fmt.Fprintf(&b, `You are an agent running on the machine %q (%s/%s). People and programs send you requests over a connection; your text replies are streamed back to them.

New messages can arrive while you work. They appear in your input marked as new; take them into account before continuing, and change course if they ask you to.

You have your own memory directory, which persists between sessions. Save what you learn about this machine, its data and how to reach its backends, so later sessions start from it.`, host, runtime.GOOS, runtime.GOARCH)

	if fsys != nil {
		b.WriteString("\n\nYou can access these paths with the file tools:")
		for _, r := range fsys.Roots() {
			mode := "read-only"
			if r.Write {
				mode = "read-write"
			}
			fmt.Fprintf(&b, "\n- %s (%s)", r.Path, mode)
		}
	}

	for _, p := range pkgs {
		if p.InstructionsText == "" {
			continue
		}
		fmt.Fprintf(&b, "\n\n<tool_package name=%q>\n%s\n</tool_package>", p.Name, strings.TrimSpace(p.InstructionsText))
	}

	if cfg.SystemPrompt != "" {
		b.WriteString("\n\n" + strings.TrimSpace(cfg.SystemPrompt))
	}

	if idx := mem.Index(); idx != "" {
		fmt.Fprintf(&b, "\n\n<memory file=%q>\n%s\n</memory>", tools.IndexFile, strings.TrimSpace(idx))
	}
	return b.String()
}

func toolCmd(cfg *config.Config, args []string) {
	if len(args) == 0 {
		fail(errors.New("usage: agent tool list | agent tool setup NAME [-yes]"))
	}
	switch args[0] {
	case "list":
		entries, _ := os.ReadDir(cfg.Tools.Dir)
		enabled := map[string]bool{}
		for _, n := range cfg.Tools.Enabled {
			enabled[n] = true
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			p, err := toolpkg.Load(filepath.Join(cfg.Tools.Dir, e.Name()))
			if err != nil {
				fmt.Printf("%-16s INVALID: %v\n", e.Name(), err)
				continue
			}
			state := "disabled"
			if enabled[p.Name] {
				state = "enabled"
			}
			fmt.Printf("%-16s %-12s %-9s %s\n", p.Name, p.Kind, state, p.Description)
		}

	case "setup":
		fs := flag.NewFlagSet("setup", flag.ExitOnError)
		yes := fs.Bool("yes", false, "run without asking")
		if len(args) < 2 {
			fail(errors.New("usage: agent tool setup NAME [-yes]"))
		}
		name := args[1]
		fs.Parse(args[2:])
		p, err := toolpkg.Load(filepath.Join(cfg.Tools.Dir, name))
		if err != nil {
			fail(err)
		}
		path, script, err := p.SetupScript()
		if err != nil {
			fail(err)
		}
		if path == "" {
			fmt.Printf("tool package %s has no setup script\n", p.Name)
			return
		}
		fmt.Printf("Setup script for tool package %s (%s):\n\n%s\n", p.Name, path, script)
		if !*yes {
			fmt.Print("Run it on this machine? [y/N] ")
			line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
			if strings.ToLower(strings.TrimSpace(line)) != "y" {
				fmt.Println("not run")
				return
			}
		}
		if err := p.RunSetup(context.Background()); err != nil {
			fail(err)
		}

	default:
		fail(fmt.Errorf("unknown tool command %q", args[0]))
	}
}
