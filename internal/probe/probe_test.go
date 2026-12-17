package probe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
)

func TestProbe_defaults(t *testing.T) {
	p := &Probe{}
	if p.period() != defaultPeriod {
		t.Errorf("expected default period, got %v", p.period())
	}
	if p.timeout() != defaultTimeout {
		t.Errorf("expected default timeout, got %v", p.timeout())
	}
	if p.failureThreshold() != defaultFailureThreshold {
		t.Errorf("expected default failure threshold, got %v", p.failureThreshold())
	}
	if p.successThreshold() != defaultSuccessThreshold {
		t.Errorf("expected default success threshold, got %v", p.successThreshold())
	}
}

func TestProbe_Wait_httpSuccess(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

	p := &Probe{
		HTTP: &HTTPAction{
			Host: u.Hostname(),
			Port: port,
			Path: "/",
		},
		Period:           10 * time.Millisecond,
		Timeout:          100 * time.Millisecond,
		FailureThreshold: 1,
		SuccessThreshold: 2,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	count := 0
	err := p.Wait(ctx, Options{}, func(ok bool, _ string) {
		if ok {
			count++
		}
	})

	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 successful probe attempts, got %d", count)
	}
}

func TestProbe_Wait_httpFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

	p := &Probe{
		HTTP: &HTTPAction{
			Host: u.Hostname(),
			Port: port,
		},
		Period:           10 * time.Millisecond,
		FailureThreshold: 3,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := p.Wait(ctx, Options{}, nil)
	if err == nil {
		t.Fatal("expected error after failures, got nil")
	}
}

func TestProbe_Wait_httpTimeout(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		time.Sleep(50 * time.Millisecond)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

	p := &Probe{
		HTTP: &HTTPAction{
			Host: u.Hostname(),
			Port: port,
		},
		Period:           10 * time.Millisecond,
		Timeout:          10 * time.Millisecond,
		FailureThreshold: 1,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	err := p.Wait(ctx, Options{}, nil)
	if err == nil {
		t.Fatal("expected error due to timeout, got nil")
	}
}

func TestProbe_Wait_contextCancel(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer server.Close()

	u, _ := url.Parse(server.URL)
	port, _ := strconv.Atoi(u.Port())

	p := &Probe{
		HTTP: &HTTPAction{
			Host: u.Hostname(),
			Port: port,
		},
		Period:           1 * time.Hour,
		FailureThreshold: 10,
	}

	ctx, cancel := context.WithCancel(t.Context())

	errCh := make(chan error, 1)
	go func() {
		errCh <- p.Wait(ctx, Options{}, nil)
	}()

	time.Sleep(50 * time.Millisecond)
	cancel()

	err := <-errCh
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled error, got %v", err)
	}
}

func TestProbe_Check_httpDoesNotFollowRedirects(t *testing.T) {
	var targetHits atomic.Int32
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		targetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()

	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redirect.Close()

	u, _ := url.Parse(redirect.URL)
	port, _ := strconv.Atoi(u.Port())

	p := &Probe{
		HTTP:    &HTTPAction{Host: u.Hostname(), Port: port, Path: "/"},
		Timeout: time.Second,
	}
	if err := p.Check(t.Context()); err != nil {
		t.Fatalf("expected 302 probe to succeed without redirect follow, got %v", err)
	}
	if got := targetHits.Load(); got != 0 {
		t.Fatalf("redirect target was hit %d times, want 0", got)
	}
}

func TestProbe_Check_httpValidInputs(t *testing.T) {
	var gotRequestURI atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotRequestURI.Store(r.RequestURI)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("strconv.Atoi: %v", err)
	}

	cases := map[string]struct {
		action  HTTPAction
		wantURI string
	}{
		"defaults host and path": {
			action:  HTTPAction{Port: port},
			wantURI: "/",
		},
		"explicit host and query preserved": {
			action:  HTTPAction{Scheme: "http", Host: u.Hostname(), Port: port, Path: "/healthz?ready=1&v=2"},
			wantURI: "/healthz?ready=1&v=2",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := &Probe{HTTP: &c.action, Timeout: time.Second}
			if err := p.Check(t.Context()); err != nil {
				t.Fatalf("Check(%+v): %v", c.action, err)
			}
			if got, _ := gotRequestURI.Load().(string); got != c.wantURI {
				t.Errorf("server saw RequestURI %q, want %q", got, c.wantURI)
			}
		})
	}
}

