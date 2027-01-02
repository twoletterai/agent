package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/twoletterai/agent/src/internal/config"
	"github.com/twoletterai/agent/src/internal/toolpkg"
)

const toolUsage = "usage: agent tool|plugin list | agent tool|plugin setup NAME [-yes]"

// toolCommand runs `agent tool ...`.
func toolCommand(cfg *config.Config, args []string) {
	packageCommand(cfg.Tools.Dir, cfg.Tools.Enabled, args)
}

// pluginCommand runs `agent plugin ...`.
func pluginCommand(cfg *config.Config, args []string) {
	var enabled []string
	for _, p := range cfg.Plugins.Enabled {
		enabled = append(enabled, p.Name)
	}
	packageCommand(cfg.Plugins.Dir, enabled, args)
}

// packageCommand lists or sets up the packages in dir.
func packageCommand(dir string, enabled, args []string) {
	if len(args) == 0 {
		fail(errors.New(toolUsage))
	}
	switch args[0] {
	case "list":
		listPackages(dir, enabled)
	case "setup":
		if len(args) < 2 {
			fail(errors.New(toolUsage))
		}
		setupPackage(dir, args[1], args[2:])
	default:
		fail(fmt.Errorf("unknown command %q; %s", args[0], toolUsage))
	}
}

// listPackages prints every package folder in dir, and
// whether it is enabled.
func listPackages(dir string, enabled []string) {
	entries, _ := os.ReadDir(dir)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pkg, err := toolpkg.Load(filepath.Join(dir, entry.Name()))
		if err != nil {
			fmt.Printf("%-16s INVALID: %v\n", entry.Name(), err)
			continue
		}
		state := "disabled"
		if slices.Contains(enabled, pkg.Name) {
			state = "enabled"
		}
		fmt.Printf("%-16s %-12s %-9s %s\n", pkg.Name, pkg.Kind, state, pkg.Description)
	}
}

// setupPackage shows a package's setup script and runs it once the
// user agrees (or straight away with -yes).
func setupPackage(dir, name string, args []string) {
	flags := flag.NewFlagSet("setup", flag.ExitOnError)
	yes := flags.Bool("yes", false, "run without asking")
	flags.Parse(args)

	pkg, err := toolpkg.Load(filepath.Join(dir, name))
	if err != nil {
		fail(err)
	}
	path, script, err := pkg.SetupScript()
	if err != nil {
		fail(err)
	}
	if path == "" {
		fmt.Printf("%s has no setup script\n", pkg.Name)
		return
	}

	fmt.Printf("Setup script for %s (%s):\n\n%s\n", pkg.Name, path, script)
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
