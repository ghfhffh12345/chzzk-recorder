package recorder

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chzzk-recorder/internal/chzzk"
)

func TestEndToEndSOCKS5ProxyRoutesAllClientsAndRedactsLog(t *testing.T) {
	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte, len(segFiles))
	for _, name := range segFiles {
		b, err := os.ReadFile(filepath.Join(hlsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		segBytes[name] = b
	}

	var (
		mu             sync.Mutex
		apiHits        int
		masterHits     int
		mediaHits      int
		segmentHits    int
		cdnSawCookie   bool
		sawATYPDomain  = make(map[string]bool)
		authPassCount  atomic.Int32
	)

	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/testchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		apiHits++
		mu.Unlock()
		pb := map[string]any{
			"media": []map[string]any{
				{
					"mediaId":  "HLS",
					"protocol": "HLS",
					"path":     "http://cdn.invalid/live/master.m3u8",
				},
			},
		}
		pbBytes, _ := json.Marshal(pb)
		resp := map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":           "OPEN",
				"liveId":           555,
				"liveTitle":        "프록시 녹화 테스트",
				"openDate":         "2026-12-26 12:00:00",
				"channel":          map[string]any{"channelName": "테스터"},
				"livePlaybackJson": string(pbBytes),
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})
	mux.HandleFunc("/live/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		masterHits++
		if r.Header.Get("Cookie") != "" {
			cdnSawCookie = true
		}
		mu.Unlock()
		_, _ = io.WriteString(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS=\"avc1.4d401f,mp4a.40.2\"\nhttp://cdn.invalid/live/1080p/chunklist.m3u8\n")
	})
	mux.HandleFunc("/live/1080p/chunklist.m3u8", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		mediaHits++
		if r.Header.Get("Cookie") != "" {
			cdnSawCookie = true
		}
		mu.Unlock()
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
		b.WriteString("#EXT-X-MAP:URI=\"init.mp4\"\n")
		now := time.Now().UTC().Add(-4 * time.Second)
		for i, name := range segFiles {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n#EXTINF:1.0,\n%s\n", now.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano), name)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = io.WriteString(w, b.String())
	})
	mux.HandleFunc("/live/1080p/init.mp4", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		if r.Header.Get("Cookie") != "" {
			cdnSawCookie = true
		}
		mu.Unlock()
		_, _ = w.Write(initData)
	})
	mux.HandleFunc("/live/1080p/", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		segmentHits++
		if r.Header.Get("Cookie") != "" {
			cdnSawCookie = true
		}
		mu.Unlock()
		name := strings.TrimPrefix(r.URL.Path, "/live/1080p/")
		data, ok := segBytes[name]
		if !ok {
			http.NotFound(w, r)
			return
		}
		_, _ = w.Write(data)
	})

	origin := httptest.NewServer(mux)
	defer origin.Close()
	originAddr := strings.TrimPrefix(origin.URL, "http://")

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	go serveRecorderTestSOCKS5(ln, "proxyuser", "supersecretpw", originAddr, func(atyp byte, host string) {
		authPassCount.Add(1)
		if atyp == 0x03 {
			mu.Lock()
			sawATYPDomain[host] = true
			mu.Unlock()
		}
	})

	outDir := t.TempDir()
	var logBuf bytes.Buffer
	rec, err := New(Options{
		ChannelID:  "testchan",
		OutputDir:  outDir,
		Format:     "ts",
		Quality:    "best",
		Once:       true,
		Proxy:      "socks5://proxyuser:supersecretpw@" + ln.Addr().String(),
		Cookies:    chzzk.AuthCookies{NIDAut: "aut_secret", NIDSes: "ses_secret"},
		APIBaseURL: "http://api.invalid/service/v3/channels/%s/live-detail",
		Out:        &logBuf,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	logs := logBuf.String()
	if !strings.Contains(logs, "proxy enabled: [URL 127.0.0.1]") {
		t.Fatalf("expected redacted proxy enabled log, got:\n%s", logs)
	}
	for _, secret := range []string{"proxyuser", "supersecretpw", "socks5://", "aut_secret", "ses_secret"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("log leaked %q:\n%s", secret, logs)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	if apiHits == 0 || masterHits == 0 || mediaHits == 0 || segmentHits == 0 {
		t.Fatalf("expected all endpoints hit via proxy: api=%d master=%d media=%d seg=%d", apiHits, masterHits, mediaHits, segmentHits)
	}
	if cdnSawCookie {
		t.Fatal("CDN/playlist request unexpectedly carried Cookie header")
	}
	if !sawATYPDomain["api.invalid"] || !sawATYPDomain["cdn.invalid"] {
		t.Fatalf("expected remote DNS ATYP=0x03 for api.invalid and cdn.invalid, got %v", sawATYPDomain)
	}
	if authPassCount.Load() == 0 {
		t.Fatal("expected SOCKS5 RFC 1929 authentication")
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var recorded int64
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ts") {
			info, err := e.Info()
			if err == nil {
				recorded = info.Size()
			}
		}
	}
	if recorded == 0 {
		t.Fatalf("expected non-empty .ts recording in %s, entries=%v\nlogs:\n%s", outDir, entries, logs)
	}
}

func TestRecorderProxyFailClosedAndDisableOverridesBadEnv(t *testing.T) {
	var originHits atomic.Int32
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		originHits.Add(1)
		http.Error(w, "should not be reached", http.StatusInternalServerError)
	}))
	defer origin.Close()

	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	closedAddr := ln.Addr().String()
	_ = ln.Close()

	var logBuf bytes.Buffer
	rec, err := New(Options{
		ChannelID:  "testchan",
		OutputDir:  t.TempDir(),
		Format:     "ts",
		Once:       true,
		Proxy:      "http://" + closedAddr,
		APIBaseURL: origin.URL + "/service/v3/channels/%s/live-detail",
		Out:        &logBuf,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(context.Background()); err == nil {
		t.Fatal("expected Run error when proxy is unreachable")
	}
	if originHits.Load() != 0 {
		t.Fatalf("fail-closed violated: origin hit %d times", originHits.Load())
	}

	// Invalid ALL_PROXY fails fast in New when env fallback is active.
	t.Setenv("ALL_PROXY", "socks4://u:supersecret@bad:1080")
	if _, err := New(Options{ChannelID: "testchan", OutputDir: t.TempDir(), Format: "ts", Out: &logBuf}); err == nil {
		t.Fatal("expected New to fail fast on invalid ALL_PROXY")
	} else if strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("New leaked credentials: %v", err)
	}

	// DisableProxy (--proxy="") bypasses invalid env vars.
	rec2, err := New(Options{ChannelID: "testchan", OutputDir: t.TempDir(), Format: "ts", DisableProxy: true, Out: &logBuf})
	if err != nil {
		t.Fatalf("expected DisableProxy to bypass invalid ALL_PROXY, got %v", err)
	}
	_ = rec2.Close()
}

func serveRecorderTestSOCKS5(ln net.Listener, wantUser, wantPass, targetAddr string, onConnect func(atyp byte, host string)) {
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
			if string(user) != wantUser || string(pass) != wantPass {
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
				onConnect(atyp, host)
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
