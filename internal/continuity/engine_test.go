package continuity

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"chzzk-recorder/internal/chzzk"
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