func TestProbe_Check_httpRejectsMaliciousInputs(t *testing.T) {
	cases := map[string]HTTPAction{
		"metadata host injection": {Host: "169.254.169.254/latest/meta-data#", Port: 80},
		"userinfo host injection": {Host: "evil@127.0.0.1", Port: 8080},
		"query host injection":    {Host: "127.0.0.1?foo=bar", Port: 8080},
		"port smuggling in host":  {Host: "127.0.0.1:9999", Port: 8080},
		"whitespace in host":      {Host: "evil host", Port: 8080},
		"control chars in host":   {Host: "127.0.0.1\r\nX-Injected: 1", Port: 8080},
		"non-ipv6 brackets":       {Host: "[localhost]", Port: 8080},
		"file scheme":             {Scheme: "file", Host: "127.0.0.1", Port: 8080},
		"gopher scheme":           {Scheme: "gopher", Host: "127.0.0.1", Port: 8080},
		"uppercase scheme":        {Scheme: "HTTPS", Host: "127.0.0.1", Port: 8443},
		"zero port":               {Host: "127.0.0.1", Port: 0},
		"out-of-range port":       {Host: "127.0.0.1", Port: 70000},
		"relative path":           {Host: "127.0.0.1", Port: 8080, Path: "healthz"},
		"scheme-relative path":    {Host: "127.0.0.1", Port: 8080, Path: "//evil.example/leak"},
		"control chars in path":   {Host: "127.0.0.1", Port: 8080, Path: "/ok\r\nX: 1"},
		"fragment in path":        {Host: "127.0.0.1", Port: 8080, Path: "/ok#frag"},
	}

	for hint, action := range cases {
		t.Run(hint, func(t *testing.T) {
			p := &Probe{HTTP: &action, Timeout: 100 * time.Millisecond}
			err := p.Check(t.Context())
			if err == nil {
				t.Fatalf("expected error for %+v, got nil", action)
			}
			if !strings.HasPrefix(err.Error(), "build: ") {
				t.Fatalf("expected URL validation failure (build: ...), got %v", err)
			}
		})
	}
}

func TestProbe_Check_tcpRejectsMaliciousInputs(t *testing.T) {
	cases := map[string]TCPAction{
		"host injection":    {Host: "127.0.0.1/bad", Port: 5432},
		"port smuggling":    {Host: "127.0.0.1:9999", Port: 5432},
		"zero port":         {Host: "127.0.0.1", Port: 0},
		"out-of-range port": {Host: "127.0.0.1", Port: 70000},
	}

	for hint, action := range cases {
		t.Run(hint, func(t *testing.T) {
			p := &Probe{TCP: &action, Timeout: 100 * time.Millisecond}
			err := p.Check(t.Context())
			if err == nil {
				t.Fatalf("expected error for %+v, got nil", action)
			}
			if !strings.HasPrefix(err.Error(), "build: ") {
				t.Fatalf("expected TCP build failure (build: ...), got %v", err)
			}
		})
	}
}

func TestProbe_Check_exec(t *testing.T) {
	cases := map[string]struct {
		action  *ExecAction
		timeout time.Duration
		wantErr bool
	}{
		"exit zero is ready": {
			action:  &ExecAction{Command: []string{"sh", "-c", "exit 0"}},
			wantErr: false,
		},
		"non-zero exit is unready": {
			action:  &ExecAction{Command: []string{"sh", "-c", "echo nope >&2; exit 1"}},
			wantErr: true,
		},
		"env overlay reaches the command": {
			action: &ExecAction{
				Command: []string{"sh", "-c", `test "$ZORDON_PROBE" = ready`},
				Env:     map[string]string{"ZORDON_PROBE": "ready"},
			},
			wantErr: false,
		},
		"missing env fails the command": {
			action:  &ExecAction{Command: []string{"sh", "-c", `test "$ZORDON_PROBE" = ready`}},
			wantErr: true,
		},
		"slow command trips the timeout": {
			action:  &ExecAction{Command: []string{"sh", "-c", "sleep 5"}},
			timeout: 50 * time.Millisecond,
			wantErr: true,
		},
		"empty command is unready": {
			action:  &ExecAction{},
			wantErr: true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			t.Parallel()
			p := &Probe{Exec: c.action, Timeout: c.timeout}
			err := p.Check(t.Context())
			if c.wantErr && err == nil {
				t.Fatal("expected error, got nil")
			}
			if !c.wantErr && err != nil {
				t.Fatalf("expected nil error, got %v", err)
			}
		})
	}
}

