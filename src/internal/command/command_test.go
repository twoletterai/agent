package command

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func check(t *testing.T, block, allow []string, allowed, refused []string) {
	t.Helper()
	rules, err := NewRules(block, allow)
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range allowed {
		if err := rules.Check(line); err != nil {
			t.Errorf("%s: %v", line, err)
		}
	}
	for _, line := range refused {
		if rules.Check(line) == nil {
			t.Errorf("%s: allowed", line)
		}
	}
}

func TestNoRulesAllowsAnything(t *testing.T) {
	check(t, nil, nil, []string{"rm -rf /tmp/x", "if then"}, nil)
}

func TestBlock(t *testing.T) {
	check(t, []string{`\bkubectl\b.*\bsecrets?\b`, `^rm -rf`}, nil,
		[]string{"kubectl get pods", "ls; echo done", "rm file"},
		[]string{
			"kubectl get secret db",
			"kubectl get pods && kubectl -n x get secrets",
			`k"ube"ctl get sec'ret'`,
			`kube\ctl get secret`,
			`k$'\x75'bectl get secret`,
			"kubectl get {secret,}",
			"kubectl \\\n get secret",
			"echo $(kubectl get secret)",
			"diff <(kubectl get secret) x",
			`sh -c "kube""ctl get secret"`,
			`sudo bash -ec 'k"u"bectl get secret'`,
			`eval 'kube"ctl" get' secret`,
			"cd / && rm -rf x",
			"if true; then rm -rf x; fi",
			"f() { rm -rf x; }; f",
			"rm   -rf x",
			"if then", // cannot be parsed, so cannot be checked
		})
}

func TestAllow(t *testing.T) {
	check(t, nil, []string{`git (status|log|diff)( [^>]*)?`, `ls( .*)?`, `echo [^>]*`},
		[]string{"git status", "git log -3 | ls", "ls -la && git diff", "echo $HOME"},
		[]string{
			"git push",
			"git status; rm x",
			"git status\nrm x",
			"git log $(rm x)",
			"git log `rm x`",
			"git diff > out",
			"echo x >> ~/.bashrc",
			"{ ls; } > out",
			"GIT_PAGER=evil git log",
			"$X status",
			"/tmp/git status",
			"sudo git status",
			"sh -c 'git status'",
			"export PATH=/tmp",
			"PATH=/tmp",
			"ls & rm x",
		})
}

func TestBlockWinsOverAllow(t *testing.T) {
	check(t, []string{"push"}, []string{"git .*"}, []string{"git status"}, []string{"git push"})
}

func TestBadPatterns(t *testing.T) {
	for _, pattern := range []string{"(", "a)|(b"} {
		if _, err := NewRules([]string{pattern}, nil); err == nil {
			t.Errorf("block %q accepted", pattern)
		}
		if _, err := NewRules(nil, []string{pattern}); err == nil {
			t.Errorf("allow %q accepted", pattern)
		}
	}
}

func runner(t *testing.T, block ...string) *Runner {
	rules, err := NewRules(block, nil)
	if err != nil {
		t.Fatal(err)
	}
	// pwd prints the real path, and on a Mac the temporary folder is a symlink.
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return &Runner{Rules: rules, Dir: dir, HideEnv: []string{"MY_SECRET"}}
}

func TestRun(t *testing.T) {
	t.Setenv("MY_SECRET", "hunter2")
	t.Setenv("OTHER", "yes")
	r := runner(t, "forbidden")
	for line, want := range map[string]string{
		"echo out; echo err >&2; exit 3":  "out\nerr\n[exit code 3]",
		"echo [$MY_SECRET] $OTHER":        "[] yes\n[exit code 0]",
		"pwd":                             r.Dir + "\n[exit code 0]",
		"sleep 30 >/dev/null 2>&1 & echo": "\n[exit code 0]",
	} {
		if got, err := r.Run(context.Background(), line, "", time.Minute); err != nil || got != want {
			t.Errorf("%s: %q, %v", line, got, err)
		}
	}
	if _, err := r.Run(context.Background(), "touch ran; echo forbidden", "", time.Minute); err == nil {
		t.Error("blocked command ran")
	}
	if _, err := os.Stat(filepath.Join(r.Dir, "ran")); err == nil {
		t.Error("part of a blocked command ran")
	}
}

func TestRunLimits(t *testing.T) {
	r := runner(t)
	got, err := r.Run(context.Background(), "echo start; (sleep 1; touch late) & wait", "", 200*time.Millisecond)
	if err != nil || !strings.HasPrefix(got, "start\n[stopped") {
		t.Errorf("timeout: %q %v", got, err)
	}
	time.Sleep(1200 * time.Millisecond)
	if _, err := os.Stat(filepath.Join(r.Dir, "late")); err == nil {
		t.Error("a child outlived the timeout")
	}

	got, _ = r.Run(context.Background(), "echo first; head -c 1000000 /dev/zero | tr '\\0' x; echo; echo last", "", time.Minute)
	if len(got) > maxOutput+200 || !strings.HasPrefix(got, "first") || !strings.Contains(got, "bytes left out") ||
		!strings.HasSuffix(got, "last\n[exit code 0]") {
		t.Errorf("long output: %d bytes", len(got))
	}

	ctx, cancel := context.WithCancel(context.Background())
	time.AfterFunc(100*time.Millisecond, cancel)
	if _, err := r.Run(ctx, "sleep 30", "", time.Minute); err != context.Canceled {
		t.Errorf("interrupt: %v", err)
	}
}
