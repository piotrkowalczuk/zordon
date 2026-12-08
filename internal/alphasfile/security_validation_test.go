package alphasfile

import (
	"fmt"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/piotrkowalczuk/zordon/internal/zfs"
	"github.com/piotrkowalczuk/zordon/internal/zgit"
)

func TestCompile_readinessProbeValidation(t *testing.T) {
	t.Run("valid http and tcp probes", func(t *testing.T) {
		cases := map[string]string{
			"default http":        "http {\n      port = 8080\n    }",
			"http ipv4":           "http {\n      scheme = \"http\"\n      host   = \"127.0.0.1\"\n      port   = 8080\n      path   = \"/health\"\n    }",
			"https hostname":      "http {\n      scheme = \"https\"\n      host   = \"api.internal.local\"\n      port   = 8443\n    }",
			"http ipv6":           "http {\n      host = \"::1\"\n      port = 8080\n    }",
			"http ipv6 bracketed": "http {\n      host = \"[::1]\"\n      port = 8080\n    }",
			"http ipv6 full":      "http {\n      host = \"2001:db8::1\"\n      port = 8080\n    }",
			"tcp ipv6":            "tcp {\n      host = \"::1\"\n      port = 5432\n    }",
			"tcp localhost":       "tcp {\n      host = \"localhost\"\n      port = 5432\n    }",
		}
		for hint, block := range cases {
			t.Run(hint, func(t *testing.T) {
				src := fmt.Sprintf(`
service "go" "api" {
  git { url = "github.com/acme/api" }
  readiness {
    %s
  }
}
`, block)
				af := compile(t, src, nil)
				if svcByName(af, "api").Runtime.Readiness == nil {
					t.Fatal("Readiness is nil")
				}
			})
		}
	})

	t.Run("invalid http and tcp probes rejected", func(t *testing.T) {
		cases := map[string]struct {
			block   string
			wantErr string
		}{
			"bad scheme ftp": {
				block:   "http {\n      scheme = \"ftp\"\n      port   = 8080\n    }",
				wantErr: `http.scheme "ftp"`,
			},
			"bad scheme uppercase": {
				block:   "http {\n      scheme = \"HTTP\"\n      port   = 8080\n    }",
				wantErr: `http.scheme "HTTP"`,
			},
			"ssrf path and fragment in host": {
				block:   "http {\n      host = \"169.254.169.254/latest/meta-data#\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"query in host": {
				block:   "http {\n      host = \"127.0.0.1?x=1\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"userinfo in host": {
				block:   "http {\n      host = \"user@127.0.0.1\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"port in host": {
				block:   "http {\n      host = \"127.0.0.1:9000\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"whitespace in host": {
				block:   "http {\n      host = \"127.0.0.1 evil\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"control char in host": {
				block:   "http {\n      host = \"127.0.0.1\\r\\n\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"malformed bracketed ipv6": {
				block:   "http {\n      host = \"[::1\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"ipv6 zone in host": {
				block:   "http {\n      host = \"[::1%eth0]\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"scheme relative path": {
				block:   "http {\n      path = \"//evil.test/x\"\n      port = 8080\n    }",
				wantErr: "http:",
			},
			"invalid ipv6": {
				block:   "http {\n      host = \"not:an:ip\"\n      port = 8080\n    }",
				wantErr: "http.host",
			},
			"tcp host injection": {
				block:   "tcp {\n      host = \"127.0.0.1/bad\"\n      port = 5432\n    }",
				wantErr: "tcp.host",
			},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				src := fmt.Sprintf(`
service "go" "api" {
  git { url = "github.com/acme/api" }
  readiness {
    %s
  }
}
`, c.block)
				_, err := Compile("test.hcl", []byte(src), testInv(), nil, testCfgHash, TestConfig{})
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Compile error = %v, want substring %q", err, c.wantErr)
				}
			})
		}
	})
}

