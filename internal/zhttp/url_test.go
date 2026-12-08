package zhttp

import (
	"strings"
	"testing"
)

func TestParseHost(t *testing.T) {
	maxLabel := strings.Repeat("a", 63)
	maxHost253 := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 61)
	overHost254 := strings.Repeat("a", 63) + "." + strings.Repeat("b", 63) + "." + strings.Repeat("c", 63) + "." + strings.Repeat("d", 62)

	cases := map[string]struct {
		raw     string
		want    string
		wantErr bool
	}{
		"ipv4 loopback":              {raw: "127.0.0.1", want: "127.0.0.1"},
		"ipv4 unspecified":           {raw: "0.0.0.0", want: "0.0.0.0"},
		"ipv4 private":               {raw: "10.20.30.40", want: "10.20.30.40"},
		"ipv6 bare loopback":         {raw: "::1", want: "::1"},
		"ipv6 bare unspecified":      {raw: "::", want: "::"},
		"ipv6 bare full":             {raw: "2001:db8::1", want: "2001:db8::1"},
		"ipv6 bare canonicalized":    {raw: "2001:0db8:0000:0000:0000:0000:0000:0001", want: "2001:db8::1"},
		"ipv6 bracketed loopback":    {raw: "[::1]", want: "::1"},
		"ipv6 bracketed full":        {raw: "[2001:db8::1]", want: "2001:db8::1"},
		"ipv6 bracketed canonical":   {raw: "[0:0:0:0:0:0:0:1]", want: "::1"},
		"ipv4-mapped ipv6 bare":      {raw: "::ffff:127.0.0.1", want: "::ffff:127.0.0.1"},
		"ipv4-mapped ipv6 bracketed": {raw: "[::ffff:127.0.0.1]", want: "::ffff:127.0.0.1"},
		"dns localhost":              {raw: "localhost", want: "localhost"},
		"dns multi-label":            {raw: "api.internal.local", want: "api.internal.local"},
		"dns digits and hyphens":     {raw: "svc-1.123.example-host.com", want: "svc-1.123.example-host.com"},
		"dns mixed case":             {raw: "Api.Example.COM", want: "Api.Example.COM"},
		"dns single char":            {raw: "a", want: "a"},
		"dns max 63-byte label":      {raw: maxLabel + ".local", want: maxLabel + ".local"},
		"dns max 253-byte host":      {raw: maxHost253, want: maxHost253},

		"empty":                       {raw: "", wantErr: true},
		"space inside":                {raw: "evil host", wantErr: true},
		"leading space":               {raw: " localhost", wantErr: true},
		"trailing space":              {raw: "localhost ", wantErr: true},
		"tab":                         {raw: "localhost\t", wantErr: true},
		"crlf injection":              {raw: "127.0.0.1\r\nX-Injected: 1", wantErr: true},
		"nul byte":                    {raw: "127.0.0.1\x00", wantErr: true},
		"del byte":                    {raw: "127.0.0.1\x7f", wantErr: true},
		"non-ascii utf8":              {raw: "münchen.de", wantErr: true},
		"unicode nbsp":                {raw: "127.0.0.1\u00a0", wantErr: true},
		"path and fragment injection": {raw: "169.254.169.254/latest/meta-data#", wantErr: true},
		"query injection":             {raw: "127.0.0.1?foo=bar", wantErr: true},
		"userinfo injection":          {raw: "evil@127.0.0.1", wantErr: true},
		"fragment injection":          {raw: "127.0.0.1#frag", wantErr: true},
		"backslash":                   {raw: `127.0.0.1\bad`, wantErr: true},
		"percent encoding":            {raw: "127.0.0.1%2f", wantErr: true},
		"ipv6 bare zone":              {raw: "fe80::1%eth0", wantErr: true},
		"ipv6 bracketed zone":         {raw: "[fe80::1%eth0]", wantErr: true},
		"ipv6 bracketed encoded zone": {raw: "[fe80::1%25eth0]", wantErr: true},
		"ipv6 unclosed bracket":       {raw: "[::1", wantErr: true},
		"ipv6 stray close bracket":    {raw: "::1]", wantErr: true},
		"empty brackets":              {raw: "[]", wantErr: true},
		"nested brackets":             {raw: "[[::1]]", wantErr: true},
		"ipv4 in brackets":            {raw: "[127.0.0.1]", wantErr: true},
		"hostname in brackets":        {raw: "[localhost]", wantErr: true},
		"bracketed ipv6 with port":    {raw: "[::1]:8080", wantErr: true},
		"embedded brackets":           {raw: "a[b]c", wantErr: true},
		"ipv4 port smuggling":         {raw: "127.0.0.1:9999", wantErr: true},
		"hostname port smuggling":     {raw: "localhost:8080", wantErr: true},
		"invalid ipv6":                {raw: "not:an:ip", wantErr: true},
		"bare colon":                  {raw: ":", wantErr: true},
		"octal ipv4":                  {raw: "0177.0.0.1", wantErr: true},
		"shorthand ipv4":              {raw: "127.1", wantErr: true},
		"decimal integer ipv4":        {raw: "2130706433", wantErr: true},
		"out of range ipv4":           {raw: "999.999.999.999", wantErr: true},
		"exceeds 253 bytes":           {raw: overHost254, wantErr: true},
		"label exceeds 63 bytes":      {raw: strings.Repeat("a", 64) + ".local", wantErr: true},
		"double dot":                  {raw: "a..b", wantErr: true},
		"leading dot":                 {raw: ".example.com", wantErr: true},
		"trailing dot":                {raw: "example.com.", wantErr: true},
		"single dot":                  {raw: ".", wantErr: true},
		"leading hyphen":              {raw: "-example.com", wantErr: true},
		"trailing hyphen":             {raw: "example-.com", wantErr: true},
		"inner label leading hyphen":  {raw: "a.-b.com", wantErr: true},
		"inner label trailing hyphen": {raw: "a.b-.com", wantErr: true},
		"underscore rejected":         {raw: "my_host.local", wantErr: true},
		"punctuation rejected":        {raw: "a!b.com", wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ParseHost(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatalf("ParseHost(%q) = %q, want error", c.raw, got.String())
				}
				if !got.IsZero() {
					t.Errorf("ParseHost(%q) returned non-zero Host on error", c.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseHost(%q) unexpected error: %v", c.raw, err)
			}
			if got.IsZero() {
				t.Fatalf("ParseHost(%q) returned zero Host", c.raw)
			}
			if got.String() != c.want {
				t.Errorf("ParseHost(%q) = %q, want %q", c.raw, got.String(), c.want)
			}
		})
	}
}

