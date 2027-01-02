// Command hostinfo is an example MCP tool package. It tells the agent about
// the machine it runs on. Build it with `make examples`.
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"syscall"

	"github.com/twoletterai/agent/src/pkg/mcp"
)

func main() {
	s := &mcp.Server{
		Name:    "hostinfo",
		Version: "0.1.0",
		Tools: []mcp.ServerTool{
			{
				Tool: mcp.Tool{
					Name:        "host_info",
					Description: "Hostname, OS, CPU count and Go runtime of this machine.",
					InputSchema: json.RawMessage(`{"type":"object","properties":{}}`),
				},
				Handler: func(ctx context.Context, _ json.RawMessage) (string, error) {
					host, _ := os.Hostname()
					return fmt.Sprintf("hostname: %s\nos: %s\narch: %s\ncpus: %d", host, runtime.GOOS, runtime.GOARCH, runtime.NumCPU()), nil
				},
			},
			{
				Tool: mcp.Tool{
					Name:        "disk_free",
					Description: "Free and total space of the filesystem holding a path.",
					InputSchema: json.RawMessage(`{"type":"object","properties":{"path":{"type":"string","description":"Any path on the filesystem"}},"required":["path"]}`),
				},
				Handler: func(ctx context.Context, args json.RawMessage) (string, error) {
					var a struct {
						Path string `json:"path"`
					}
					if err := json.Unmarshal(args, &a); err != nil {
						return "", err
					}
					var st syscall.Statfs_t
					if err := syscall.Statfs(a.Path, &st); err != nil {
						return "", err
					}
					gb := func(blocks uint64) float64 { return float64(blocks) * float64(st.Bsize) / 1e9 }
					return fmt.Sprintf("free: %.1f GB of %.1f GB", gb(st.Bavail), gb(st.Blocks)), nil
				},
			},
		},
	}
	if err := s.Serve(context.Background(), os.Stdin, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
