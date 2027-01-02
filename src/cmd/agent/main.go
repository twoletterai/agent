// Command agent runs the edge agent server.
//
//	agent [-config agent.yaml]                     serve (serve.go)
//	agent [-config agent.yaml] tool list           list the tool packages found (toolcmd.go)
//	agent [-config agent.yaml] tool setup NAME     show and run a tool package's setup script
//	agent [-config agent.yaml] plugin list|setup   the same for plugins
//	agent [-config agent.yaml] check 'COMMAND'     say whether the command lists let COMMAND run
//	agent -version                                 print the version
//
// Without -config it uses agent.yaml in the current folder, or else the one
// in ~/.config/agent, or else the defaults.
package main

import (
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"

	"github.com/twoletterai/agent/src/internal/command"
	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/paths"
)

// version is set when a release is built (scripts/build.sh).
var version = "dev"

func main() {
	configPath := flag.String("config", "", "path to agent.yaml (default: ./agent.yaml, then ~/.config/agent/agent.yaml)")
	showVersion := flag.Bool("version", false, "print the version and exit")
	flag.Parse()
	if *showVersion {
		fmt.Println("agent", version)
		return
	}
	if *configPath == "" {
		*configPath = findConfig()
	}

	cfg, err := config.Load(*configPath)
	if err != nil {
		fail(err)
	}

	name := "serve"
	args := flag.Args()
	if len(args) > 0 {
		name, args = args[0], args[1:]
	}

	switch name {
	case "serve":
		log := slog.New(slog.NewTextHandler(os.Stderr, nil))
		if err := serve(cfg, log); err != nil {
			fail(err)
		}
	case "tool":
		toolCommand(cfg, args)
	case "plugin":
		pluginCommand(cfg, args)
	case "check":
		checkCommand(cfg, args)
	default:
		fail(fmt.Errorf("unknown command %q", name))
	}
}

// findConfig returns the first config file there is, or "".
func findConfig() string {
	candidates := []string{"agent.yaml"}
	if dir, err := paths.ConfigDir(); err == nil {
		candidates = append(candidates, filepath.Join(dir, "agent.yaml"))
	}
	for _, path := range candidates {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// checkCommand runs `agent check`, for trying out the command lists. It
// does not run the command.
func checkCommand(cfg *config.Config, args []string) {
	if len(args) != 1 {
		fail(errors.New("usage: agent check 'COMMAND'"))
	}
	rules, err := command.NewRules(cfg.Commands.Block, cfg.Commands.Allow)
	if err != nil {
		fail(err)
	}
	if err := rules.Check(args[0]); err != nil {
		fail(err)
	}
	fmt.Println("allowed")
}

// fail prints err and exits.
func fail(err error) {
	fmt.Fprintln(os.Stderr, "agent:", err)
	os.Exit(1)
}