func TestParseHostOrDefault(t *testing.T) {
	fallback := LoopbackHost()

	cases := map[string]struct {
		raw     string
		want    string
		wantErr bool
	}{
		"empty uses fallback": {raw: "", want: "127.0.0.1"},
		"valid overrides":     {raw: "[::1]", want: "::1"},
		"invalid errors":      {raw: "evil@127.0.0.1", wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ParseHostOrDefault(c.raw, fallback)
			if c.wantErr {
				if err == nil {
					t.Fatalf("ParseHostOrDefault(%q) = %q, want error", c.raw, got.String())
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseHostOrDefault(%q): %v", c.raw, err)
			}
			if got.String() != c.want {
				t.Errorf("ParseHostOrDefault(%q) = %q, want %q", c.raw, got.String(), c.want)
			}
		})
	}
}

func TestParseHostOrDefault_zeroFallbackPanics(t *testing.T) {
	t.Run("empty raw", func(t *testing.T) {
		assertPanics(t, func() {
			_, _ = ParseHostOrDefault("", Host{})
		})
	})
	t.Run("non-empty raw", func(t *testing.T) {
		assertPanics(t, func() {
			_, _ = ParseHostOrDefault("localhost", Host{})
		})
	})
}

func TestLoopbackHost(t *testing.T) {
	h := LoopbackHost()
	if h.IsZero() {
		t.Fatal("LoopbackHost() is zero")
	}
	if h.String() != "127.0.0.1" {
		t.Errorf("LoopbackHost().String() = %q, want 127.0.0.1", h.String())
	}
}

func TestHost_IsZero(t *testing.T) {
	var zero Host
	if !zero.IsZero() {
		t.Error("zero Host reported IsZero() == false")
	}
	if LoopbackHost().IsZero() {
		t.Error("LoopbackHost() reported IsZero() == true")
	}
}

func TestHost_String_zeroPanics(t *testing.T) {
	assertPanics(t, func() {
		_ = (Host{}).String()
	})
}

