// Package paths says where the agent keeps its files by default.
package paths

import (
	"os"
	"path/filepath"
	"strings"
)

// ConfigDir is ~/.config/agent, on every system. $XDG_CONFIG_HOME replaces
// ~/.config if set.
func ConfigDir() (string, error) {
	base := os.Getenv("XDG_CONFIG_HOME")
	if !filepath.IsAbs(base) { // the XDG standard says to ignore a relative one
		home, err := os.UserHomeDir()
		if err != nil {
			return "", err
		}
		base = filepath.Join(home, ".config")
	}
	return filepath.Join(base, "agent"), nil
}

// TokenFile is where the agent with this name keeps its client token.
func TokenFile(agentName string) (string, error) {
	dir, err := ConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "tokens", agentName), nil
}

// ExpandHome replaces a leading ~ with the home folder.
func ExpandHome(path string) string {
	if path != "~" && !strings.HasPrefix(path, "~/") {
		return path
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return path
	}
	return filepath.Join(home, path[1:])
}