func TestWorkspaceSparse_validation(t *testing.T) {
	t.Run("valid entries normalized", func(t *testing.T) {
		got, err := zgit.ParseSparse([]string{"./cmd/api", "examples/workspace/src/serviceA/", "pkg/sub-dir"})
		if err != nil {
			t.Fatalf("ParseSparse: %v", err)
		}
		want := []string{"cmd/api", "examples/workspace/src/serviceA", "pkg/sub-dir"}
		if !reflect.DeepEqual(got.Paths(), want) {
			t.Errorf("got %v, want %v", got.Paths(), want)
		}
	})

	t.Run("invalid entries rejected", func(t *testing.T) {
		cases := map[string]struct {
			entry   string
			wantErr string
		}{
			"empty":               {entry: "", wantErr: "empty"},
			"whitespace only":     {entry: "   ", wantErr: "empty"},
			"leading dash":        {entry: "--stdin", wantErr: "'-'"},
			"dot slash dash":      {entry: "./--no-cone", wantErr: "'-'"},
			"nested dot dash":     {entry: "././-x", wantErr: "'-'"},
			"absolute unix":       {entry: "/etc/passwd", wantErr: "relative"},
			"absolute backslash":  {entry: `\windows\system32`, wantErr: "relative"},
			"parent traversal":    {entry: "../outside", wantErr: "'..'"},
			"embedded traversal":  {entry: "a/../b", wantErr: "'..'"},
			"backslash traversal": {entry: `a\..\b`, wantErr: "'..'"},
			"dot only":            {entry: ".", wantErr: "subdirectory"},
			"dot slash only":      {entry: "./", wantErr: "subdirectory"},
			"nul byte":            {entry: "a\x00b", wantErr: "NUL"},
			"newline":             {entry: "a\nb", wantErr: "newline"},
		}
		for hint, c := range cases {
			t.Run(hint, func(t *testing.T) {
				if _, err := zgit.ParseSparse([]string{c.entry}); err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("ParseSparse(%q) error = %v, want substring %q", c.entry, err, c.wantErr)
				}
			})
		}
	})

	t.Run("wired into Compile and ParseServices", func(t *testing.T) {
		manifest := `
service "go" "api" {
  git { url = "github.com/acme/api" }
  workspace {
    sparse = ["--stdin"]
  }
}
`
		if _, err := Compile("test.hcl", []byte(manifest), testInv(), nil, testCfgHash, TestConfig{}); err == nil || !strings.Contains(err.Error(), "workspace.sparse") {
			t.Fatalf("Compile error = %v, want workspace.sparse error", err)
		}
		dir := t.TempDir()
		afPath := filepath.Join(dir, "Alphasfile")
		if err := zfs.AtomicWrite(afPath, []byte(manifest)); err != nil {
			t.Fatal(err)
		}
		if _, err := ParseServices(afPath); err == nil || !strings.Contains(err.Error(), "workspace.sparse") {
			t.Fatalf("ParseServices error = %v, want workspace.sparse error", err)
		}
	})
}

func TestCompile_osEnvNullDefaultDoesNotPanic(t *testing.T) {
	t.Run("unset var with null default errors cleanly", func(t *testing.T) {
		src := `
service "go" "api" {
  git { url = "github.com/acme/api" }
  vars = { x = os::env("ZORDON_DEFINITELY_UNSET_98765", null) }
}
`
		_, err := Compile("test.hcl", []byte(src), testInv(), nil, testCfgHash, TestConfig{})
		if err == nil || !strings.Contains(err.Error(), "environment variable not set") {
			t.Fatalf("Compile error = %v, want unset error", err)
		}
	})

	t.Run("set var with null default returns value", func(t *testing.T) {
		t.Setenv("ZORDON_SET_WITH_NULL_DEFAULT", "present")
		src := `
service "go" "api" {
  git { url = "github.com/acme/api" }
  vars = { x = os::env("ZORDON_SET_WITH_NULL_DEFAULT", null) }
}
`
		af := compile(t, src, nil)
		if got := svcByName(af, "api").Runtime.Vars["x"]; got != "present" {
			t.Errorf("vars.x = %v, want present", got)
		}
	})
}

func TestOpen_nullablePackageInputsDoNotPanic(t *testing.T) {
	cases := map[string]struct {
		serviceBody string
		wantErr     string
	}{
		"file path": {
			serviceBody: `
file "cfg" {
  path = inputs.opt
  body = "hello"
}`,
			wantErr: "file.cfg.path must be a string, got null",
		},
		"file body": {
			serviceBody: `
file "cfg" {
  path = "${fs::tmp()}/cfg"
  body = inputs.opt
}`,
			wantErr: "file.cfg.body must be a string, got null",
		},
		"runtime cmd element": {
			serviceBody: `
runtime {
  cmd = ["./app", inputs.opt]
}`,
			wantErr: "runtime.cmd elements must not be null",
		},
		"runtime cmd spliced null element": {
			serviceBody: `
runtime {
  cmd = ["./app", [inputs.opt]]
}`,
			wantErr: "runtime.cmd",
		},
		"runtime cmd null list": {
			serviceBody: `
runtime {
  cmd = ["./app", inputs.opt_list]
}`,
			wantErr: "runtime.cmd elements must not be null",
		},
		"build cmd strList element": {
			serviceBody: `
build {
  cmd = ["go", inputs.opt]
}`,
			wantErr: "build.cmd elements must not be null",
		},
		"dotenv strList element": {
			serviceBody: `
dotenv = [inputs.opt]`,
			wantErr: "dotenv elements must not be null",
		},
		"env prepend null": {
			serviceBody: `
env = { PATH = env::prepend(inputs.opt) }`,
			wantErr: "null",
		},
		"tc bin null attr": {
			serviceBody: `
vars = { b = fs::toolchain::bin({ ready = inputs.opt }) }`,
			wantErr: "malformed toolchain reference",
		},
		"service bin null attr": {
			serviceBody: `
vars = { b = fs::service::bin({ component = inputs.opt, toolchain = "go", name = "web" }) }`,
			wantErr: "null or non-string",
		},
		"provision cmd ref with null success": {
			serviceBody: `
runtime {
  provision "seed" {
    cmd = { success = inputs.opt }
  }
}`,
			wantErr: "provision.seed.cmd must be a string",
		},
		"os env with typed null default": {
			serviceBody: `
vars = { v = os::env("ZORDON_UNSET_TYPED_NULL_98765", inputs.opt) }`,
			wantErr: "environment variable not set",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			root := writeTree(t, t.TempDir(), map[string]string{
				"Alphasfile": `import "./pkg" {}`,
				"pkg/Alphasfile": `
package "pkg" {
  inputs = {
    opt      = { description = "Optional string.", type = string, default = null }
    opt_list = { description = "Optional list.", type = list(string), default = null }
  }
  component "c" {
    service "go" "web" {
      git { url = "github.com/acme/web" }
      ` + c.serviceBody + `
    }
  }
}
`,
			})
			_, err := Open(root, testInv(), nil, testCfgHash, TestConfig{})
			if err == nil || !strings.Contains(err.Error(), c.wantErr) {
				t.Fatalf("Open error = %v, want substring %q", err, c.wantErr)
			}
		})
	}
}