func TestHost_JoinPort(t *testing.T) {
	cases := map[string]struct {
		rawHost string
		port    int
		want    string
		wantErr bool
	}{
		"ipv4 port 1":      {rawHost: "127.0.0.1", port: 1, want: "127.0.0.1:1"},
		"ipv4 port 8080":   {rawHost: "127.0.0.1", port: 8080, want: "127.0.0.1:8080"},
		"ipv4 port 65535":  {rawHost: "127.0.0.1", port: 65535, want: "127.0.0.1:65535"},
		"ipv6 bracketed":   {rawHost: "[::1]", port: 8080, want: "[::1]:8080"},
		"ipv6 bare":        {rawHost: "2001:db8::1", port: 443, want: "[2001:db8::1]:443"},
		"dns hostname":     {rawHost: "localhost", port: 5432, want: "localhost:5432"},
		"port zero":        {rawHost: "127.0.0.1", port: 0, wantErr: true},
		"port negative":    {rawHost: "127.0.0.1", port: -1, wantErr: true},
		"port above 65535": {rawHost: "127.0.0.1", port: 65536, wantErr: true},
		"port 70000":       {rawHost: "localhost", port: 70000, wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			h := mustParseHost(t, c.rawHost)
			got, err := h.JoinPort(c.port)
			if c.wantErr {
				if err == nil {
					t.Fatalf("JoinPort(%d) = %q, want error", c.port, got)
				}
				return
			}
			if err != nil {
				t.Fatalf("JoinPort(%d): %v", c.port, err)
			}
			if got != c.want {
				t.Errorf("JoinPort(%d) = %q, want %q", c.port, got, c.want)
			}
		})
	}
}

func TestHost_JoinPort_zeroPanics(t *testing.T) {
	assertPanics(t, func() {
		_, _ = (Host{}).JoinPort(8080)
	})
}

func TestParseURL(t *testing.T) {
	cases := map[string]struct {
		raw        string
		want       string
		wantScheme string
		wantHost   string
		wantErr    bool
	}{
		"http ipv4 with port and path": {
			raw:        "http://127.0.0.1:8080/healthz",
			want:       "http://127.0.0.1:8080/healthz",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},
		"https dns with query": {
			raw:        "https://api.example.com/v1/items?a=1&b=2",
			want:       "https://api.example.com/v1/items?a=1&b=2",
			wantScheme: "https",
			wantHost:   "api.example.com",
		},
		"http ipv6 with port": {
			raw:        "http://[::1]:8080/ready",
			want:       "http://[::1]:8080/ready",
			wantScheme: "http",
			wantHost:   "::1",
		},
		"https ipv6 without port": {
			raw:        "https://[2001:db8::1]/status",
			want:       "https://[2001:db8::1]/status",
			wantScheme: "https",
			wantHost:   "2001:db8::1",
		},
		"http localhost bare": {
			raw:        "http://localhost",
			want:       "http://localhost",
			wantScheme: "http",
			wantHost:   "localhost",
		},
		"boundary port 1": {
			raw:        "http://127.0.0.1:1/",
			want:       "http://127.0.0.1:1/",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},
		"boundary port 65535": {
			raw:        "http://127.0.0.1:65535/",
			want:       "http://127.0.0.1:65535/",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},

		"empty":                       {raw: "", wantErr: true},
		"space in url":                {raw: "http://127.0.0.1:8080/a b", wantErr: true},
		"leading space":               {raw: " http://127.0.0.1:8080/", wantErr: true},
		"crlf control char":           {raw: "http://127.0.0.1:8080/ok\r\nX: 1", wantErr: true},
		"nul control char":            {raw: "http://127.0.0.1:8080/\x00", wantErr: true},
		"del control char":            {raw: "http://127.0.0.1:8080/\x7f", wantErr: true},
		"file scheme":                 {raw: "file:///etc/passwd", wantErr: true},
		"ftp scheme":                  {raw: "ftp://example.com/file", wantErr: true},
		"gopher scheme":               {raw: "gopher://127.0.0.1:70/", wantErr: true},
		"javascript scheme":           {raw: "javascript:alert(1)", wantErr: true},
		"scheme-relative":             {raw: "//example.com/path", wantErr: true},
		"relative path":               {raw: "/healthz", wantErr: true},
		"userinfo with password":      {raw: "http://user:pass@127.0.0.1:8080/", wantErr: true},
		"userinfo without password":   {raw: "http://user@example.com/", wantErr: true},
		"empty userinfo":              {raw: "http://@example.com/", wantErr: true},
		"opaque http":                 {raw: "http:example.com/path", wantErr: true},
		"opaque https":                {raw: "https:opaque", wantErr: true},
		"empty host triple slash":     {raw: "http:///path", wantErr: true},
		"empty host single slash":     {raw: "http:/path", wantErr: true},
		"empty host with port":        {raw: "http://:8080/path", wantErr: true},
		"ipv4 in brackets":            {raw: "http://[127.0.0.1]:8080/", wantErr: true},
		"hostname in brackets":        {raw: "http://[localhost]:8080/", wantErr: true},
		"invalid host underscore":     {raw: "http://bad_host.local/", wantErr: true},
		"invalid host double dot":     {raw: "http://a..b/", wantErr: true},
		"ipv6 zone in url":            {raw: "http://[fe80::1%25eth0]:8080/", wantErr: true},
		"empty port after colon":      {raw: "http://127.0.0.1:/", wantErr: true},
		"ipv6 empty port after colon": {raw: "http://[::1]:/", wantErr: true},
		"port zero":                   {raw: "http://127.0.0.1:0/", wantErr: true},
		"port out of range":           {raw: "http://127.0.0.1:65536/", wantErr: true},
		"port signed":                 {raw: "http://127.0.0.1:+80/", wantErr: true},
		"port non-numeric":            {raw: "http://127.0.0.1:abc/", wantErr: true},
		"trailing junk after bracket": {raw: "http://[::1]foo/", wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			got, err := ParseURL(c.raw)
			if c.wantErr {
				if err == nil {
					t.Fatalf("ParseURL(%q) = %q, want error", c.raw, got.String())
				}
				if !got.IsZero() {
					t.Errorf("ParseURL(%q) returned non-zero URL on error", c.raw)
				}
				return
			}
			if err != nil {
				t.Fatalf("ParseURL(%q) unexpected error: %v", c.raw, err)
			}
			if got.IsZero() {
				t.Fatalf("ParseURL(%q) returned zero URL", c.raw)
			}
			if got.String() != c.want {
				t.Errorf("String() = %q, want %q", got.String(), c.want)
			}
			if got.Scheme() != c.wantScheme {
				t.Errorf("Scheme() = %q, want %q", got.Scheme(), c.wantScheme)
			}
			if got.Host().String() != c.wantHost {
				t.Errorf("Host() = %q, want %q", got.Host().String(), c.wantHost)
			}
		})
	}
}

