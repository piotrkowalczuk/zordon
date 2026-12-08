package zhttp

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestClient_Download(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			_, _ = w.Write([]byte("payload-bytes"))
		case "/redirect":
			http.Redirect(w, r, "/ok", http.StatusFound)
		case "/missing":
			http.Error(w, "not found", http.StatusNotFound)
		case "/huge":
			_, _ = w.Write([]byte(strings.Repeat("x", 128)))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{Timeout: 5 * time.Second})
	defer client.CloseIdleConnections()

	cases := map[string]struct {
		rawURL   string
		maxBytes int64
		want     string
		wantErr  string
	}{
		"direct ok": {
			rawURL:   srv.URL + "/ok",
			maxBytes: 64,
			want:     "payload-bytes",
		},
		"follows redirect": {
			rawURL:   srv.URL + "/redirect",
			maxBytes: 64,
			want:     "payload-bytes",
		},
		"http 404": {
			rawURL:   srv.URL + "/missing",
			maxBytes: 64,
			wantErr:  "HTTP 404",
		},
		"exceeds maxBytes": {
			rawURL:   srv.URL + "/huge",
			maxBytes: 32,
			wantErr:  "exceeds limit 32",
		},
		"rejects file scheme": {
			rawURL:   "file:///etc/passwd",
			maxBytes: 64,
			wantErr:  "unsupported url scheme",
		},
		"rejects userinfo": {
			rawURL:   "http://user:pass@127.0.0.1:8080/ok",
			maxBytes: 64,
			wantErr:  "userinfo",
		},
		"rejects whitespace in url": {
			rawURL:   srv.URL + "/ok bad",
			maxBytes: 64,
			wantErr:  "whitespace or control",
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			var buf bytes.Buffer
			_, err := client.Download(t.Context(), c.rawURL, c.maxBytes, &buf)
			if c.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), c.wantErr) {
					t.Fatalf("Download(%s) err = %v, want substring %q", c.rawURL, err, c.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatalf("Download(%s): %v", c.rawURL, err)
			}
			if buf.String() != c.want {
				t.Errorf("Download(%s) = %q, want %q", c.rawURL, buf.String(), c.want)
			}
		})
	}
}

func TestNewClient_options(t *testing.T) {
	t.Run("defaults enable proxy, keep-alives, and redirect policy", func(t *testing.T) {
		c := NewClient(Options{Timeout: 2 * time.Second})
		defer c.CloseIdleConnections()

		tr, ok := c.hc.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("Transport type = %T, want *http.Transport", c.hc.Transport)
		}
		if tr.Proxy == nil {
			t.Error("default Transport.Proxy = nil, want http.ProxyFromEnvironment")
		}
		if tr.DisableKeepAlives {
			t.Error("default Transport.DisableKeepAlives = true, want false")
		}
		if err := c.hc.CheckRedirect(&http.Request{}, nil); err != nil {
			t.Errorf("default CheckRedirect(0 hops) = %v, want nil", err)
		}
	})

	t.Run("disable flags configure isolated transport and redirect policy", func(t *testing.T) {
		timeout := 250 * time.Millisecond
		c := NewClient(Options{
			Timeout:               timeout,
			DialTimeout:           timeout,
			TLSHandshakeTimeout:   timeout,
			ResponseHeaderTimeout: timeout,
			DisableRedirects:      true,
			DisableProxy:          true,
			DisableKeepAlives:     true,
		})
		defer c.CloseIdleConnections()

		if c.hc.Timeout != timeout {
			t.Errorf("Timeout = %v, want %v", c.hc.Timeout, timeout)
		}
		tr, ok := c.hc.Transport.(*http.Transport)
		if !ok {
			t.Fatalf("Transport type = %T, want *http.Transport", c.hc.Transport)
		}
		if tr.Proxy != nil {
			t.Error("Transport.Proxy != nil when DisableProxy=true")
		}
		if !tr.DisableKeepAlives {
			t.Error("Transport.DisableKeepAlives = false when DisableKeepAlives=true")
		}
		if tr.TLSHandshakeTimeout != timeout {
			t.Errorf("TLSHandshakeTimeout = %v, want %v", tr.TLSHandshakeTimeout, timeout)
		}
		if tr.ResponseHeaderTimeout != timeout {
			t.Errorf("ResponseHeaderTimeout = %v, want %v", tr.ResponseHeaderTimeout, timeout)
		}
		if err := c.hc.CheckRedirect(nil, nil); !errors.Is(err, http.ErrUseLastResponse) {
			t.Errorf("CheckRedirect = %v, want http.ErrUseLastResponse", err)
		}
	})
}

