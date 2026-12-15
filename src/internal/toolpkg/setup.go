package toolpkg

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// SetupScript returns the path and contents of the package's setup script,
// or "" if it has none.
func (p *Package) SetupScript() (string, string, error) {
	if p.Setup == "" {
		return "", "", nil
	}
	path := filepath.Join(p.Dir, filepath.Clean("/"+p.Setup))
	b, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	return path, string(b), nil
}

// RunSetup runs the setup script with the package's environment. Callers must
// have shown the script to a person and had it approved first.
func (p *Package) RunSetup(ctx context.Context) error {
	path, _, err := p.SetupScript()
	if err != nil {
		return err
	}
	if path == "" {
		return fmt.Errorf("tool package %s has no setup script", p.Name)
	}
	cmd := exec.CommandContext(ctx, "sh", path)
	cmd.Dir = p.Dir
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	cmd.Env = append(os.Environ(), "TOOL_DIR="+p.Dir)
	return cmd.Run()
}
