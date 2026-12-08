package zhttp

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// Host is a validated IPv4 address, IPv6 address, or RFC 1123 DNS hostname
// stored in canonical bare form (without IPv6 brackets) so net.JoinHostPort
// works uniformly. Unexported fields prevent constructing an unvalidated Host.
type Host struct {
	raw string
}

// ParseHost validates raw as an IPv4 address, IPv6 address (bare or bracketed),
// or RFC 1123 ASCII DNS hostname, returning its canonical bare representation.
func ParseHost(raw string) (Host, error) {
	if raw == "" {
		return Host{}, errors.New("zhttp: host cannot be empty")
	}
	for _, r := range raw {
		if r <= ' ' || r == 0x7f || unicode.IsSpace(r) {
			return Host{}, fmt.Errorf("zhttp: host %q contains whitespace or control characters", raw)
		}
		if r > 0x7f {
			return Host{}, fmt.Errorf("zhttp: host %q contains non-ASCII characters", raw)
		}
	}
	if strings.ContainsAny(raw, "/?#@\\%") {
		return Host{}, fmt.Errorf("zhttp: host %q contains disallowed characters", raw)
	}

	if strings.ContainsAny(raw, "[]") {
		if !strings.HasPrefix(raw, "[") || !strings.HasSuffix(raw, "]") {
			return Host{}, fmt.Errorf("zhttp: host %q has malformed brackets", raw)
		}
		inner := raw[1 : len(raw)-1]
		addr, err := netip.ParseAddr(inner)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return Host{}, fmt.Errorf("zhttp: host %q is not a valid IPv6 address", raw)
		}
		canonical := addr.String()
		if err := verifyHostRoundTrip(canonical); err != nil {
			return Host{}, fmt.Errorf("zhttp: host %q: %w", raw, err)
		}
		return Host{raw: canonical}, nil
	}

	if strings.ContainsRune(raw, ':') {
		addr, err := netip.ParseAddr(raw)
		if err != nil || !addr.Is6() || addr.Zone() != "" {
			return Host{}, fmt.Errorf("zhttp: host %q is not a valid IPv6 address", raw)
		}
		canonical := addr.String()
		if err := verifyHostRoundTrip(canonical); err != nil {
			return Host{}, fmt.Errorf("zhttp: host %q: %w", raw, err)
		}
		return Host{raw: canonical}, nil
	}

	if addr, err := netip.ParseAddr(raw); err == nil && addr.Is4() {
		canonical := addr.String()
		if err := verifyHostRoundTrip(canonical); err != nil {
			return Host{}, fmt.Errorf("zhttp: host %q: %w", raw, err)
		}
		return Host{raw: canonical}, nil
	}

	if err := validateDNSName(raw); err != nil {
		return Host{}, fmt.Errorf("zhttp: host %q: %w", raw, err)
	}
	if err := verifyHostRoundTrip(raw); err != nil {
		return Host{}, fmt.Errorf("zhttp: host %q: %w", raw, err)
	}
	return Host{raw: raw}, nil
}

// ParseHostOrDefault returns fallback when raw is empty, otherwise ParseHost(raw).
// Panics if fallback is the zero Host.
func ParseHostOrDefault(raw string, fallback Host) (Host, error) {
	if fallback.IsZero() {
		panic("zhttp: ParseHostOrDefault requires non-zero fallback Host")
	}
	if raw == "" {
		return fallback, nil
	}
	return ParseHost(raw)
}

// LoopbackHost returns the validated IPv4 loopback host (127.0.0.1).
func LoopbackHost() Host {
	return Host{raw: "127.0.0.1"}
}

// IsZero reports whether h is the uninitialized zero Host.
func (h Host) IsZero() bool {
	return h.raw == ""
}

// String returns the canonical bare host string. Panics on the zero Host.
func (h Host) String() string {
	h.requireNonZero()
	return h.raw
}

