package alphasfile

import (
	"os"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/invocation"
)

// Regression oracle for the federation project's `print`: it must
// surface the per-workspace domain (httpbin.<fs::hash>.test) on the
// Caddy port pulled from the federation parent context. Pure Compile.
func TestExampleFederationPrint(t *testing.T) {
	b, err := os.ReadFile("../../examples/federation_macos/project/Alphasfile")
	if err != nil {
		t.Fatal(err)
	}
	iv := &invocation.InvocationState{
		FsHash: "feedface00001111", TmpDir: "/tmp/zordon-feedface00001111",
		Workspace: invocation.MainWorkspace,
		StateDir:  "/repo/examples/federation_macos/project/workspaces/main",
	}
	// Federation parent: caddy resolved with its vars (http + config_dir),
	// the project reads service.go.caddy.vars.* through the flat namespace.
	parent := NewParentContext([]*Service{{
		Toolchain: ToolchainGo,
		Runtime: &RuntimeConfig{
			Name:   "caddy",
			EtcDir: "/repo/examples/federation_macos/workspaces/main/etc/caddy",
			Vars: map[string]any{
				"http":       int64(8080),
				"config_dir": "/repo/examples/federation_macos/workspaces/main/etc/caddy/conf.d",
			},
		},
		Package: &Package{Toolchain: ToolchainGo, Git: "github.com/caddyserver/caddy"},
	}})

	af, err := Compile("/repo/examples/federation_macos/project/Alphasfile", b, iv, parent, "", TestConfig{})
	if err != nil {
		t.Fatalf("compile: %v", err)
	}
	s := svcByName(af, "httpbin")
	if s == nil || s.Runtime == nil {
		t.Fatal("httpbin not resolved")
	}
	p := s.Runtime.Print
	wantHost := "httpbin.feedface00001111.test"
	if !strings.Contains(p, "http://"+wantHost+":8080/") {
		t.Errorf("print missing domain+hash+caddy port: %q", p)
	}
	if !strings.Contains(p, "workspace feedface00001111") {
		t.Errorf("print missing workspace hash tail: %q", p)
	}
	if strings.Contains(p, "${") {
		t.Errorf("print not fully interpolated: %q", p)
	}
}
