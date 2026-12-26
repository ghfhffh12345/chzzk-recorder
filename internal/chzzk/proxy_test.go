package chzzk

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestParseProxyURL(t *testing.T) {
	valid := []struct {
		raw        string
		wantScheme string
		wantHost   string
	}{
		{"http://127.0.0.1:8080", "http", "127.0.0.1"},
		{"HTTP://user:pass@proxy.example:3128", "http", "proxy.example"},
		{"https://proxy.example:8443", "https", "proxy.example"},
		{"socks5://127.0.0.1:1080", "socks5", "127.0.0.1"},
		{"socks5h://u:p@[::1]:1080", "socks5h", "::1"},
	}
	for _, tc := range valid {
		u, err := ParseProxyURL(tc.raw)
		if err != nil {
			t.Fatalf("ParseProxyURL(%q) unexpected error: %v", tc.raw, err)
		}
		if u.Scheme != tc.wantScheme || u.Hostname() != tc.wantHost {
			t.Fatalf("ParseProxyURL(%q) = (%s, %s), want (%s, %s)", tc.raw, u.Scheme, u.Hostname(), tc.wantScheme, tc.wantHost)
		}
	}

	invalid := []string{
		"",
		"   ",
		"127.0.0.1:8080",
		"proxy.example:1080",
		"ftp://user:secret@proxy.example:21",
		"socks4://user:secret@proxy.example:1080",
		"socks5://",
		"socks5://user:secret@",
		"socks5://:1080",
		"http:proxy.example:8080",
		"http://proxy.example:99999",
		"http://proxy.example:abc",
		"socks5://user:secret@[::1",
		"http://user:p@ss@bad host:8080",
	}
	for _, raw := range invalid {
		if _, err := ParseProxyURL(raw); err == nil {
			t.Errorf("ParseProxyURL(%q) succeeded, want error", raw)
		} else if strings.Contains(err.Error(), "secret") || strings.Contains(err.Error(), "p@ss") {
			t.Errorf("ParseProxyURL(%q) leaked credentials: %v", raw, err)
		}
	}
}

func TestRedactProxyURLs(t *testing.T) {
	got := Redact("dial socks5://alice:supersecret@proxy.internal:1080 and socks5h://bob:pw2@127.0.0.1:1081 and https://c:pw3@h.example:8443/x")
	for _, secret := range []string{"alice", "supersecret", "bob", "pw2", "pw3", ":1080", ":1081", ":8443"} {
		if strings.Contains(got, secret) {
			t.Fatalf("Redact leaked %q in %q", secret, got)
		}
	}
	for _, host := range []string{"[URL proxy.internal]", "[URL 127.0.0.1]", "[URL h.example]"} {
		if !strings.Contains(got, host) {
			t.Fatalf("Redact missing %q in %q", host, got)
		}
	}

	u, err := ParseProxyURL("socks5://alice:supersecret@proxy.internal:1080")
	if err != nil {
		t.Fatal(err)
	}
	if label := RedactProxyURL(u); label != "[URL proxy.internal]" {
		t.Fatalf("RedactProxyURL=%q want [URL proxy.internal]", label)
	}
}

