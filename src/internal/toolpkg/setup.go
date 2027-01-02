package toolpkg

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
)

// SetupScript returns the path and content of the package's setup
// script. path is "" if the package has none.
func (p *Package) SetupScript() (path, content string, err error) {
	if p.Setup == "" {
		return "", "", nil
	}
	// Cleaning "/"+name keeps the path inside the package folder.
	path = filepath.Join(p.Dir, filepath.Clean("/"+p.Setup))
	data, err := os.ReadFile(path)
	if err != nil {
		return "", "", err
	}
	return path, string(data), nil
}

// RunSetup runs the setup script with sh, in the package folder, with the
// agent's environment plus TOOL_DIR (the package folder). Callers must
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
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Env = append(os.Environ(), "TOOL_DIR="+p.Dir)
	return cmd.Run()
}