func TestBuildEndpointURL(t *testing.T) {
	cases := map[string]struct {
		scheme     string
		rawHost    string
		port       int
		path       string
		want       string
		wantScheme string
		wantHost   string
		wantErr    bool
	}{
		"defaults": {
			rawHost:    "127.0.0.1",
			port:       8080,
			want:       "http://127.0.0.1:8080/",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},
		"https with query preserved": {
			scheme:     "https",
			rawHost:    "localhost",
			port:       8443,
			path:       "/healthz?ready=1&v=2",
			want:       "https://localhost:8443/healthz?ready=1&v=2",
			wantScheme: "https",
			wantHost:   "localhost",
		},
		"percent-encoded slash preserved": {
			scheme:     "http",
			rawHost:    "127.0.0.1",
			port:       8080,
			path:       "/a%2Fb?x=1",
			want:       "http://127.0.0.1:8080/a%2Fb?x=1",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},
		"ipv6 bare host": {
			rawHost:    "::1",
			port:       8080,
			path:       "/ready",
			want:       "http://[::1]:8080/ready",
			wantScheme: "http",
			wantHost:   "::1",
		},
		"ipv6 bracketed host": {
			rawHost:    "[::1]",
			port:       8080,
			path:       "/ready",
			want:       "http://[::1]:8080/ready",
			wantScheme: "http",
			wantHost:   "::1",
		},
		"boundary port 1": {
			scheme:     "http",
			rawHost:    "127.0.0.1",
			port:       1,
			path:       "/",
			want:       "http://127.0.0.1:1/",
			wantScheme: "http",
			wantHost:   "127.0.0.1",
		},
		"boundary port 65535": {
			scheme:     "https",
			rawHost:    "127.0.0.1",
			port:       65535,
			path:       "/",
			want:       "https://127.0.0.1:65535/",
			wantScheme: "https",
			wantHost:   "127.0.0.1",
		},

		"rejects uppercase HTTP scheme":  {scheme: "HTTP", rawHost: "127.0.0.1", port: 8080, wantErr: true},
		"rejects uppercase HTTPS scheme": {scheme: "HTTPS", rawHost: "127.0.0.1", port: 8443, wantErr: true},
		"rejects file scheme":            {scheme: "file", rawHost: "127.0.0.1", port: 8080, wantErr: true},
		"rejects gopher scheme":          {scheme: "gopher", rawHost: "127.0.0.1", port: 8080, wantErr: true},
		"rejects ftp scheme":             {scheme: "ftp", rawHost: "127.0.0.1", port: 8080, wantErr: true},
		"rejects zero port":              {rawHost: "127.0.0.1", port: 0, wantErr: true},
		"rejects negative port":          {rawHost: "127.0.0.1", port: -1, wantErr: true},
		"rejects out-of-range port":      {rawHost: "127.0.0.1", port: 70000, wantErr: true},
		"rejects relative path":          {rawHost: "127.0.0.1", port: 8080, path: "healthz", wantErr: true},
		"rejects scheme-relative path":   {rawHost: "127.0.0.1", port: 8080, path: "//evil.example/leak", wantErr: true},
		"rejects path fragment":          {rawHost: "127.0.0.1", port: 8080, path: "/ok#frag", wantErr: true},
		"rejects path space":             {rawHost: "127.0.0.1", port: 8080, path: "/ok bad", wantErr: true},
		"rejects path crlf":              {rawHost: "127.0.0.1", port: 8080, path: "/ok\r\nX: 1", wantErr: true},
		"rejects path nul":               {rawHost: "127.0.0.1", port: 8080, path: "/ok\x00", wantErr: true},
		"rejects path del":               {rawHost: "127.0.0.1", port: 8080, path: "/ok\x7f", wantErr: true},
		"rejects invalid percent escape": {rawHost: "127.0.0.1", port: 8080, path: "/%zz", wantErr: true},
	}

	for hint, c := range cases {
		t.Run(hint, func(t *testing.T) {
			host := mustParseHost(t, c.rawHost)
			got, err := BuildEndpointURL(c.scheme, host, c.port, c.path)
			if c.wantErr {
				if err == nil {
					t.Fatalf("BuildEndpointURL(%q, %q, %d, %q) = %q, want error", c.scheme, c.rawHost, c.port, c.path, got.String())
				}
				if !got.IsZero() {
					t.Errorf("BuildEndpointURL returned non-zero URL on error")
				}
				return
			}
			if err != nil {
				t.Fatalf("BuildEndpointURL(%q, %q, %d, %q) unexpected error: %v", c.scheme, c.rawHost, c.port, c.path, err)
			}
			if got.IsZero() {
				t.Fatal("BuildEndpointURL returned zero URL")
			}
			if got.String() != c.want {
				t.Errorf("String() = %q, want %q", got.String(), c.want)
			}
			if got.Scheme() != c.wantScheme {
				t.Errorf("Scheme() = %q, want %q", got.Scheme(), c.wantScheme)
			}
			if got.Host().String() != c.wantHost {
				t.Errorf("Host() = %q, want %q", got.Host().String(), c.wantHost)
			}
		})
	}
}