func TestProbe_CheckWithOptions_execDoesNotLeakHostEnv(t *testing.T) {
	t.Setenv("ZORDON_PROBE_HOST_SECRET", "super-secret-value")

	cases := map[string]struct {
		opts   Options
		action *ExecAction
	}{
		"empty base env and empty overlay": {
			opts:   Options{},
			action: &ExecAction{Command: []string{"sh", "-c", `test -z "${ZORDON_PROBE_HOST_SECRET:-}"`}},
		},
		"empty base env with overlay": {
			opts: Options{},
			action: &ExecAction{
				Command: []string{"sh", "-c", `test -z "${ZORDON_PROBE_HOST_SECRET:-}" && test "$FROM_OVERLAY" = "ok"`},
				Env:     map[string]string{"FROM_OVERLAY": "ok"},
			},
		},
		"curated base env with overlay override": {
			opts: Options{BaseEnv: []string{"FROM_BASE=yes", "OVERRIDE=base"}},
			action: &ExecAction{
				Command: []string{"sh", "-c", `test -z "${ZORDON_PROBE_HOST_SECRET:-}" && test "$FROM_BASE" = "yes" && test "$OVERRIDE" = "probe"`},
				Env:     map[string]string{"OVERRIDE": "probe"},
			},
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			p := &Probe{Exec: c.action, Timeout: 2 * time.Second}
			if err := p.CheckWithOptions(t.Context(), c.opts); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
		})
	}
}

func TestProbe_CheckWithOptions_execResolvesCuratedPath(t *testing.T) {
	binDir := t.TempDir()
	tool := filepath.Join(binDir, "zordon-custom-probe-bin")
	if err := os.WriteFile(tool, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write tool: %v", err)
	}

	p := &Probe{
		Exec:    &ExecAction{Command: []string{"zordon-custom-probe-bin"}},
		Timeout: 2 * time.Second,
	}
	if err := p.CheckWithOptions(t.Context(), Options{BaseEnv: []string{"PATH=" + binDir}}); err != nil {
		t.Fatalf("expected curated PATH lookup to succeed, got %v", err)
	}
	if err := p.CheckWithOptions(t.Context(), Options{BaseEnv: []string{"PATH=" + t.TempDir()}}); err == nil {
		t.Fatal("expected lookup failure when binary is absent from curated PATH")
	}
}

func TestProbe_Check_execBoundedOutput(t *testing.T) {
	// Pure POSIX shell string doubling emits 256 KiB (> 64 KiB cap) without
	// depending on external utilities or host PATH.
	emit256KiB := `s="AAAAAAAAAAAAAAAA"; for i in 1 2 3 4 5 6 7 8 9 10 11 12 13 14; do s="$s$s"; done; printf '%s' "$s"`

	t.Run("failing probe output is capped", func(t *testing.T) {
		p := &Probe{
			Exec:    &ExecAction{Command: []string{"sh", "-c", emit256KiB + "; exit 1"}},
			Timeout: 5 * time.Second,
		}
		err := p.Check(t.Context())
		if err == nil {
			t.Fatal("expected error from failing probe, got nil")
		}
		if !strings.Contains(err.Error(), "(truncated)") {
			t.Fatalf("expected truncated marker in error, got len=%d", len(err.Error()))
		}
		if len(err.Error()) > maxExecOutput+256 {
			t.Fatalf("error length %d exceeds cap %d", len(err.Error()), maxExecOutput+256)
		}
	})

	t.Run("noisy succeeding probe does not fail on pipe", func(t *testing.T) {
		p := &Probe{
			Exec:    &ExecAction{Command: []string{"sh", "-c", emit256KiB + "; exit 0"}},
			Timeout: 5 * time.Second,
		}
		if err := p.Check(t.Context()); err != nil {
			t.Fatalf("expected noisy exit-0 probe to succeed, got %v", err)
		}
	})
}

