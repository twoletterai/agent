package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/toolpkg"
)

const toolUsage = "usage: agent tool list | agent tool setup NAME [-yes]"

// toolCommand runs `agent tool ...`.
func toolCommand(cfg *config.Config, args []string) {
	if len(args) == 0 {
		fail(errors.New(toolUsage))
	}
	switch args[0] {
	case "list":
		listToolPackages(cfg)
	case "setup":
		if len(args) < 2 {
			fail(errors.New(toolUsage))
		}
		setupToolPackage(cfg, args[1], args[2:])
	default:
		fail(fmt.Errorf("unknown tool command %q; %s", args[0], toolUsage))
	}
}

// listToolPackages prints every package folder in the tools folder, and
// whether it is enabled.
func listToolPackages(cfg *config.Config) {
	enabled := map[string]bool{}
	for _, name := range cfg.Tools.Enabled {
		enabled[name] = true
	}

	entries, _ := os.ReadDir(cfg.Tools.Dir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkg, err := toolpkg.Load(filepath.Join(cfg.Tools.Dir, entry.Name()))
		if err != nil {
			fmt.Printf("%-16s INVALID: %v\n", entry.Name(), err)
			continue
		}
		state := "disabled"
		if enabled[pkg.Name] {
			state = "enabled"
		}
		fmt.Printf("%-16s %-12s %-9s %s\n", pkg.Name, pkg.Kind, state, pkg.Description)
	}
}

// setupToolPackage shows a package's setup script and runs it once the
// user agrees (or straight away with -yes).
func setupToolPackage(cfg *config.Config, name string, args []string) {
	flags := flag.NewFlagSet("setup", flag.ExitOnError)
	yes := flags.Bool("yes", false, "run without asking")
	flags.Parse(args)

	pkg, err := toolpkg.Load(filepath.Join(cfg.Tools.Dir, name))
	if err != nil {
		fail(err)
	}
	path, script, err := pkg.SetupScript()
	if err != nil {
		fail(err)
	}
	if path == "" {
		fmt.Printf("tool package %s has no setup script\n", pkg.Name)
		return
	}

	fmt.Printf("Setup script for tool package %s (%s):\n\n%s\n", pkg.Name, path, script)
	if !*yes && !confirm("Run it on this machine?") {
		fmt.Println("not run")
		return
	}
	if err := pkg.RunSetup(context.Background()); err != nil {
		fail(err)
	}
}

// confirm asks a yes/no question on the terminal. Only "y" is yes.
func confirm(question string) bool {
	fmt.Print(question + " [y/N] ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	return strings.ToLower(strings.TrimSpace(answer)) == "y"
}
