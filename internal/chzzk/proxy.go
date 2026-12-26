package chzzk

import (
	"crypto/tls"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"
)

// ProxyConfig controls proxy resolution for chzzk-recorder HTTP clients.
// When Disable is true, all proxy environment variables are ignored.
// When URL is non-nil, every request uses URL and NO_PROXY is ignored.
// Otherwise, HTTP_PROXY/HTTPS_PROXY/NO_PROXY apply with ALL_PROXY fallback.
type ProxyConfig struct {
	URL     *url.URL
	Disable bool
}

// ResolveProxyConfig parses an explicit proxy setting and disable flag into a ProxyConfig.
// An empty or whitespace-only raw value (with disable false) falls back to environment variables.
func ResolveProxyConfig(raw string, disable bool) (ProxyConfig, error) {
	if disable {
		return ProxyConfig{Disable: true}, nil
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ProxyConfig{}, nil
	}
	u, err := ParseProxyURL(trimmed)
	if err != nil {
		return ProxyConfig{}, err
	}
	return ProxyConfig{URL: u}, nil
}

// ParseProxyURL strictly validates a proxy URL requiring an explicit supported scheme and host.
// Supported schemes are http, https, socks5, and socks5h (socks5 resolves DNS remotely in Go's net/http).
// Returned errors never include raw URLs or credentials.
func ParseProxyURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errors.New("proxy URL must not be empty")
	}
	if !strings.Contains(trimmed, "://") {
		return nil, errors.New("proxy URL must include scheme (http, https, socks5, or socks5h)")
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return nil, errors.New("invalid proxy URL")
	}
	if u.Scheme == "" {
		return nil, errors.New("proxy URL must include scheme (http, https, socks5, or socks5h)")
	}
	scheme := strings.ToLower(u.Scheme)
	switch scheme {
	case "http", "https", "socks5", "socks5h":
	default:
		return nil, fmt.Errorf("unsupported proxy scheme %q (supported: http, https, socks5, socks5h)", scheme)
	}
	if u.Opaque != "" || u.Hostname() == "" {
		return nil, errors.New("proxy URL must include a host")
	}
	if p := u.Port(); p != "" {
		portNum, perr := strconv.Atoi(p)
		if perr != nil || portNum < 1 || portNum > 65535 {
			return nil, errors.New("proxy URL contains an invalid port")
		}
	}
	cp := *u
	cp.Scheme = scheme
	return &cp, nil
}

// RedactProxyURL formats a proxy URL as [URL host] without scheme, port, path, or credentials.
func RedactProxyURL(u *url.URL) string {
	if u == nil || u.Hostname() == "" {
		return "[URL]"
	}
	return "[URL " + u.Hostname() + "]"
}

// Func returns the http.Transport.Proxy function for this configuration.
func (p ProxyConfig) Func() func(*http.Request) (*url.URL, error) {
	return p.funcWithEnv(os.Getenv)
}

