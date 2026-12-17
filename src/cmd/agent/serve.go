package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/llm"
	"github.com/twoletterai/agent/src/internal/server"
	"github.com/twoletterai/agent/src/internal/session"
	"github.com/twoletterai/agent/src/internal/toolpkg"
	"github.com/twoletterai/agent/src/internal/tools"
)

// serve runs the agent until it gets SIGINT or SIGTERM.
func serve(cfg *config.Config, log *slog.Logger) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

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

	handler := &server.Server{
		Hub:    hub,
		Tools:  toolset.registry,
		Models: models,
		Token:  cfg.Token,
		Log:    log,
	}
	if cfg.Token == "" {
		log.Warn("no client token set; only local connections are accepted", "env", cfg.TokenEnv)
	}
	log.Info("listening",
		"addr", cfg.Listen,
		"models", models.Names(),
		"default_model", models.Default(),
		"tools", len(toolset.registry.List()))
	return listen(ctx, cfg.Listen, handler.Handler())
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

// listen serves HTTP on addr until ctx ends, then shuts down, giving open
// requests a few seconds to finish.
func listen(ctx context.Context, addr string, handler http.Handler) error {
	srv := &http.Server{
		Addr:              addr,
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		srv.Shutdown(shutdownCtx)
	}()

	err := srv.ListenAndServe()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
