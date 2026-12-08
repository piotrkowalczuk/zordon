// Package probe owns the readiness-probe runtime type and runner.
//
// Schema mirrors Kubernetes Probe semantics, but with Go-style duration values
// instead of *Seconds integers. HCL parsing of the duration strings lives in
// internal/alphasfile to keep this package free of HCL ties.
package probe

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/piotrkowalczuk/zordon/internal/daemon"
	"github.com/piotrkowalczuk/zordon/internal/zfs"
)

type Probe struct {
	HTTP *HTTPAction `json:"http,omitempty"`
	Exec *ExecAction `json:"exec,omitempty"`
	TCP  *TCPAction  `json:"tcp,omitempty"`

	InitialDelay     time.Duration `json:"initial_delay,omitempty"`
	Period           time.Duration `json:"period,omitempty"`
	Timeout          time.Duration `json:"timeout,omitempty"`
	FailureThreshold int           `json:"failure_threshold,omitempty"`
	SuccessThreshold int           `json:"success_threshold,omitempty"`
}

type HTTPAction struct {
	Path   string `json:"path,omitempty"`
	Port   int    `json:"port"`
	Host   string `json:"host,omitempty"`
	Scheme string `json:"scheme,omitempty"` // "http" (default) or "https"
}

// ExecAction runs a command and treats exit code 0 as ready — the readiness
// equivalent of a Kubernetes exec probe. Command is the argv (no implicit
// shell; use ["sh","-c","..."] when you need one). Env overlays Options.BaseEnv.
type ExecAction struct {
	Command []string          `json:"command"`
	Env     map[string]string `json:"env,omitempty"`
}

// TCPAction is the "can I open a TCP connection?" probe — the readiness
// signal for services that speak no HTTP (databases, brokers): a
// successful dial to host:port means the listener is accepting.
type TCPAction struct {
	Port int    `json:"port"`
	Host string `json:"host,omitempty"` // default 127.0.0.1
}

// Options carries supervisor-supplied runtime settings (never serialized with
// the manifest), such as the curated sysenv-filtered base environment for exec
// probes.
type Options struct {
	BaseEnv []string
}