func TestProbe_Check_execReapsGrandchildOnTimeout(t *testing.T) {
	pidFile := filepath.Join(t.TempDir(), "grandchild.pid")
	p := &Probe{
		Exec: &ExecAction{
			Command: []string{"sh", "-c", `sleep 30 & echo $! > "$PIDFILE"; wait`},
			Env:     map[string]string{"PIDFILE": pidFile},
		},
		Timeout: 150 * time.Millisecond,
	}

	start := time.Now()
	err := p.Check(t.Context())
	elapsed := time.Since(start)
	if err == nil || !strings.Contains(err.Error(), "timeout") {
		t.Fatalf("expected timeout error, got %v", err)
	}
	if elapsed > 3*time.Second {
		t.Fatalf("probe took %v — pipe-hold or grandchild reap stalled", elapsed)
	}

	raw, readErr := os.ReadFile(pidFile)
	if readErr != nil {
		t.Fatalf("read grandchild pidfile: %v", readErr)
	}
	grandPID, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
	if convErr != nil || grandPID <= 1 {
		t.Fatalf("invalid grandchild pid %q: %v", string(raw), convErr)
	}
	t.Cleanup(func() { _ = syscall.Kill(grandPID, syscall.SIGKILL) })

	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if errors.Is(syscall.Kill(grandPID, 0), syscall.ESRCH) {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatalf("grandchild pid %d survived exec probe timeout", grandPID)
}

func TestProbe_Wait_execSuccess(t *testing.T) {
	p := &Probe{
		Exec:             &ExecAction{Command: []string{"sh", "-c", "exit 0"}},
		Period:           10 * time.Millisecond,
		FailureThreshold: 1,
		SuccessThreshold: 2,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	count := 0
	err := p.Wait(ctx, Options{}, func(ok bool, _ string) {
		if ok {
			count++
		}
	})
	if err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
	if count != 2 {
		t.Fatalf("expected 2 successful attempts, got %d", count)
	}
}

func TestProbe_Wait_execFailure(t *testing.T) {
	p := &Probe{
		Exec:             &ExecAction{Command: []string{"sh", "-c", "exit 3"}},
		Period:           10 * time.Millisecond,
		FailureThreshold: 2,
	}

	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()

	if err := p.Wait(ctx, Options{}, nil); err == nil {
		t.Fatal("expected error after failures, got nil")
	}
}

func TestProbe_Check_httpIgnoresProxyEnv(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	u, err := url.Parse(server.URL)
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil {
		t.Fatalf("strconv.Atoi: %v", err)
	}

	p := &Probe{
		HTTP:    &HTTPAction{Host: u.Hostname(), Port: port, Path: "/"},
		Timeout: time.Second,
	}
	if err := p.Check(t.Context()); err != nil {
		t.Fatalf("HTTP probe should ignore proxy env, got %v", err)
	}
}

func TestProbe_Wait_tcpSuccess(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			c.Close()
		}
	}()
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)

	p := &Probe{
		TCP:              &TCPAction{Host: "127.0.0.1", Port: port},
		Period:           10 * time.Millisecond,
		Timeout:          100 * time.Millisecond,
		FailureThreshold: 1,
		SuccessThreshold: 2,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := p.Wait(ctx, Options{}, nil); err != nil {
		t.Fatalf("expected nil error, got %v", err)
	}
}

func TestProbe_Wait_tcpFailure(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, portStr, _ := net.SplitHostPort(ln.Addr().String())
	port, _ := strconv.Atoi(portStr)
	ln.Close()

	p := &Probe{
		TCP:              &TCPAction{Port: port},
		Period:           5 * time.Millisecond,
		Timeout:          100 * time.Millisecond,
		FailureThreshold: 3,
		SuccessThreshold: 1,
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	if err := p.Wait(ctx, Options{}, nil); err == nil {
		t.Fatal("expected failure on closed port, got nil")
	}
}

func TestRelookupPath_emptySegmentAndNonRegular(t *testing.T) {
	const toolName = "zordon-probe-relookup-tool"

	cwdDir := t.TempDir()
	cwdTool := filepath.Join(cwdDir, toolName)
	if err := os.WriteFile(cwdTool, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write cwd tool: %v", err)
	}
	t.Chdir(cwdDir)

	emptyDir := t.TempDir()
	badDir := t.TempDir()
	if err := os.Mkdir(filepath.Join(badDir, toolName), 0o755); err != nil {
		t.Fatalf("mkdir blocking dir: %v", err)
	}

	nonExecDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(nonExecDir, toolName), []byte("#!/bin/sh\nexit 0\n"), 0o644); err != nil {
		t.Fatalf("write non-exec tool: %v", err)
	}

	fifoDir := t.TempDir()
	if err := syscall.Mkfifo(filepath.Join(fifoDir, toolName), 0o755); err != nil {
		t.Fatalf("mkfifo: %v", err)
	}

	goodDir := t.TempDir()
	goodTool := filepath.Join(goodDir, toolName)
	if err := os.WriteFile(goodTool, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatalf("write good tool: %v", err)
	}

	sep := string(os.PathListSeparator)
	cases := map[string]struct {
		pathEnv  string
		wantPath string
		wantErr  bool
	}{
		"empty segment does not search cwd": {
			pathEnv: sep + emptyDir + sep,
			wantErr: true,
		},
		"non-regular and non-executable entries only fail": {
			pathEnv: strings.Join([]string{badDir, nonExecDir, fifoDir}, sep),
			wantErr: true,
		},
		"skips empty segment, dir, non-exec, and fifo to find regular executable": {
			pathEnv:  strings.Join([]string{"", badDir, nonExecDir, fifoDir, goodDir}, sep),
			wantPath: goodTool,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			cmd := exec.Command(toolName)
			cmd.Env = []string{"PATH=" + c.pathEnv}
			err := relookupPath(cmd)
			if c.wantErr {
				if err == nil {
					t.Fatalf("relookupPath(PATH=%q) = nil (cmd.Path=%q); want error", c.pathEnv, cmd.Path)
				}
				return
			}
			if err != nil {
				t.Fatalf("relookupPath(PATH=%q): %v", c.pathEnv, err)
			}
			if cmd.Path != c.wantPath {
				t.Fatalf("cmd.Path = %q; want %q", cmd.Path, c.wantPath)
			}
		})
	}
}