func TestOpen_nullablePackageInputInEnvMapDoesNotPanic(t *testing.T) {
	root := writeTree(t, t.TempDir(), map[string]string{
		"Alphasfile": `import "./pkg" {}`,
		"pkg/Alphasfile": `
package "pkg" {
  inputs = {
    opt     = { description = "Optional string.", type = string, default = null }
    opt_map = { description = "Optional map.", type = map(string), default = null }
  }
  component "c" {
    service "go" "web" {
      git { url = "github.com/acme/web" }
      env = inputs.opt_map
      vars = { opt = inputs.opt }
    }
  }
}
`,
	})
	af := openTree(t, root)
	svc := svcByName(af, "pkg/c/web")
	if svc == nil {
		t.Fatal("service pkg/c/web not resolved")
	}
	if svc.Runtime.Env != nil {
		t.Errorf("Runtime.Env = %v, want nil for null map input", svc.Runtime.Env)
	}
}

func TestCompile_invalidIdentifiersRejected(t *testing.T) {
	badNames := map[string]string{
		"dot dot":       "..",
		"dot":           ".",
		"embedded dot":  "a.b",
		"at sign":       "a@b",
		"slash":         "a/b",
		"backslash":     `a\b`,
		"leading dash":  "-bad",
		"leading under": "_bad",
		"space":         "a b",
		"empty":         "",
	}

	for hint, name := range badNames {
		t.Run("service/"+hint, func(t *testing.T) {
			manifest := fmt.Sprintf("service \"go\" %q {\n  git { url = \"github.com/acme/x\" }\n}\n", name)
			if _, err := Compile("test.hcl", []byte(manifest), testInv(), nil, testCfgHash, TestConfig{}); err == nil || !strings.Contains(err.Error(), "invalid service name") {
				t.Fatalf("Compile(%q) error = %v, want invalid service name", name, err)
			}
			dir := t.TempDir()
			afPath := filepath.Join(dir, "Alphasfile")
			if err := zfs.AtomicWrite(afPath, []byte(manifest)); err != nil {
				t.Fatal(err)
			}
			if _, err := ParseServices(afPath); err == nil || !strings.Contains(err.Error(), "invalid service name") {
				t.Fatalf("ParseServices(%q) error = %v, want invalid service name", name, err)
			}
		})

		t.Run("provision/"+hint, func(t *testing.T) {
			manifest := fmt.Sprintf(`
service "go" "api" {
  git { url = "github.com/acme/api" }
  runtime {
    provision %q {
      cmd = "true"
    }
  }
}
`, name)
			if _, err := Compile("test.hcl", []byte(manifest), testInv(), nil, testCfgHash, TestConfig{}); err == nil || !strings.Contains(err.Error(), "invalid provision name") {
				t.Fatalf("Compile provision %q error = %v, want invalid provision name", name, err)
			}
		})

		t.Run("service file/"+hint, func(t *testing.T) {
			manifest := fmt.Sprintf(`
service "go" "api" {
  git { url = "github.com/acme/api" }
  file %q {
    path = "${fs::tmp()}/x"
    body = "hi"
  }
}
`, name)
			if _, err := Compile("test.hcl", []byte(manifest), testInv(), nil, testCfgHash, TestConfig{}); err == nil || !strings.Contains(err.Error(), "invalid file name") {
				t.Fatalf("Compile file %q error = %v, want invalid file name", name, err)
			}
		})

		t.Run("workspace file/"+hint, func(t *testing.T) {
			manifest := fmt.Sprintf(`
workspace {
  file %q {
    path = "x"
    create { body = "hi" }
  }
}
`, name)
			if _, err := renderWorkspace(t, manifest, nil); err == nil || !strings.Contains(err.Error(), "invalid workspace file name") {
				t.Fatalf("RenderWorkspace file %q error = %v, want invalid workspace file name", name, err)
			}
		})
	}
}