// JoinPort formats h and port via net.JoinHostPort after checking port is in
// 1..65535. Panics on the zero Host.
func (h Host) JoinPort(port int) (string, error) {
	h.requireNonZero()
	if port < 1 || port > 65535 {
		return "", fmt.Errorf("zhttp: invalid port %d", port)
	}
	return net.JoinHostPort(h.raw, strconv.Itoa(port)), nil
}

// URL is a validated HTTP or HTTPS URL. Unexported fields prevent constructing
// an unvalidated URL.
type URL struct {
	raw    string
	scheme string
	host   Host
}

// ParseURL parses and validates raw as an http or https URL without userinfo or
// opaque data, validating its host and optional port.
func ParseURL(raw string) (URL, error) {
	if raw == "" {
		return URL{}, errors.New("zhttp: url cannot be empty")
	}
	for _, r := range raw {
		if r <= ' ' || r == 0x7f || unicode.IsSpace(r) {
			return URL{}, fmt.Errorf("zhttp: url %q contains whitespace or control characters", raw)
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return URL{}, fmt.Errorf("zhttp: invalid url %q: %w", raw, err)
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return URL{}, fmt.Errorf("zhttp: unsupported url scheme %q", u.Scheme)
	}
	if u.User != nil {
		return URL{}, fmt.Errorf("zhttp: url %q must not contain userinfo", raw)
	}
	if u.Opaque != "" {
		return URL{}, fmt.Errorf("zhttp: url %q must not be opaque", raw)
	}
	host, err := parseURLAuthority(u.Host)
	if err != nil {
		return URL{}, fmt.Errorf("zhttp: url %q: %w", raw, err)
	}
	return URL{
		raw:    u.String(),
		scheme: u.Scheme,
		host:   host,
	}, nil
}

// BuildEndpointURL constructs a validated http/https URL from explicit scheme,
// validated host, port, and request path (including optional query string).
// Empty scheme defaults to "http" and empty path defaults to "/". Panics if
// host is the zero Host.
func BuildEndpointURL(scheme string, host Host, port int, path string) (URL, error) {
	if host.IsZero() {
		panic("zhttp: BuildEndpointURL requires non-zero Host")
	}
	if scheme == "" {
		scheme = "http"
	}
	if scheme != "http" && scheme != "https" {
		return URL{}, fmt.Errorf("zhttp: invalid scheme %q", scheme)
	}
	hostPort, err := host.JoinPort(port)
	if err != nil {
		return URL{}, err
	}

	rawPath := path
	if rawPath == "" {
		rawPath = "/"
	}
	if !strings.HasPrefix(rawPath, "/") {
		return URL{}, fmt.Errorf("zhttp: invalid path %q: must start with /", path)
	}
	if strings.HasPrefix(rawPath, "//") {
		return URL{}, fmt.Errorf("zhttp: invalid path %q: must not start with //", path)
	}
	if strings.ContainsRune(rawPath, '#') {
		return URL{}, fmt.Errorf("zhttp: invalid path %q: must not contain fragment", path)
	}
	for _, r := range rawPath {
		if r <= ' ' || r == 0x7f || unicode.IsSpace(r) {
			return URL{}, fmt.Errorf("zhttp: invalid path %q: contains whitespace or control characters", path)
		}
	}

	parsedPath, err := url.ParseRequestURI(rawPath)
	if err != nil {
		return URL{}, fmt.Errorf("zhttp: invalid path %q: %w", path, err)
	}
	if parsedPath.Scheme != "" || parsedPath.Host != "" || parsedPath.User != nil || parsedPath.Opaque != "" || parsedPath.Fragment != "" {
		return URL{}, fmt.Errorf("zhttp: invalid path %q: must not specify scheme, host, userinfo, or fragment", path)
	}

	u := &url.URL{
		Scheme:   scheme,
		Host:     hostPort,
		Path:     parsedPath.Path,
		RawPath:  parsedPath.RawPath,
		RawQuery: parsedPath.RawQuery,
	}
	return URL{
		raw:    u.String(),
		scheme: scheme,
		host:   host,
	}, nil
}

// IsZero reports whether u is the uninitialized zero URL.
func (u URL) IsZero() bool {
	return u.raw == ""
}

// String returns the validated URL string. Panics on the zero URL.
func (u URL) String() string {
	u.requireNonZero()
	return u.raw
}

// Scheme returns the validated URL scheme ("http" or "https"). Panics on the zero URL.
func (u URL) Scheme() string {
	u.requireNonZero()
	return u.scheme
}

// Host returns the validated URL host. Panics on the zero URL.
func (u URL) Host() Host {
	u.requireNonZero()
	return u.host
}

func (h Host) requireNonZero() {
	if h.raw == "" {
		panic("zhttp: zero-value Host used — construct with ParseHost, ParseHostOrDefault, or LoopbackHost")
	}
}

func (u URL) requireNonZero() {
	if u.raw == "" {
		panic("zhttp: zero-value URL used — construct with ParseURL or BuildEndpointURL")
	}
}

func validateDNSName(raw string) error {
	if len(raw) > 253 {
		return errors.New("exceeds 253 bytes")
	}
	labels := strings.Split(raw, ".")
	for _, label := range labels {
		if label == "" || len(label) > 63 {
			return errors.New("invalid DNS label length")
		}
		if label[0] == '-' || label[len(label)-1] == '-' {
			return errors.New("DNS label must not start or end with '-'")
		}
		for i := range len(label) {
			c := label[i]
			isAlpha := (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z')
			isDigit := c >= '0' && c <= '9'
			if !isAlpha && !isDigit && c != '-' {
				return fmt.Errorf("contains invalid hostname character %q", c)
			}
		}
	}
	// RFC 3696 §2 forbids all-numeric top-level labels, preventing non-canonical
	// IPv4 forms (octal 0177.0.0.1, shorthand 127.1, integer 2130706433) from
	// falling through IPv4 parsing into DNS validation.
	if isAllDigits(labels[len(labels)-1]) {
		return errors.New("top-level DNS label must not be all-numeric")
	}
	return nil
}

func isAllDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func verifyHostRoundTrip(canonical string) error {
	u, err := url.Parse("http://" + net.JoinHostPort(canonical, "80"))
	if err != nil || u.Hostname() != canonical || u.User != nil || u.Path != "" || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("not a valid hostname or IP address")
	}
	return nil
}

func parseURLAuthority(authority string) (Host, error) {
	if authority == "" {
		return Host{}, errors.New("host cannot be empty")
	}
	if strings.HasPrefix(authority, "[") {
		closeIdx := strings.IndexByte(authority, ']')
		if closeIdx < 0 {
			return Host{}, fmt.Errorf("host %q has malformed brackets", authority)
		}
		rawHost := authority[:closeIdx+1]
		rest := authority[closeIdx+1:]
		if rest != "" {
			if !strings.HasPrefix(rest, ":") {
				return Host{}, fmt.Errorf("invalid authority %q", authority)
			}
			if _, err := parsePortString(rest[1:]); err != nil {
				return Host{}, err
			}
		}
		return ParseHost(rawHost)
	}
	if strings.ContainsRune(authority, ':') {
		rawHost, portStr, err := net.SplitHostPort(authority)
		if err != nil {
			return Host{}, fmt.Errorf("invalid authority %q: %w", authority, err)
		}
		if _, err := parsePortString(portStr); err != nil {
			return Host{}, err
		}
		if strings.ContainsRune(rawHost, ':') {
			return Host{}, fmt.Errorf("ipv6 host %q must be bracketed", rawHost)
		}
		return ParseHost(rawHost)
	}
	return ParseHost(authority)
}

func parsePortString(portStr string) (int, error) {
	if !isAllDigits(portStr) {
		return 0, fmt.Errorf("invalid port %q", portStr)
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", portStr)
	}
	return port, nil
}
