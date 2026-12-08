package probe

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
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

func TestBuildHTTPURL(t *testing.T) {
	cases := map[string]struct {
		action  HTTPAction
		wantURL string
		wantErr bool
	}{
		"defaults": {
			action:  HTTPAction{Port: 8080},
			wantURL: "http://127.0.0.1:8080/",
		},
		"https and query preserved": {
			action:  HTTPAction{Scheme: "HTTPS", Host: "localhost", Port: 8443, Path: "/healthz?ready=1&v=2"},
			wantURL: "https://localhost:8443/healthz?ready=1&v=2",
		},
		"relative path gets leading slash": {
			action:  HTTPAction{Port: 8080, Path: "healthz"},
			wantURL: "http://127.0.0.1:8080/healthz",
		},
		"ipv6 unbracketed": {
			action:  HTTPAction{Host: "::1", Port: 8080, Path: "/ready"},
			wantURL: "http://[::1]:8080/ready",
		},
		"ipv6 bracketed": {
			action:  HTTPAction{Host: "[::1]", Port: 8080, Path: "/ready"},
			wantURL: "http://[::1]:8080/ready",
		},
		"rejects host path and fragment injection": {
			action:  HTTPAction{Host: "169.254.169.254/latest/meta-data#", Port: 80},
			wantErr: true,
		},
		"rejects userinfo host injection": {
			action:  HTTPAction{Host: "evil@127.0.0.1", Port: 8080},
			wantErr: true,
		},
		"rejects host query injection": {
			action:  HTTPAction{Host: "127.0.0.1?foo=bar", Port: 8080},
			wantErr: true,
		},
		"rejects host port smuggling": {
			action:  HTTPAction{Host: "127.0.0.1:9999", Port: 8080},
			wantErr: true,
		},
		"rejects host whitespace": {
			action:  HTTPAction{Host: "evil host", Port: 8080},
			wantErr: true,
		},
		"rejects host control chars": {
			action:  HTTPAction{Host: "127.0.0.1\r\nX-Injected: 1", Port: 8080},
			wantErr: true,
		},
		"rejects non-ipv6 brackets": {
			action:  HTTPAction{Host: "[localhost]", Port: 8080},
			wantErr: true,
		},
		"rejects file scheme": {
			action:  HTTPAction{Scheme: "file", Host: "127.0.0.1", Port: 8080},
			wantErr: true,
		},
		"rejects gopher scheme": {
			action:  HTTPAction{Scheme: "gopher", Host: "127.0.0.1", Port: 8080},
			wantErr: true,
		},
		"rejects zero port": {
			action:  HTTPAction{Host: "127.0.0.1", Port: 0},
			wantErr: true,
		},
		"rejects out-of-range port": {
			action:  HTTPAction{Host: "127.0.0.1", Port: 70000},
			wantErr: true,
		},
		"rejects scheme-relative path": {
			action:  HTTPAction{Host: "127.0.0.1", Port: 8080, Path: "//evil.example/leak"},
			wantErr: true,
		},
		"rejects path control chars": {
			action:  HTTPAction{Host: "127.0.0.1", Port: 8080, Path: "/ok\r\nX: 1"},
			wantErr: true,
		},
		"rejects path fragment": {
			action:  HTTPAction{Host: "127.0.0.1", Port: 8080, Path: "/ok#frag"},
			wantErr: true,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := buildHTTPURL(&c.action)
			if c.wantErr {
				if err == nil {
					t.Fatalf("buildHTTPURL(%+v) = %q, want error", c.action, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("buildHTTPURL(%+v) unexpected error: %v", c.action, err)
			}
			if got != c.wantURL {
				t.Fatalf("buildHTTPURL(%+v) = %q, want %q", c.action, got, c.wantURL)
			}
		})
	}
}

func TestProbe_Check_httpRejectsMaliciousInputs(t *testing.T) {
	cases := map[string]HTTPAction{
		"metadata host injection": {Host: "169.254.169.254/latest/meta-data#", Port: 80},
		"userinfo host injection": {Host: "evil@127.0.0.1", Port: 8080},
		"file scheme":             {Scheme: "file", Host: "127.0.0.1", Port: 8080},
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

func TestNewProbeHTTPClient(t *testing.T) {
	timeout := 250 * time.Millisecond
	client, transport := newProbeHTTPClient(timeout)
	defer transport.CloseIdleConnections()

	if client.Timeout != timeout {
		t.Fatalf("client.Timeout = %v, want %v", client.Timeout, timeout)
	}
	if !transport.DisableKeepAlives {
		t.Fatal("transport.DisableKeepAlives = false, want true")
	}
	if transport.Proxy != nil {
		t.Fatal("transport.Proxy should be nil to avoid env proxy routing")
	}
	if err := client.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
		t.Fatalf("CheckRedirect err = %v, want http.ErrUseLastResponse", err)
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