func TestNewClient_zeroTimeoutPanics(t *testing.T) {
	assertPanics(t, func() {
		_ = NewClient(Options{})
	})
}

func TestClient_CloseIdleConnections_nilPanics(t *testing.T) {
	t.Run("nil client", func(t *testing.T) {
		assertPanics(t, func() {
			var c *Client
			c.CloseIdleConnections()
		})
	})
	t.Run("zero client", func(t *testing.T) {
		assertPanics(t, func() {
			(&Client{}).CloseIdleConnections()
		})
	})
}

func TestClient_Probe(t *testing.T) {
	var redirectTargetHits atomic.Int32
	redirectTarget := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		redirectTargetHits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer redirectTarget.Close()

	largeBody := strings.Repeat("a", 128<<10)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ready"))
		case "/fail":
			w.WriteHeader(http.StatusServiceUnavailable)
		case "/redirect":
			http.Redirect(w, r, redirectTarget.URL, http.StatusFound)
		case "/large":
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(largeBody))
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	client := NewClient(Options{
		Timeout:           5 * time.Second,
		DisableRedirects:  true,
		DisableProxy:      true,
		DisableKeepAlives: true,
	})
	defer client.CloseIdleConnections()

	cases := map[string]struct {
		path          string
		maxDrainBytes int64
		wantStatus    int
	}{
		"200 ok": {
			path:          "/ok",
			maxDrainBytes: 1024,
			wantStatus:    http.StatusOK,
		},
		"503 failure status": {
			path:          "/fail",
			maxDrainBytes: 1024,
			wantStatus:    http.StatusServiceUnavailable,
		},
		"302 not followed": {
			path:          "/redirect",
			maxDrainBytes: 1024,
			wantStatus:    http.StatusFound,
		},
		"large body drained with cap": {
			path:          "/large",
			maxDrainBytes: 1024,
			wantStatus:    http.StatusOK,
		},
		"zero drain limit": {
			path:          "/large",
			maxDrainBytes: 0,
			wantStatus:    http.StatusOK,
		},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			u, err := ParseURL(srv.URL + c.path)
			if err != nil {
				t.Fatalf("ParseURL: %v", err)
			}
			got, err := client.Probe(t.Context(), u, c.maxDrainBytes)
			if err != nil {
				t.Fatalf("Probe(%s): %v", c.path, err)
			}
			if got != c.wantStatus {
				t.Errorf("Probe(%s) status = %d, want %d", c.path, got, c.wantStatus)
			}
		})
	}

	if got := redirectTargetHits.Load(); got != 0 {
		t.Errorf("redirect target hit %d times, want 0", got)
	}
}

func TestClient_Probe_disableProxyIgnoresEnv(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	t.Setenv("HTTP_PROXY", "http://127.0.0.1:1")
	t.Setenv("http_proxy", "http://127.0.0.1:1")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	u, err := ParseURL(srv.URL + "/")
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	client := NewClient(Options{
		Timeout:           2 * time.Second,
		DisableProxy:      true,
		DisableKeepAlives: true,
	})
	defer client.CloseIdleConnections()

	status, err := client.Probe(t.Context(), u, 1024)
	if err != nil {
		t.Fatalf("Probe with DisableProxy=true failed: %v", err)
	}
	if status != http.StatusNoContent {
		t.Errorf("status = %d, want %d", status, http.StatusNoContent)
	}
}

func TestClient_Probe_panics(t *testing.T) {
	validClient := NewClient(Options{Timeout: time.Second})
	defer validClient.CloseIdleConnections()

	validURL, err := ParseURL("http://127.0.0.1:8080/")
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}

	t.Run("nil client", func(t *testing.T) {
		assertPanics(t, func() {
			var c *Client
			_, _ = c.Probe(t.Context(), validURL, 0)
		})
	})
	t.Run("zero client", func(t *testing.T) {
		assertPanics(t, func() {
			_, _ = (&Client{}).Probe(t.Context(), validURL, 0)
		})
	})
	t.Run("nil context", func(t *testing.T) {
		assertPanics(t, func() {
			var nilCtx context.Context
			_, _ = validClient.Probe(nilCtx, validURL, 0)
		})
	})
	t.Run("zero target URL", func(t *testing.T) {
		assertPanics(t, func() {
			_, _ = validClient.Probe(t.Context(), URL{}, 0)
		})
	})
	t.Run("negative maxDrainBytes", func(t *testing.T) {
		assertPanics(t, func() {
			_, _ = validClient.Probe(t.Context(), validURL, -1)
		})
	})
}