// Wait runs the probe until it succeeds successThreshold times in a row, or
// fails failureThreshold times in a row. Each attempt is reported via report
// (optional) so callers can log per-attempt status.
func (p *Probe) Wait(ctx context.Context, opts Options, report func(ok bool, reason string)) error {
	if p == nil {
		return errors.New("nil probe")
	}
	if p.HTTP == nil && p.Exec == nil && p.TCP == nil {
		return errors.New("no probe action configured")
	}

	if p.InitialDelay > 0 {
		select {
		case <-time.After(p.InitialDelay):
		case <-ctx.Done():
			return ctx.Err()
		}
	}

	var (
		fails int
		wins  int
	)
	failureMax := p.failureThreshold()
	successMax := p.successThreshold()
	for {
		ok, reason := p.try(ctx, opts, p.timeout())
		if report != nil {
			report(ok, reason)
		}
		if ok {
			fails = 0
			wins++
			if wins >= successMax {
				return nil
			}
		} else {
			wins = 0
			fails++
			if fails >= failureMax {
				return fmt.Errorf("probe failed %d times in a row: %s", failureMax, reason)
			}
		}

		select {
		case <-time.After(p.period()):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// Check performs a single probe attempt with an empty base environment.
// Returns nil on success, or an error with the failure reason.
func (p *Probe) Check(ctx context.Context) error {
	return p.CheckWithOptions(ctx, Options{})
}

// CheckWithOptions performs a single probe attempt with opts.
func (p *Probe) CheckWithOptions(ctx context.Context, opts Options) error {
	if p == nil {
		return errors.New("nil probe")
	}
	ok, reason := p.try(ctx, opts, p.timeout())
	if ok {
		return nil
	}
	return errors.New(reason)
}

// Defaults match k8s.
const (
	defaultPeriod           = 10 * time.Second
	defaultTimeout          = 1 * time.Second
	defaultFailureThreshold = 3
	defaultSuccessThreshold = 1

	maxExecOutput     = 64 << 10
	maxHTTPDrainBytes = 64 << 10
	execReapGrace     = 200 * time.Millisecond
)

func (p *Probe) period() time.Duration {
	if p.Period <= 0 {
		return defaultPeriod
	}
	return p.Period
}

func (p *Probe) timeout() time.Duration {
	if p.Timeout <= 0 {
		return defaultTimeout
	}
	return p.Timeout
}

func (p *Probe) failureThreshold() int {
	if p.FailureThreshold <= 0 {
		return defaultFailureThreshold
	}
	return p.FailureThreshold
}

func (p *Probe) successThreshold() int {
	if p.SuccessThreshold <= 0 {
		return defaultSuccessThreshold
	}
	return p.SuccessThreshold
}

func (p *Probe) try(ctx context.Context, opts Options, timeout time.Duration) (bool, string) {
	switch {
	case p.HTTP != nil:
		return p.tryHTTP(ctx, timeout)
	case p.Exec != nil:
		return p.tryExec(ctx, opts, timeout)
	}
	if p.TCP != nil {
		return p.tryTCP(ctx, timeout)
	}
	return false, "no action"
}

func (p *Probe) tryTCP(ctx context.Context, timeout time.Duration) (bool, string) {
	host, err := validateHost(p.TCP.Host)
	if err != nil {
		return false, "build: " + err.Error()
	}
	if p.TCP.Port <= 0 || p.TCP.Port > 65535 {
		return false, fmt.Sprintf("build: invalid port %d", p.TCP.Port)
	}
	addr := net.JoinHostPort(host, strconv.Itoa(p.TCP.Port))

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	var d net.Dialer
	conn, err := d.DialContext(cctx, "tcp", addr)
	if err != nil {
		return false, err.Error()
	}
	_ = conn.Close()
	return true, "TCP " + addr
}

func (p *Probe) tryHTTP(ctx context.Context, timeout time.Duration) (bool, string) {
	targetURL, err := buildHTTPURL(p.HTTP)
	if err != nil {
		return false, "build: " + err.Error()
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(cctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return false, "build: " + err.Error()
	}

	client, transport := newProbeHTTPClient(timeout)
	defer transport.CloseIdleConnections()
	resp, err := client.Do(req)
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHTTPDrainBytes))
	if resp.StatusCode >= 200 && resp.StatusCode < 400 {
		return true, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
}

func (p *Probe) tryExec(ctx context.Context, opts Options, timeout time.Duration) (bool, string) {
	e := p.Exec
	if len(e.Command) == 0 {
		return false, "empty command"
	}

	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	// Use exec.Command (not CommandContext) so daemon.RunGroup owns cancellation
	// and signals the entire process group rather than only the direct child.
	cmd := exec.Command(e.Command[0], e.Command[1:]...)
	cmd.Env = mergeEnv(opts.BaseEnv, e.Env)
	if err := relookupPath(cmd); err != nil {
		return false, err.Error()
	}

	out := &limitedBuffer{max: maxExecOutput}
	cmd.Stdout = out
	cmd.Stderr = out

	err := daemon.RunGroup(cctx, execReapGrace, cmd)
	if errors.Is(cctx.Err(), context.DeadlineExceeded) {
		return false, fmt.Sprintf("timeout after %s", timeout)
	}
	if err != nil {
		if reason := out.String(); reason != "" {
			return false, fmt.Sprintf("%s: %s", err, reason)
		}
		return false, err.Error()
	}
	return true, "exit 0"
}

func buildHTTPURL(h *HTTPAction) (string, error) {
	scheme := strings.ToLower(h.Scheme)
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return "", fmt.Errorf("invalid scheme %q", h.Scheme)
	}
	if h.Port <= 0 || h.Port > 65535 {
		return "", fmt.Errorf("invalid port %d", h.Port)
	}
	host, err := validateHost(h.Host)
	if err != nil {
		return "", err
	}

	rawPath := h.Path
	if rawPath == "" {
		rawPath = "/"
	} else if !strings.HasPrefix(rawPath, "/") {
		rawPath = "/" + rawPath
	}
	if strings.HasPrefix(rawPath, "//") {
		return "", fmt.Errorf("invalid path %q: must not start with //", h.Path)
	}
	if strings.ContainsRune(rawPath, '#') {
		return "", fmt.Errorf("invalid path %q: must not contain fragment", h.Path)
	}
	for _, r := range rawPath {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid path %q: control character", h.Path)
		}
	}
	parsed, err := url.ParseRequestURI(rawPath)
	if err != nil {
		return "", fmt.Errorf("invalid path %q: %w", h.Path, err)
	}
	if parsed.Scheme != "" || parsed.Host != "" || parsed.Opaque != "" {
		return "", fmt.Errorf("invalid path %q: must not specify scheme or host", h.Path)
	}

	u := &url.URL{
		Scheme:   scheme,
		Host:     net.JoinHostPort(host, strconv.Itoa(h.Port)),
		Path:     parsed.Path,
		RawPath:  parsed.RawPath,
		RawQuery: parsed.RawQuery,
	}
	return u.String(), nil
}

func validateHost(raw string) (string, error) {
	if raw == "" {
		return "127.0.0.1", nil
	}
	for _, r := range raw {
		if r < 0x20 || r == 0x7f || unicode.IsSpace(r) {
			return "", fmt.Errorf("invalid host %q", raw)
		}
	}
	if strings.HasPrefix(raw, "[") && strings.HasSuffix(raw, "]") {
		inner := raw[1 : len(raw)-1]
		if ip := net.ParseIP(inner); ip != nil && ip.To4() == nil {
			return inner, nil
		}
		return "", fmt.Errorf("invalid host %q", raw)
	}
	if ip := net.ParseIP(raw); ip != nil {
		return raw, nil
	}
	if len(raw) > 253 || strings.Contains(raw, "..") || raw[0] == '-' || raw[len(raw)-1] == '-' {
		return "", fmt.Errorf("invalid host %q", raw)
	}
	for i := range len(raw) {
		c := raw[i]
		isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
		isDigit := c >= '0' && c <= '9'
		if !isAlpha && !isDigit && c != '-' && c != '.' && c != '_' {
			return "", fmt.Errorf("invalid host %q", raw)
		}
	}
	return raw, nil
}

// newProbeHTTPClient returns an isolated, redirect-disabled HTTP client with
// strict timeouts and no environment proxy inheritance.
func newProbeHTTPClient(timeout time.Duration) (*http.Client, *http.Transport) {
	dialer := &net.Dialer{Timeout: timeout}
	transport := &http.Transport{
		DialContext:           dialer.DialContext,
		DisableKeepAlives:     true,
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		ExpectContinueTimeout: min(timeout, time.Second),
	}
	client := &http.Client{
		Transport: transport,
		Timeout:   timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	return client, transport
}

// mergeEnv overlays overlay onto base and always returns a non-nil slice so
// exec.Cmd.Env never falls back to inheriting the host os.Environ().
func mergeEnv(base []string, overlay map[string]string) []string {
	merged := make(map[string]string, len(base)+len(overlay))
	for _, kv := range base {
		k, v, ok := strings.Cut(kv, "=")
		if !ok || k == "" {
			continue
		}
		merged[k] = v
	}
	for k, v := range overlay {
		if k == "" {
			continue
		}
		merged[k] = v
	}
	if len(merged) == 0 {
		return []string{}
	}
	return envPairs(merged)
}

func relookupPath(cmd *exec.Cmd) error {
	if cmd == nil || len(cmd.Args) == 0 {
		return nil
	}
	name := cmd.Args[0]
	if strings.ContainsAny(name, "/"+string(filepath.Separator)) {
		return nil
	}
	pathVar := ""
	for _, kv := range cmd.Env {
		if rest, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVar = rest
		}
	}
	if pathVar == "" {
		return nil
	}
	for _, dir := range filepath.SplitList(pathVar) {
		if dir == "" {
			continue
		}
		candidate := filepath.Join(dir, name)
		if zfs.IsExecutableFile(candidate) {
			cmd.Path = candidate
			cmd.Err = nil
			return nil
		}
	}
	return fmt.Errorf("%q not found on PATH", name)
}

func envPairs(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	pairs := make([]string, 0, len(env))
	for _, k := range keys {
		pairs = append(pairs, k+"="+env[k])
	}
	return pairs
}

type limitedBuffer struct {
	mu        sync.Mutex
	buf       bytes.Buffer
	max       int
	truncated bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.buf.Len() < b.max {
		rem := b.max - b.buf.Len()
		if len(p) > rem {
			_, _ = b.buf.Write(p[:rem])
			b.truncated = true
		} else {
			_, _ = b.buf.Write(p)
		}
	} else if len(p) > 0 {
		b.truncated = true
	}
	return len(p), nil
}

func (b *limitedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	s := strings.TrimSpace(b.buf.String())
	if b.truncated {
		if s == "" {
			return "(truncated)"
		}
		return s + " (truncated)"
	}
	return s
}