func (p ProxyConfig) funcWithEnv(getenv func(string) string) func(*http.Request) (*url.URL, error) {
	if p.Disable {
		return func(*http.Request) (*url.URL, error) {
			return nil, nil
		}
	}
	if p.URL != nil {
		fixed := *p.URL
		return func(*http.Request) (*url.URL, error) {
			cp := fixed
			return &cp, nil
		}
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	return func(req *http.Request) (*url.URL, error) {
		return proxyFromEnv(req, getenv)
	}
}

// ValidateEnv validates any configured HTTP_PROXY, HTTPS_PROXY, or ALL_PROXY environment
// variables when the config relies on environment fallback.
func (p ProxyConfig) ValidateEnv() error {
	return p.validateEnvWith(os.Getenv)
}

func (p ProxyConfig) validateEnvWith(getenv func(string) string) error {
	if p.Disable || p.URL != nil {
		return nil
	}
	if getenv == nil {
		getenv = os.Getenv
	}
	checks := []struct {
		label string
		keys  []string
	}{
		{"HTTPS_PROXY", []string{"HTTPS_PROXY", "https_proxy"}},
		{"HTTP_PROXY", []string{"HTTP_PROXY", "http_proxy"}},
		{"ALL_PROXY", []string{"ALL_PROXY", "all_proxy"}},
	}
	for _, c := range checks {
		if val := getEnvAny(getenv, c.keys...); val != "" {
			if _, err := ParseProxyURL(val); err != nil {
				return fmt.Errorf("invalid %s: %w", c.label, err)
			}
		}
	}
	return nil
}

// ResolveForURL returns the effective proxy URL for rawURL under this configuration.
func (p ProxyConfig) ResolveForURL(rawURL string) (*url.URL, error) {
	return p.resolveForURLWith(rawURL, os.Getenv)
}

func (p ProxyConfig) resolveForURLWith(rawURL string, getenv func(string) string) (*url.URL, error) {
	req, err := http.NewRequest(http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	return p.funcWithEnv(getenv)(req)
}

// NewDefaultTransport clones http.DefaultTransport with ProxyConfig and TLS 1.2+ applied.
func NewDefaultTransport(proxy ProxyConfig) *http.Transport {
	var t *http.Transport
	if base, ok := http.DefaultTransport.(*http.Transport); ok {
		t = base.Clone()
	} else {
		t = &http.Transport{
			DialContext: (&net.Dialer{
				KeepAlive: 30 * time.Second,
			}).DialContext,
			ForceAttemptHTTP2: true,
		}
	}
	t.Proxy = proxy.Func()
	if t.TLSClientConfig == nil {
		t.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	} else if t.TLSClientConfig.MinVersion < tls.VersionTLS12 {
		t.TLSClientConfig = t.TLSClientConfig.Clone()
		t.TLSClientConfig.MinVersion = tls.VersionTLS12
	}
	return t
}

func getEnvAny(getenv func(string) string, keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

func proxyFromEnv(req *http.Request, getenv func(string) string) (*url.URL, error) {
	if req == nil || req.URL == nil {
		return nil, nil
	}
	scheme := strings.ToLower(req.URL.Scheme)
	var raw string
	switch scheme {
	case "https":
		raw = getEnvAny(getenv, "HTTPS_PROXY", "https_proxy")
	case "http":
		raw = getEnvAny(getenv, "HTTP_PROXY", "http_proxy")
	}
	// Only fall back to ALL_PROXY when the scheme-specific env var is unset.
	if raw == "" {
		raw = getEnvAny(getenv, "ALL_PROXY", "all_proxy")
	}
	if raw == "" {
		return nil, nil
	}
	proxyURL, err := ParseProxyURL(raw)
	if err != nil {
		return nil, err
	}
	if !shouldUseEnvProxy(req.URL, getEnvAny(getenv, "NO_PROXY", "no_proxy")) {
		return nil, nil
	}
	return proxyURL, nil
}

func shouldUseEnvProxy(u *url.URL, noProxy string) bool {
	if u == nil {
		return false
	}
	addr := canonicalTargetAddr(u)
	if addr == "" {
		return true
	}
	host, port, err := net.SplitHostPort(addr)
	if err != nil {
		return false
	}
	lowerHost := strings.ToLower(strings.TrimSpace(host))
	if lowerHost == "localhost" {
		return false
	}
	var ip net.IP
	if nip, perr := netip.ParseAddr(lowerHost); perr == nil {
		ip = net.IP(nip.AsSlice())
		if ip.IsLoopback() {
			return false
		}
	}

	for _, entry := range strings.Split(noProxy, ",") {
		p := strings.ToLower(strings.TrimSpace(entry))
		if p == "" {
			continue
		}
		if p == "*" {
			return false
		}
		if _, cidr, cerr := net.ParseCIDR(p); cerr == nil {
			if ip != nil && cidr.Contains(ip) {
				return false
			}
			continue
		}
		phost, pport, serr := net.SplitHostPort(p)
		if serr == nil {
			if phost == "" {
				continue
			}
			if strings.HasPrefix(phost, "[") && strings.HasSuffix(phost, "]") {
				phost = phost[1 : len(phost)-1]
			}
		} else {
			phost = p
		}
		if pip := net.ParseIP(phost); pip != nil {
			if ip != nil && pip.Equal(ip) && (pport == "" || pport == port) {
				return false
			}
			continue
		}
		if phost == "" || ip != nil {
			continue
		}
		if strings.HasPrefix(phost, "*.") {
			phost = phost[1:]
		}
		matchHost := false
		if phost[0] != '.' {
			matchHost = true
			phost = "." + phost
		}
		if (strings.HasSuffix(lowerHost, phost) || (matchHost && lowerHost == phost[1:])) && (pport == "" || pport == port) {
			return false
		}
	}
	return true
}

func canonicalTargetAddr(u *url.URL) string {
	host := u.Hostname()
	if host == "" {
		return ""
	}
	port := u.Port()
	if port == "" {
		switch strings.ToLower(u.Scheme) {
		case "https":
			port = "443"
		case "http":
			port = "80"
		case "socks5", "socks5h":
			port = "1080"
		}
	}
	return net.JoinHostPort(host, port)
}
