package main

import (
	"context"
	"log/slog"
	"net"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/twoletterai/agent/src/internal/auth"
	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/plugin"
	"github.com/twoletterai/agent/src/internal/randfile"
	"github.com/twoletterai/agent/src/internal/server"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/toolpkg"
	"github.com/twoletterai/agent/src/internal/tools"
	"github.com/twoletterai/agent/src/pkg/protocol"
)

// serve runs the agent until it gets SIGINT or SIGTERM.
func serve(cfg *config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// First, so a second copy of this agent stops here, before it touches
	// the saved sessions.
	listener, err := net.Listen("tcp", cfg.Listen)
	if err != nil {
		return err
	}
	defer listener.Close()

	toolset, err := loadTools(ctx, cfg, log)
	if err != nil {
		return err
	}
	defer toolset.close()

	models, err := llm.NewModels(cfg.Models, cfg.DefaultModel)
	if err != nil {
		return err
	}

	agent := &session.Agent{
		Models:    models,
		Tools:     toolset.registry,
		MaxSteps:  cfg.MaxSteps,
		MaxEvents: cfg.MaxEvents,
		System: func() string {
			return systemPrompt(cfg, toolset)
		},
	}
	hub, err := openSessions(cfg, agent, log)
	if err != nil {
		return err
	}
	defer hub.Close()

	id, _, err := randfile.LoadOrCreate(cfg.IDFile, 8)
	if err != nil {
		return err
	}
	token, err := clientToken(cfg, log)
	if err != nil {
		return err
	}
	addr := listener.Addr().(*net.TCPAddr)
	if !addr.IP.IsLoopback() {
		log.Warn("other machines can connect, and traffic is not encrypted; use a VPN or a TLS proxy", "addr", addr)
	}

	for _, p := range cfg.Plugins.Enabled {
		running, err := plugin.Start(cfg.Plugins.Dir, p, localURL(addr), log)
		if err != nil {
			return err
		}
		defer running.Close()
		log.Info("plugin started", "plugin", p.Name)
	}

	api := &server.Server{
		Agent:  protocol.Agent{ID: id, Name: cfg.Name, Computer: cfg.Computer},
		Hub:    hub,
		Tools:  toolset.registry,
		Models: models,
		Token:  token,
		Log:    log,
	}
	log.Info("listening",
		"name", cfg.Name,
		"computer", cfg.Computer,
		"url", "ws://"+addr.String(),
		"models", models.Names(),
		"default_model", models.Default(),
		"tools", len(toolset.registry.List()))
	return api.Serve(ctx, listener)
}

// clientToken is $AGENT_TOKEN, or else the one in the token file, which is
// made if there is none.
func clientToken(cfg *config.Config, log *slog.Logger) (auth.Token, error) {
	if cfg.Token != "" {
		return auth.NewToken(cfg.Token)
	}
	token, created, err := randfile.LoadOrCreate(cfg.TokenFile, 32)
	if err != nil {
		return auth.Token{}, err
	}
	if created {
		log.Info("made a client token", "file", cfg.TokenFile)
	}
	return auth.NewToken(token)
}

// localURL is where programs on this machine reach the agent.
func localURL(addr *net.TCPAddr) string {
	host := addr.IP
	if host.IsUnspecified() { // listening on every interface
		host = net.IPv4(127, 0, 0, 1)
	}
	return "ws://" + net.JoinHostPort(host.String(), strconv.Itoa(addr.Port))
}

// toolset is every tool the model can call, and what they were built
// from (the system prompt describes some of it).
type toolset struct {
	registry *tools.Registry
	memory   *tools.Memory
	files    *tools.FS // nil when no file paths are allowed
	packages []*toolpkg.Package
}

// loadTools builds the built-in tools and starts the enabled tool
// packages.
func loadTools(ctx context.Context, cfg *config.Config, log *slog.Logger) (*toolset, error) {
	ts := &toolset{registry: tools.NewRegistry()}

	var err error
	if ts.memory, err = tools.NewMemory(cfg.MemoryDir); err != nil {
		return nil, err
	}
	if err := ts.registry.Add(ts.memory.Tools()...); err != nil {
		return nil, err
	}

	if len(cfg.Files) > 0 {
		if ts.files, err = tools.NewFS(cfg.Files, cfg.MaxReadBytes); err != nil {
			return nil, err
		}
		if err := ts.registry.Add(tools.FileTools(ts.files)...); err != nil {
			return nil, err
		}
	}

	packages, err := toolpkg.LoadAll(cfg.Tools.Dir, cfg.Tools.Enabled)
	if err != nil {
		return nil, err
	}
	for _, pkg := range packages {
		pkgTools, err := pkg.Start(ctx, log)
		if err != nil {
			ts.close()
			return nil, err
		}
		ts.packages = append(ts.packages, pkg)
		if err := ts.registry.Add(pkgTools...); err != nil {
			ts.close()
			return nil, err
		}
		log.Info("tool package loaded", "package", pkg.Name, "kind", pkg.Kind, "tools", len(pkgTools))
	}
	return ts, nil
}

// close stops the tool package processes.
func (ts *toolset) close() {
	for _, pkg := range ts.packages {
		pkg.Close()
	}
}

// openSessions makes the session hub and, if sessions are saved, loads
// the saved ones.
func openSessions(cfg *config.Config, agent *session.Agent, log *slog.Logger) (*session.Hub, error) {
	if cfg.SessionsDir == "" {
		log.Info("sessions kept in memory only")
		return session.NewHub(agent, nil), nil
	}

	store, err := session.OpenStore(cfg.SessionsDir)
	if err != nil {
		return nil, err
	}
	hub := session.NewHub(agent, store)
	restored, errs := hub.Restore()
	for _, err := range errs {
		log.Warn("could not load saved session", "err", err)
	}
	log.Info("sessions saved to disk", "dir", cfg.SessionsDir, "restored", restored)
	return hub, nil
}