func TestProxyConfigEnvAndNoProxy(t *testing.T) {
	mustReq := func(raw string) *http.Request {
		r, err := http.NewRequest(http.MethodGet, raw, nil)
		if err != nil {
			t.Fatal(err)
		}
		return r
	}

	// Explicit proxy ignores NO_PROXY and routes loopback too.
	explicit, err := ResolveProxyConfig("socks5://127.0.0.1:1080", false)
	if err != nil {
		t.Fatal(err)
	}
	fn := explicit.funcWithEnv(func(k string) string {
		if k == "NO_PROXY" {
			return "*"
		}
		return ""
	})
	if u, err := fn(mustReq("http://127.0.0.1:9999/test")); err != nil || u == nil || u.Host != "127.0.0.1:1080" {
		t.Fatalf("explicit proxy should ignore NO_PROXY and loopback: u=%v err=%v", u, err)
	}

	// Disabled proxy ignores all env vars.
	disabled, err := ResolveProxyConfig("http://127.0.0.1:8080", true)
	if err != nil {
		t.Fatal(err)
	}
	fn = disabled.funcWithEnv(func(k string) string {
		if k == "HTTPS_PROXY" || k == "ALL_PROXY" {
			return "http://127.0.0.1:9090"
		}
		return ""
	})
	if u, err := fn(mustReq("https://api.chzzk.naver.com/")); err != nil || u != nil {
		t.Fatalf("disabled proxy should bypass env: u=%v err=%v", u, err)
	}

	// Env fallback: ALL_PROXY used when scheme-specific var is unset; NO_PROXY respected.
	envCfg, err := ResolveProxyConfig("   ", false)
	if err != nil {
		t.Fatal(err)
	}
	env := map[string]string{
		"all_proxy": "socks5://proxy.example:1080",
		"no_proxy":  "bypass.example, .sub.example, *.wild.example, 10.0.0.0/8, 192.168.1.5:8080",
	}
	fn = envCfg.funcWithEnv(func(k string) string { return env[k] })

	cases := []struct {
		target string
		want   string
	}{
		{"https://api.chzzk.naver.com/", "proxy.example:1080"},
		{"http://livecloud.pstatic.net/a.m3u8", "proxy.example:1080"},
		{"https://localhost:8443/", ""},
		{"http://127.0.0.1:8080/", ""},
		{"https://bypass.example/", ""},
		{"https://a.bypass.example/", ""},
		{"https://notbypass.example/", "proxy.example:1080"},
		{"https://a.sub.example/", ""},
		{"https://sub.example/", "proxy.example:1080"},
		{"https://a.wild.example/", ""},
		{"http://10.2.3.4/x", ""},
		{"http://192.168.1.5:8080/x", ""},
		{"http://192.168.1.5:8081/x", "proxy.example:1080"},
	}
	for _, tc := range cases {
		u, err := fn(mustReq(tc.target))
		if err != nil {
			t.Fatalf("target=%s unexpected err=%v", tc.target, err)
		}
		got := ""
		if u != nil {
			got = u.Host
		}
		if got != tc.want {
			t.Errorf("target=%s got=%q want=%q", tc.target, got, tc.want)
		}
	}

	// Scheme-specific HTTPS_PROXY takes precedence over ALL_PROXY and NO_PROXY does not fall through to ALL_PROXY.
	env2 := map[string]string{
		"HTTPS_PROXY": "http://https-proxy.example:8080",
		"ALL_PROXY":   "socks5://all-proxy.example:1080",
		"NO_PROXY":    "skip.example",
	}
	fn2 := envCfg.funcWithEnv(func(k string) string { return env2[k] })
	if u, err := fn2(mustReq("https://api.chzzk.naver.com/")); err != nil || u == nil || u.Host != "https-proxy.example:8080" {
		t.Fatalf("expected HTTPS_PROXY, got u=%v err=%v", u, err)
	}
	if u, err := fn2(mustReq("https://skip.example/")); err != nil || u != nil {
		t.Fatalf("NO_PROXY skip must not fall through to ALL_PROXY, got u=%v err=%v", u, err)
	}
	if u, err := fn2(mustReq("http://plain.example/")); err != nil || u == nil || u.Host != "all-proxy.example:1080" {
		t.Fatalf("expected ALL_PROXY for http when HTTP_PROXY unset, got u=%v err=%v", u, err)
	}

	// ValidateEnv catches invalid ALL_PROXY without leaking credentials.
	badEnv := map[string]string{"ALL_PROXY": "socks4://u:secret@bad:1080"}
	if err := envCfg.validateEnvWith(func(k string) string { return badEnv[k] }); err == nil {
		t.Fatal("expected ValidateEnv error for invalid ALL_PROXY")
	} else if strings.Contains(err.Error(), "secret") {
		t.Fatalf("ValidateEnv leaked credentials: %v", err)
	}
}

