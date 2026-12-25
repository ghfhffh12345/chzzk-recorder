package hls

import (
	"math"
	"testing"
)

func TestParseMasterAndSelectBest(t *testing.T) {
	master := `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-STREAM-INF:BANDWIDTH=600000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS="avc1.4d401e,mp4a.40.2"
360p/chunklist.m3u8?token=a
#EXT-X-STREAM-INF:BANDWIDTH=8192000,RESOLUTION=1920x1080,FRAME-RATE=60.000,CODECS="avc1.64002a,mp4a.40.2"
1080p60/chunklist.m3u8?token=b
#EXT-X-STREAM-INF:BANDWIDTH=3000000,RESOLUTION=1280x720,FRAME-RATE=60.000,CODECS="avc1.4d4020,mp4a.40.2"
720p60/chunklist.m3u8?token=c
#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS="mp4a.40.2"
audioOnly/chunklist.m3u8?token=d
#EXT-X-I-FRAME-STREAM-INF:BANDWIDTH=100000,URI="iframe.m3u8"
`
	pl, err := Parse(master, "https://cdn.example/live/master.m3u8")
	if err != nil {
		t.Fatalf("Parse master failed: %v", err)
	}
	if !pl.IsMaster || len(pl.Master.Variants) != 4 {
		t.Fatalf("unexpected master result: %+v", pl.Master)
	}

	best, ok := SelectVariant(pl.Master.Variants, "best")
	if !ok || best.Rendition != "1080p60" || best.Height != 1080 || best.FrameRate != 60 {
		t.Fatalf("SelectVariant(best) got %+v ok=%v", best, ok)
	}
	v720, ok := SelectVariant(pl.Master.Variants, "720p60")
	if !ok || v720.Rendition != "720p60" {
		t.Fatalf("SelectVariant(720p60) got %+v ok=%v", v720, ok)
	}
	if !MatchesVariant(best, "1080p60") {
		t.Fatalf("expected AVC 1080p60 to match")
	}
	if MatchesVariant(best, "1080p60-hevc") {
		t.Fatalf("AVC variant must not match HEVC rendition")
	}
}

func TestParseLLHLSMediaPlaylist(t *testing.T) {
	media := `#EXTM3U
#EXT-X-VERSION:9
#EXT-X-TARGETDURATION:2
#EXT-X-MEDIA-SEQUENCE:100
#EXT-X-DISCONTINUITY-SEQUENCE:3
#EXT-X-PART-INF:PART-TARGET=0.500
#EXT-X-SERVER-CONTROL:CAN-BLOCK-RELOAD=YES
#EXT-X-MAP:URI="init.mp4"
#EXT-X-PROGRAM-DATE-TIME:2026-12-25T08:00:00.000Z
#EXT-X-PART:DURATION=1.000,URI="seg100.0.m4s"
#EXT-X-PART:DURATION=1.000,URI="seg100.1.m4s"
#EXTINF:2.000,
seg100.m4s
#EXT-X-PART:DURATION=1.000,URI="seg101.0.m4s"
#EXT-X-PART:DURATION=1.000,URI="seg101.1.m4s"
#EXTINF:2.000,
seg101.m4s
#EXT-X-PART:DURATION=1.000,URI="seg102.0.m4s"
`
	pl, err := Parse(media, "https://cdn.example/live/1080p60/chunklist.m3u8")
	if err != nil {
		t.Fatalf("Parse media failed: %v", err)
	}
	if pl.IsMaster {
		t.Fatalf("expected media playlist")
	}
	mp := pl.Media
	if !mp.CanBlockReload || mp.PartTarget != 0.5 || mp.MediaSequence != 100 || mp.DiscontinuitySequence != 3 {
		t.Fatalf("unexpected media metadata: %+v", mp)
	}
	if len(mp.Segments) != 2 {
		t.Fatalf("got %d segments, want 2", len(mp.Segments))
	}
	if len(mp.Segments[0].Parts) != 2 || len(mp.TrailingParts) != 1 {
		t.Fatalf("unexpected parts: seg0=%d trailing=%d", len(mp.Segments[0].Parts), len(mp.TrailingParts))
	}
	if !mp.Segments[1].HasDate {
		t.Fatalf("expected propagated PDT on seg101")
	}
	diff := mp.Segments[1].Date.Sub(mp.Segments[0].Date).Seconds()
	if math.Abs(diff-2.0) > 0.001 {
		t.Fatalf("expected 2.0s PDT delta, got %f", diff)
	}
	if mp.Segments[0].Map == nil || mp.Segments[0].Map.URI != "https://cdn.example/live/1080p60/init.mp4" {
		t.Fatalf("unexpected init map: %+v", mp.Segments[0].Map)
	}
}
