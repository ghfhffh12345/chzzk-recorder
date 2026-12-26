package continuity

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/hls"
	"chzzk-recorder/internal/report"
)

func makeDummyTSPacket() []byte {
	pkt := make([]byte, 188)
	pkt[0] = 0x47
	return pkt
}

func TestEngineEndlistMarksBroadcastEnded(t *testing.T) {
	ts := makeDummyTSPacket()
	var hits atomic.Int32
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			n := hits.Add(1)
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
			count := 2
			if n >= 2 {
				count = 3
			}
			for i := 0; i < count; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			if n >= 2 {
				b.WriteString("#EXT-X-ENDLIST\n")
			}
			_, _ = w.Write([]byte(b.String()))
		default:
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var out bytes.Buffer
	eng := NewEngine(Config{
		LiveID:      100,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := eng.Run(ctx)

	if !res.Boundary || !res.Ended || res.Reason != "broadcast_ended" {
		t.Fatalf("expected broadcast_ended boundary result, got %+v", res)
	}
	if res.SegmentsWritten != 3 {
		t.Fatalf("expected 3 segments written before exit, got %d", res.SegmentsWritten)
	}
	if out.Len() != 3*len(ts) {
		t.Fatalf("expected %d bytes written, got %d", 3*len(ts), out.Len())
	}
}

func TestManifestReadTimeout(t *testing.T) {
	live := &Manifest{Mode: chzzk.ModeHLS, History: false}
	hist := &Manifest{Mode: chzzk.ModeHLS, History: true}
	llhls := &Manifest{Mode: chzzk.ModeLLHLS, History: false}

	if got := manifestReadTimeout(live, false, nil, 15*time.Second); got != 5*time.Second {
		t.Fatalf("live timeout=%v want 5s", got)
	}
	if got := manifestReadTimeout(hist, false, nil, 15*time.Second); got != 15*time.Second {
		t.Fatalf("history timeout=%v want 15s", got)
	}
	if got := manifestReadTimeout(hist, false, nil, 2*time.Second); got != 5*time.Second {
		t.Fatalf("history floor timeout=%v want 5s", got)
	}
	if got := manifestReadTimeout(llhls, true, &hls.MediaPlaylist{TargetDuration: 4}, 15*time.Second); got != 12*time.Second {
		t.Fatalf("blocking llhls timeout=%v want 12s", got)
	}
	if got := manifestReadTimeout(llhls, true, &hls.MediaPlaylist{TargetDuration: 20}, 15*time.Second); got != 30*time.Second {
		t.Fatalf("blocking llhls cap timeout=%v want 30s", got)
	}
}

func TestEngineLookbackSkipsUnvalidatedProbeAndRetriesTransientOldestSegment(t *testing.T) {
	ts := makeDummyTSPacket()
	base := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	var (
		probeHits     atomic.Int32
		oldestSegHits atomic.Int32
		startAvail    atomic.Int64
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:10\n")
			for i := 10; i < 12; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		case "/hist/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < 12; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/hist/1080p60/seg%d.ts\n", srvURL, i)
			}
			_, _ = w.Write([]byte(b.String()))
		case "/probe/1080p60/list.m3u8":
			probeHits.Add(1)
			http.Error(w, "probe forbidden", http.StatusForbidden)
		case "/hist/1080p60/seg0.ts":
			if oldestSegHits.Add(1) == 1 {
				http.Error(w, "transient error", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write(ts)
		default:
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var (
		out   bytes.Buffer
		logMu sync.Mutex
		logs  []string
	)
	eng := NewEngine(Config{
		LiveID:      200,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Lookback:    time.Hour,
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
			{URL: srv.URL + "/hist/1080p60/list.m3u8", History: true, Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
			{URL: srv.URL + "/probe/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNAkamai, Probe: true},
		},
		OnEvent: func(ev report.Event) {
			if ev.Kind == "start" && ev.AvailableSeconds != nil {
				startAvail.Store(int64(*ev.AvailableSeconds))
			}
		},
		OnLog: func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := eng.Run(ctx)

	if startAvail.Load() != 12 {
		logMu.Lock()
		gotLogs := strings.Join(logs, "\n")
		logMu.Unlock()
		t.Fatalf("expected 12s lookback available, got %ds (res=%+v, logs=%s)", startAvail.Load(), res, gotLogs)
	}
	if oldestSegHits.Load() < 2 {
		t.Fatalf("expected transient retry on oldest history segment, got %d hit(s)", oldestSegHits.Load())
	}
	if res.SegmentsWritten != 12 {
		t.Fatalf("expected 12 segments written, got %d", res.SegmentsWritten)
	}
}

func TestEngineLookbackRetriesHistoryAfterAuthRefresh(t *testing.T) {
	ts := makeDummyTSPacket()
	base := time.Date(2026, 12, 25, 13, 0, 0, 0, time.UTC)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:8\n")
			for i := 8; i < 10; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		case "/hist/1080p60/list.m3u8":
			if r.URL.Query().Get("tok") != "fresh" {
				http.Error(w, "expired", http.StatusForbidden)
				return
			}
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < 10; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/hist/1080p60/seg%d.ts\n", srvURL, i)
			}
			_, _ = w.Write([]byte(b.String()))
		default:
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var startAvail atomic.Int64
	var out bytes.Buffer
	eng := NewEngine(Config{
		LiveID:      201,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Lookback:    time.Hour,
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
			{URL: srv.URL + "/hist/1080p60/list.m3u8?tok=stale", History: true, Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
		},
		Provider: func(ctx context.Context) (*Snapshot, error) {
			return &Snapshot{
				LiveID: 201,
				Paths: []SourcePath{
					{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
					{URL: srv.URL + "/hist/1080p60/list.m3u8?tok=fresh", History: true, Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
				},
			}, nil
		},
		OnEvent: func(ev report.Event) {
			if ev.Kind == "start" && ev.AvailableSeconds != nil {
				startAvail.Store(int64(*ev.AvailableSeconds))
			}
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := eng.Run(ctx)

	if startAvail.Load() != 10 {
		t.Fatalf("expected 10s lookback after token refresh, got %ds (res=%+v)", startAvail.Load(), res)
	}
}

func TestEngineLookbackLogsRedactedWarningOnFallback(t *testing.T) {
	ts := makeDummyTSPacket()
	base := time.Date(2026, 12, 25, 14, 0, 0, 0, time.UTC)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := 0; i < 2; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		case "/hist/1080p60/list.m3u8":
			http.Error(w, "denied", http.StatusForbidden)
		default:
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var (
		logMu sync.Mutex
		logs  []string
		out   bytes.Buffer
	)
	eng := NewEngine(Config{
		LiveID:      202,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Lookback:    time.Hour,
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
			{URL: srv.URL + "/hist/1080p60/list.m3u8?secret=tok123", History: true, Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
		},
		OnLog: func(level, msg string) {
			logMu.Lock()
			logs = append(logs, level+": "+msg)
			logMu.Unlock()
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = eng.Run(ctx)

	logMu.Lock()
	joined := strings.Join(logs, "\n")
	logMu.Unlock()
	if !strings.Contains(joined, "lookback history unavailable (configured=1, http 403)") {
		t.Fatalf("expected redacted lookback fallback warning, got:\n%s", joined)
	}
	if strings.Contains(joined, "secret=tok123") || strings.Contains(joined, "http://") {
		t.Fatalf("lookback warning leaked URL or secret:\n%s", joined)
	}
}

func TestEngineFetchConcurrencyCappedByThreads(t *testing.T) {
	ts := makeDummyTSPacket()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const (
		totalSegs  = 8
		maxThreads = 2
	)
	var (
		inFlight    atomic.Int32
		maxInFlight atomic.Int32
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := range totalSegs {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i*2)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:2.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		default:
			cur := inFlight.Add(1)
			for {
				prev := maxInFlight.Load()
				if cur <= prev || maxInFlight.CompareAndSwap(prev, cur) {
					break
				}
			}
			time.Sleep(60 * time.Millisecond)
			inFlight.Add(-1)
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var out bytes.Buffer
	eng := NewEngine(Config{
		LiveID:      300,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Threads:     maxThreads,
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	res := eng.Run(ctx)

	if res.SegmentsWritten != totalSegs {
		t.Fatalf("expected %d segments written, got %d (res=%+v)", totalSegs, res.SegmentsWritten, res)
	}
	if got := maxInFlight.Load(); got > maxThreads {
		t.Fatalf("expected max concurrent segment fetches <= %d, got %d", maxThreads, got)
	}
}

func TestEngineHedgeDelayForLookbackLagging(t *testing.T) {
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	live := &Manifest{Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean, History: false}
	live.setPlaylist(&hls.MediaPlaylist{
		Segments: []hls.Segment{
			{Date: base.Add(120 * time.Second), HasDate: true, Duration: 2},
		},
	}, time.Now())
	hist := &Manifest{Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean, History: true}

	eng := NewEngine(Config{
		LiveID:      301,
		Rendition:   "1080p60",
		InitialURL:  "https://example.invalid/live.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
	}, &bytes.Buffer{})
	eng.source.setPrimary(live)

	tests := []struct {
		name    string
		seg     LocatedSegment
		wantLag bool
		wantDel time.Duration
	}{
		{
			name:    "live segment",
			seg:     LocatedSegment{Manifest: live, Segment: hls.Segment{Date: base, HasDate: true, Duration: 2}},
			wantLag: false,
			wantDel: HedgeDelay,
		},
		{
			name:    "lagging history segment",
			seg:     LocatedSegment{Manifest: hist, Segment: hls.Segment{Date: base, HasDate: true, Duration: 2}},
			wantLag: true,
			wantDel: LookbackHedgeDelay,
		},
		{
			name:    "history segment near live edge",
			seg:     LocatedSegment{Manifest: hist, Segment: hls.Segment{Date: base.Add(100 * time.Second), HasDate: true, Duration: 2}},
			wantLag: false,
			wantDel: HedgeDelay,
		},
		{
			name:    "history segment without primary playlist",
			seg:     LocatedSegment{Manifest: hist, Segment: hls.Segment{HasDate: false, Duration: 2}},
			wantLag: true,
			wantDel: LookbackHedgeDelay,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := eng.isLookbackLagging(tc.seg); got != tc.wantLag {
				t.Fatalf("isLookbackLagging() = %v, want %v", got, tc.wantLag)
			}
			if got := eng.hedgeDelayFor(tc.seg); got != tc.wantDel {
				t.Fatalf("hedgeDelayFor() = %v, want %v", got, tc.wantDel)
			}
		})
	}
}

func TestEngineLookbackSlowSegmentSkipsEarlyRecoveryAndCapture(t *testing.T) {
	ts := makeDummyTSPacket()
	base := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	const totalSegs = 32 // 64s total -> seg1 lags >30s behind live edge

	var (
		inSlowSeg           atomic.Bool
		liveHitsWhileSlow   atomic.Int32
		histSeg1Hits        atomic.Int32
		recoveryStartedSeen atomic.Int32
	)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/live/1080p60/list.m3u8":
			if inSlowSeg.Load() {
				liveHitsWhileSlow.Add(1)
			}
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:30\n")
			for i := totalSegs - 2; i < totalSegs; i++ {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i*2)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:2.000,\n%s/live/1080p60/seg%d.ts\n", srvURL, i)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		case "/hist/1080p60/list.m3u8":
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:3\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
			for i := range totalSegs {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", base.Add(time.Duration(i*2)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:2.000,\n%s/hist/1080p60/seg%d.ts\n", srvURL, i)
			}
			_, _ = w.Write([]byte(b.String()))
		case "/hist/1080p60/seg1.ts":
			histSeg1Hits.Add(1)
			inSlowSeg.Store(true)
			time.Sleep(HedgeDelay + 300*time.Millisecond)
			inSlowSeg.Store(false)
			_, _ = w.Write(ts)
		default:
			_, _ = w.Write(ts)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	var out bytes.Buffer
	eng := NewEngine(Config{
		LiveID:      302,
		Rendition:   "1080p60",
		InitialURL:  srv.URL + "/live/1080p60/list.m3u8",
		InitialMode: chzzk.ModeHLS,
		InitialCDN:  chzzk.CDNKorean,
		Lookback:    time.Hour,
		Threads:     2,
		BufferDir:   t.TempDir(),
		Paths: []SourcePath{
			{URL: srv.URL + "/live/1080p60/list.m3u8", Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
			{URL: srv.URL + "/hist/1080p60/list.m3u8", History: true, Mode: chzzk.ModeHLS, CDN: chzzk.CDNKorean},
		},
		OnEvent: func(ev report.Event) {
			if ev.Kind == "recovery_started" {
				recoveryStartedSeen.Add(1)
			}
		},
	}, &out)

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	res := eng.Run(ctx)

	if res.SegmentsWritten != totalSegs {
		t.Fatalf("expected %d segments written, got %d (res=%+v)", totalSegs, res.SegmentsWritten, res)
	}
	if got := recoveryStartedSeen.Load(); got != 0 {
		t.Fatalf("expected no recovery_started during 2.3s lookback segment, got %d", got)
	}
	if got := histSeg1Hits.Load(); got != 1 {
		t.Fatalf("expected no duplicate hedge fetch for seg1, got %d hits", got)
	}
	if got := liveHitsWhileSlow.Load(); got != 0 {
		t.Fatalf("expected no live playlist capture polls during lagging lookback, got %d", got)
	}
}
