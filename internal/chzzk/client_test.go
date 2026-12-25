package chzzk

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestParseChannelID(t *testing.T) {
	tests := []struct {
		in      string
		want    string
		wantErr bool
	}{
		{"https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad", "6ccaebc2569f62344c6fc257f8f2b9ad", false},
		{"https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad?from=home", "6ccaebc2569f62344c6fc257f8f2b9ad", false},
		{"http://chzzk.naver.com/live/abc_123-XYZ#top", "abc_123-XYZ", false},
		{"6ccaebc2569f62344c6fc257f8f2b9ad", "6ccaebc2569f62344c6fc257f8f2b9ad", false},
		{"https://example.com/live/abc", "", true},
		{"https://chzzk.naver.com/video/12345", "", true},
		{"", "", true},
	}
	for _, tc := range tests {
		got, err := ParseChannelID(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseChannelID(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
		}
		if got != tc.want {
			t.Errorf("ParseChannelID(%q)=%q want=%q", tc.in, got, tc.want)
		}
	}
}

func TestBuildSourcePathsAndPriority(t *testing.T) {
	histURL := "https://livecloud.pstatic.net/chzzk/hist/playlist.m3u8?hdnts=a+b==c"
	enc := base64.StdEncoding.EncodeToString([]byte(histURL))
	// Simulate CHZZK leaving '+' unescaped in query string (decoded as space).
	rawQuery := strings.ReplaceAll(enc, "+", " ")

	media := []PlaybackMedia{
		{
			MediaID:  "HLS",
			Protocol: "HLS",
			Path:     "https://nvelop-livecloud.pstatic.net/chzzk/live/hls_playlist.m3u8?hdnts=sig1",
			EncodingTrack: []EncodingTrack{
				{EncodingTrackID: "1080p", P2PPath: "https://p2p.example/x?cdn_url=" + rawQuery},
			},
		},
		{
			MediaID:  "LLHLS",
			Protocol: "HLS",
			Path:     "https://nvelop-livecloud.pstatic.net/chzzk/live/llhls_playlist.m3u8?hdnts=sig2",
		},
		{
			MediaID:  "DASH",
			Protocol: "DASH",
			Path:     "https://nvelop-livecloud.pstatic.net/chzzk/live/manifest.mpd",
		},
	}

	paths := BuildSourcePaths(media)
	if len(paths) != 5 {
		t.Fatalf("got %d paths, want 5: %+v", len(paths), paths)
	}
	// Expected priority order:
	// 0: korean live llhls
	// 1: korean live hls
	// 2: korean history hls
	// 3: akamai probe live llhls
	// 4: akamai probe live hls
	if paths[0].CDN != CDNKorean || paths[0].History || paths[0].Mode != ModeLLHLS {
		t.Errorf("paths[0] unexpected: %+v", paths[0])
	}
	if paths[1].CDN != CDNKorean || paths[1].History || paths[1].Mode != ModeHLS {
		t.Errorf("paths[1] unexpected: %+v", paths[1])
	}
	if paths[2].CDN != CDNKorean || !paths[2].History || !strings.Contains(paths[2].URL, "hist/playlist.m3u8") {
		t.Errorf("paths[2] unexpected: %+v", paths[2])
	}
	if paths[3].CDN != CDNAkamai || !paths[3].Probe || paths[3].Mode != ModeLLHLS || !strings.Contains(paths[3].URL, "livecloud.akamaized.net") || !strings.Contains(paths[3].URL, "hdnts=sig2") {
		t.Errorf("paths[3] unexpected: %+v", paths[3])
	}
	if paths[4].CDN != CDNAkamai || !paths[4].Probe || paths[4].Mode != ModeHLS || !strings.Contains(paths[4].URL, "hdnts=sig1") {
		t.Errorf("paths[4] unexpected: %+v", paths[4])
	}
}

func TestGetLiveDetailAndRedirectBlocked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "redirect"):
			http.Redirect(w, r, "https://other.example/steal", http.StatusFound)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"code":200,"content":{"status":"OPEN","liveId":42,"openDate":"2026-12-25 18:05:06","liveTitle":"테스트 방송","adult":false,"timeMachineActive":true,"channel":{"channelName":"테스터"},"livePlaybackJson":"{\"media\":[{\"mediaId\":\"LLHLS\",\"protocol\":\"HLS\",\"path\":\"https://nvelop-livecloud.pstatic.net/a/b.m3u8\"}]}"}}`))
		}
	}))
	defer srv.Close()

	client := NewClient(AuthCookies{NIDAut: "secret1", NIDSes: "secret2"})
	client.SetBaseURL(srv.URL + "/service/v3/channels/%s/live-detail")

	detail, err := client.GetLiveDetail(context.Background(), "chan1")
	if err != nil {
		t.Fatalf("GetLiveDetail failed: %v", err)
	}
	if detail.Status != StatusOpen || detail.LiveID != 42 || detail.ChannelName != "테스터" {
		t.Fatalf("unexpected detail: %+v", detail)
	}
	if detail.OpenDate != "2026-12-25 18:05:06" || detail.OpenTime.IsZero() {
		t.Fatalf("expected parsed openDate, got raw=%q time=%v", detail.OpenDate, detail.OpenTime)
	}
	if got := detail.OpenTime.Format("2006-01-02 15_04_05"); got != "2026-12-25 18_05_06" {
		t.Fatalf("unexpected formatted OpenTime: %s", got)
	}
	if len(detail.SourcePaths) != 2 { // korean llhls + akamai probe
		t.Fatalf("expected 2 source paths, got %d", len(detail.SourcePaths))
	}

	_, err = client.GetLiveDetail(context.Background(), "redirect")
	if err == nil || !strings.Contains(err.Error(), "redirect") {
		t.Fatalf("expected redirect rejection, got %v", err)
	}
}

func TestRedactAndSanitizeCookie(t *testing.T) {
	if SanitizeCookie("abc;def") != "" || SanitizeCookie("abc\ndef") != "" || SanitizeCookie(" valid ") != "valid" {
		t.Fatalf("unexpected SanitizeCookie behavior")
	}
	got := Redact("GET https://livecloud.pstatic.net/path?hdnts=secret NID_AUT=abc123; NID_SES=xyz789")
	if strings.Contains(got, "hdnts=secret") || strings.Contains(got, "abc123") || strings.Contains(got, "xyz789") {
		t.Fatalf("Redact leaked sensitive values: %s", got)
	}
	if !strings.Contains(got, "[URL livecloud.pstatic.net]") {
		t.Fatalf("Redact lost host info: %s", got)
	}
}

func TestParseOpenDate(t *testing.T) {
	t1 := ParseOpenDate("2026-12-25 18:00:00")
	if t1.IsZero() {
		t.Fatalf("expected valid time for CHZZK openDate")
	}
	if _, off := t1.Zone(); off != 9*3600 {
		t.Fatalf("expected KST offset +09:00, got %d", off)
	}
	t2 := ParseOpenDate("2026-12-25T09:00:00Z")
	if t2.IsZero() || !t2.Equal(t1) {
		t.Fatalf("expected RFC3339 time equal to KST: %v vs %v", t2, t1)
	}
	if !ParseOpenDate("").IsZero() || !ParseOpenDate("not-a-date").IsZero() {
		t.Fatalf("expected zero time for invalid openDate")
	}
}