func TestHTTPProxyAuthAndFailClosed(t *testing.T) {
	var proxyHits atomic.Int32
	var sawProxyAuth atomic.Bool
	var originHits atomic.Int32
	var originSawProxyAuth atomic.Bool

	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		if r.Header.Get("Proxy-Authorization") != "" {
			originSawProxyAuth.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"content":{"status":"OPEN","liveId":77,"channel":{"channelName":"프록시테스트"},"livePlaybackJson":"{\"media\":[]}"}}`))
	}))
	defer origin.Close()

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte("alice:pass123"))
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proxyHits.Add(1)
		if r.Header.Get("Proxy-Authorization") != wantAuth {
			http.Error(w, "proxy auth required", http.StatusProxyAuthRequired)
			return
		}
		sawProxyAuth.Store(true)
		req, err := http.NewRequestWithContext(r.Context(), r.Method, origin.URL+r.URL.RequestURI(), nil)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		resp, err := http.DefaultTransport.RoundTrip(req)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		for k, vs := range resp.Header {
			for _, v := range vs {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	}))
	defer proxySrv.Close()

	proxyURL, err := ParseProxyURL(strings.Replace(proxySrv.URL, "http://", "http://alice:pass123@", 1))
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(AuthCookies{})
	client.SetProxy(ProxyConfig{URL: proxyURL})
	client.SetBaseURL("http://fake-chzzk.invalid/service/v3/channels/%s/live-detail")

	detail, err := client.GetLiveDetail(context.Background(), "chan1")
	if err != nil {
		t.Fatalf("GetLiveDetail via HTTP proxy failed: %v", err)
	}
	if detail.LiveID != 77 || proxyHits.Load() != 1 || originHits.Load() != 1 {
		t.Fatalf("unexpected counts: detail=%+v proxy=%d origin=%d", detail, proxyHits.Load(), originHits.Load())
	}
	if !sawProxyAuth.Load() {
		t.Fatal("proxy did not receive Proxy-Authorization")
	}
	if originSawProxyAuth.Load() {
		t.Fatal("origin unexpectedly received Proxy-Authorization")
	}

	// Fail-closed: unreachable proxy must not fall back directly to origin.
	originHits.Store(0)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()
	deadProxy, err := ParseProxyURL("http://" + closedAddr)
	if err != nil {
		t.Fatal(err)
	}
	client.SetProxy(ProxyConfig{URL: deadProxy})
	client.SetBaseURL(origin.URL + "/service/v3/channels/%s/live-detail")
	if _, err := client.GetLiveDetail(context.Background(), "chan1"); err == nil {
		t.Fatal("expected error with unreachable proxy")
	}
	if originHits.Load() != 0 {
		t.Fatalf("fail-closed violated: origin received %d direct request(s)", originHits.Load())
	}
}

func TestSOCKS5RemoteDNSAndAuth(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"code":200,"content":{"status":"OPEN","liveId":99,"channel":{"channelName":"삭스"},"livePlaybackJson":"{\"media\":[]}"}}`))
	}))
	defer origin.Close()
	originAddr := strings.TrimPrefix(origin.URL, "http://")

	var (
		mu       sync.Mutex
		sawHost  string
		sawATYP  byte
		authOK   bool
	)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveTestSOCKS5(ln, "u1", "p1", originAddr, func(atyp byte, host string, authed bool) {
		mu.Lock()
		sawATYP = atyp
		sawHost = host
		authOK = authed
		mu.Unlock()
	})

	// Use socks5:// (not socks5h://) to verify Go's net/http performs remote DNS resolution.
	proxyURL, err := ParseProxyURL("socks5://u1:p1@" + ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	client := NewClient(AuthCookies{})
	client.SetProxy(ProxyConfig{URL: proxyURL})
	client.SetBaseURL("http://remote-dns.invalid/service/v3/channels/%s/live-detail")

	detail, err := client.GetLiveDetail(context.Background(), "chan1")
	if err != nil {
		t.Fatalf("GetLiveDetail via SOCKS5 failed: %v", err)
	}
	if detail.LiveID != 99 {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	mu.Lock()
	defer mu.Unlock()
	if !authOK || sawATYP != 0x03 || sawHost != "remote-dns.invalid" {
		t.Fatalf("unexpected SOCKS5 handshake: authOK=%v atyp=0x%02x host=%q", authOK, sawATYP, sawHost)
	}
}

func serveTestSOCKS5(ln net.Listener, wantUser, wantPass, targetAddr string, onConnect func(atyp byte, host string, authed bool)) {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return
		}
		go func(c net.Conn) {
			defer c.Close()
			hdr := make([]byte, 2)
			if _, err := io.ReadFull(c, hdr); err != nil || hdr[0] != 0x05 {
				return
			}
			methods := make([]byte, hdr[1])
			if _, err := io.ReadFull(c, methods); err != nil {
				return
			}
			// Require RFC 1929 username/password auth (0x02).
			if _, err := c.Write([]byte{0x05, 0x02}); err != nil {
				return
			}
			ver := make([]byte, 2)
			if _, err := io.ReadFull(c, ver); err != nil || ver[0] != 0x01 {
				return
			}
			user := make([]byte, ver[1])
			if _, err := io.ReadFull(c, user); err != nil {
				return
			}
			plen := make([]byte, 1)
			if _, err := io.ReadFull(c, plen); err != nil {
				return
			}
			pass := make([]byte, plen[0])
			if _, err := io.ReadFull(c, pass); err != nil {
				return
			}
			authed := string(user) == wantUser && string(pass) == wantPass
			if !authed {
				_, _ = c.Write([]byte{0x01, 0x01})
				return
			}
			if _, err := c.Write([]byte{0x01, 0x00}); err != nil {
				return
			}

			req := make([]byte, 4)
			if _, err := io.ReadFull(c, req); err != nil || req[0] != 0x05 || req[1] != 0x01 {
				return
			}
			atyp := req[3]
			var host string
			switch atyp {
			case 0x01:
				ip := make([]byte, 4)
				if _, err := io.ReadFull(c, ip); err != nil {
					return
				}
				host = net.IP(ip).String()
			case 0x03:
				dlen := make([]byte, 1)
				if _, err := io.ReadFull(c, dlen); err != nil {
					return
				}
				dom := make([]byte, dlen[0])
				if _, err := io.ReadFull(c, dom); err != nil {
					return
				}
				host = string(dom)
			default:
				return
			}
			portBuf := make([]byte, 2)
			if _, err := io.ReadFull(c, portBuf); err != nil {
				return
			}
			_ = binary.BigEndian.Uint16(portBuf)
			if onConnect != nil {
				onConnect(atyp, host, authed)
			}

			upstream, err := net.Dial("tcp", targetAddr)
			if err != nil {
				_, _ = c.Write([]byte{0x05, 0x05, 0x00, 0x01, 0, 0, 0, 0, 0, 0})
				return
			}
			defer upstream.Close()
			if _, err := c.Write([]byte{0x05, 0x00, 0x00, 0x01, 0, 0, 0, 0, 0, 0}); err != nil {
				return
			}
			done := make(chan struct{}, 2)
			go func() {
				_, _ = io.Copy(upstream, c)
				done <- struct{}{}
			}()
			go func() {
				_, _ = io.Copy(c, upstream)
				done <- struct{}{}
			}()
			<-done
		}(conn)
	}
}