func TestBuildEndpointURL_zeroHostPanics(t *testing.T) {
	assertPanics(t, func() {
		_, _ = BuildEndpointURL("http", Host{}, 8080, "/")
	})
}

func TestURL_IsZero(t *testing.T) {
	var zero URL
	if !zero.IsZero() {
		t.Error("zero URL reported IsZero() == false")
	}
	u, err := ParseURL("http://127.0.0.1:8080/")
	if err != nil {
		t.Fatalf("ParseURL: %v", err)
	}
	if u.IsZero() {
		t.Error("parsed URL reported IsZero() == true")
	}
}

func TestURL_String_zeroPanics(t *testing.T) {
	assertPanics(t, func() {
		_ = (URL{}).String()
	})
}

func TestURL_Scheme_zeroPanics(t *testing.T) {
	assertPanics(t, func() {
		_ = (URL{}).Scheme()
	})
}

func TestURL_Host_zeroPanics(t *testing.T) {
	assertPanics(t, func() {
		_ = (URL{}).Host()
	})
}

func mustParseHost(t *testing.T, raw string) Host {
	t.Helper()
	h, err := ParseHost(raw)
	if err != nil {
		t.Fatalf("ParseHost(%q): %v", raw, err)
	}
	return h
}

func assertPanics(t *testing.T, fn func()) {
	t.Helper()
	defer func() {
		if recover() == nil {
			t.Fatal("expected panic, did not panic")
		}
	}()
	fn()
}
