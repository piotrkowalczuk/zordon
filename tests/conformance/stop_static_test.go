package conformance_test

import (
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zordontest"
)

func TestStop_brokenAlphasfileNotRunning(t *testing.T) {
	cases := map[string]struct {
		args []string
	}{
		"human": {args: []string{"stop"}},
		"agent": {args: []string{"--agent", "stop"}},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := zordontest.NewProject(t)
			p.WriteFile("Alphasfile", `service "go" "svc1" { unclosed`)

			res := p.Zordon(c.args...).Run(t)
			if res.ExitCode != 0 {
				t.Fatalf("zordon %s: exit %d, want 0\nstdout: %s\nstderr: %s",
					strings.Join(c.args, " "), res.ExitCode, res.Stdout, res.Stderr)
			}
			if res.Stdout != "" {
				t.Errorf("zordon %s: stdout = %q, want empty", strings.Join(c.args, " "), res.Stdout)
			}
			if !strings.Contains(res.Stderr, "alpha is not running") {
				t.Errorf("zordon %s: stderr = %q, want %q", strings.Join(c.args, " "), res.Stderr, "alpha is not running")
			}
		})
	}
}

func TestStop_noAlphasfileNotRunning(t *testing.T) {
	p := zordontest.NewProject(t)

	res := p.Zordon("stop").Run(t)
	if res.ExitCode != 1 {
		t.Fatalf("zordon stop without Alphasfile: exit %d, want 1\nstdout: %s\nstderr: %s",
			res.ExitCode, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Errorf("zordon stop without Alphasfile: stdout = %q, want empty", res.Stdout)
	}
	if !strings.Contains(res.Stderr, invocation.ErrNoAlphasfile.Error()) {
		t.Errorf("zordon stop without Alphasfile: stderr = %q, want %q", res.Stderr, invocation.ErrNoAlphasfile.Error())
	}
}

func TestStop_deletedAlphasfileWithMainStateDir(t *testing.T) {
	p := zordontest.NewProject(t)
	p.MkdirAll(filepath.Join("workspaces", "main"))

	res := p.Zordon("stop").Run(t)
	if res.ExitCode != 0 {
		t.Fatalf("zordon stop with deleted Alphasfile and workspaces/main: exit %d, want 0\nstdout: %s\nstderr: %s",
			res.ExitCode, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Errorf("zordon stop: stdout = %q, want empty", res.Stdout)
	}
	if !strings.Contains(res.Stderr, "alpha is not running") {
		t.Errorf("zordon stop: stderr = %q, want %q", res.Stderr, "alpha is not running")
	}
}

func TestStop_insideMainWorkspace(t *testing.T) {
	p := zordontest.NewProject(t)
	p.WriteFile("Alphasfile", "sysenv = []\n")
	p.MkdirAll(filepath.Join("workspaces", "main"))

	res := p.Zordon("stop").WithDir(filepath.Join("workspaces", "main")).Run(t)
	if res.ExitCode != 1 {
		t.Fatalf("zordon stop inside workspaces/main: exit %d, want 1\nstdout: %s\nstderr: %s",
			res.ExitCode, res.Stdout, res.Stderr)
	}
	if res.Stdout != "" {
		t.Errorf("zordon stop inside workspaces/main: stdout = %q, want empty", res.Stdout)
	}
	if !strings.Contains(res.Stderr, invocation.ErrMainWorkspace.Error()) {
		t.Errorf("zordon stop inside workspaces/main: stderr = %q, want %q", res.Stderr, invocation.ErrMainWorkspace.Error())
	}
}

func TestPlan_symlinkRootCanonicalFsHash(t *testing.T) {
	base, err := zfs.EvalExisting(t.TempDir())
	if err != nil {
		t.Fatalf("EvalExisting temp dir: %v", err)
	}
	realRoot := filepath.Join(base, "real")
	linkRoot := filepath.Join(base, "link")
	if err := zfs.EnsureDir(realRoot); err != nil {
		t.Fatalf("EnsureDir realRoot: %v", err)
	}
	if err := zfs.Symlink(realRoot, linkRoot); err != nil {
		t.Fatalf("Symlink(%s, %s): %v", realRoot, linkRoot, err)
	}

	home := filepath.Join(base, ".zordon")
	pReal := zordontest.NewProject(t,
		zordontest.WithExistingRoot(realRoot),
		zordontest.WithIsolatedHome(home),
	)
	pLink := zordontest.NewProject(t,
		zordontest.WithExistingRoot(linkRoot),
		zordontest.WithIsolatedHome(home),
	)

	pReal.WriteFile("Alphasfile", `
sysenv = ["HOME", "USER", "PATH", "TMPDIR"]

service "go" "app" {
  package = "example.com/app@v0.0.0"
}
`)

	realRes := pReal.Zordon("plan").WithEnv("PWD", realRoot).Run(t)
	if realRes.ExitCode != 0 {
		t.Fatalf("zordon plan (realRoot): exit %d\nstdout: %s\nstderr: %s",
			realRes.ExitCode, realRes.Stdout, realRes.Stderr)
	}
	linkRes := pLink.Zordon("plan").WithEnv("PWD", linkRoot).Run(t)
	if linkRes.ExitCode != 0 {
		t.Fatalf("zordon plan (linkRoot): exit %d\nstdout: %s\nstderr: %s",
			linkRes.ExitCode, linkRes.Stdout, linkRes.Stderr)
	}

	realHash := parsePlanFsHash(t, realRes.Stdout)
	linkHash := parsePlanFsHash(t, linkRes.Stdout)
	if realHash != linkHash {
		t.Errorf("zordon plan FsHash mismatch: realRoot=%q linkRoot=%q\n--- real ---\n%s\n--- link ---\n%s",
			realHash, linkHash, realRes.Stdout, linkRes.Stdout)
	}
}

var rePlanFsHash = regexp.MustCompile(`(?m)^# === \[([0-9a-f]+)\] .+ ===$`)

func parsePlanFsHash(t *testing.T, planOut string) string {
	t.Helper()
	m := rePlanFsHash.FindStringSubmatch(planOut)
	if m == nil {
		t.Fatalf("could not parse plan header FsHash from:\n%s", planOut)
	}
	return m[1]
}
