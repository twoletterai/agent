// Command agent runs the edge agent server.
//
//	agent [-config agent.yaml]                     serve (serve.go)
//	agent [-config agent.yaml] tool list           list the tool packages found (toolcmd.go)
//	agent [-config agent.yaml] tool setup NAME     show and run a tool package's setup script
//	agent [-config agent.yaml] plugin list|setup   the same for plugins
package main

import (
	"flag"
	"fmt"
	"log/slog"
	"os"

	"github.com/twoletterai/agent/src/internal/config"
)

func main() {
	configPath := flag.String("config", "", "path to agent.yaml (default: agent.yaml if present)")
	flag.Parse()
	if *configPath == "" {
		if _, err := os.Stat("agent.yaml"); err == nil {
			*configPath = "agent.yaml"
		}
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fail(err)
	}

	command := "serve"
	args := flag.Args()
	if len(args) > 0 {
		command, args = args[0], args[1:]
	}

	switch command {
	case "serve":
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if err := serve(cfg, log); err != nil {
			fail(err)
		}
	case "tool":
		toolCommand(cfg, args)
	case "plugin":
		pluginCommand(cfg, args)
	default:
		fail(fmt.Errorf("unknown command %q", command))
	}
}

// fail prints err and exits.
func fail(err error) {
	fmt.Fprintln(os.Stderr, "agent:", err)
	os.Exit(1)
}
