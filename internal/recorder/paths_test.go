package recorder

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestSanitizeAndShortenFilename(t *testing.T) {
	if got := SanitizeFilenameComponent(`A/B:C*D?"E<F>G|H`, "x"); got != "ABCDEFGH" {
		t.Fatalf("got %q", got)
	}
	if got := SanitizeFilenameComponent("CON", "x"); got != "_CON" {
		t.Fatalf("expected reserved prefix, got %q", got)
	}
	longTitle := strings.Repeat("가나다라마바사아자차", 20)
	name := "[2026-12-25 17_00_00] 채널 " + longTitle + ".ts.part"
	short, shortened := ShortenFilename(name)
	if !shortened {
		t.Fatalf("expected shortening")
	}
	if len(short) > 255 || !utf8.ValidString(short) || !strings.HasSuffix(short, ".ts.part") {
		t.Fatalf("invalid shortened filename: len=%d valid=%v name=%s", len(short), utf8.ValidString(short), short)
	}
}

func TestEscapeFFmpegSegmentPath(t *testing.T) {
	in := `V:\rec\100% live\title 50%_%03d.ts`
	got := EscapeFFmpegSegmentPath(in)
	want := `V:\rec\100%% live\title 50%%_%03d.ts`
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}
}

func TestSaveOriginalTitle(t *testing.T) {
	dir := t.TempDir()
	media := filepath.Join(dir, "video.ts")
	_ = os.WriteFile(media, []byte("ok"), 0o644)
	if err := SaveOriginalTitle(media, "원본 제목"); err != nil {
		t.Fatalf("SaveOriginalTitle failed: %v", err)
	}
	data, err := os.ReadFile(filepath.Join(dir, "video.txt"))
	if err != nil || string(data) != "원본 제목" {
		t.Fatalf("unexpected sidecar: err=%v data=%q", err, data)
	}
	p, err := SaveOriginalTitlePath(media, "원본 제목")
	if err != nil || p != filepath.Join(dir, "video.txt") {
		t.Fatalf("expected reused sidecar path, got p=%q err=%v", p, err)
	}
}

func TestFormatRemoteFolder(t *testing.T) {
	ts := time.Date(2026, 12, 25, 18, 5, 6, 0, time.FixedZone("KST", 9*3600))
	got := FormatRemoteFolder(ts, 9911, "채널/명", "fallback", "제목: 테스트*")
	want := "[2026-12-25 18_05_06] 채널명 제목 테스트 (9911)"
	if got != want {
		t.Fatalf("got %q want %q", got, want)
	}

	longTitle := strings.Repeat("가나다라마바사아자차", 20)
	longA := FormatRemoteFolder(ts, 9911, "채널", "fallback", longTitle+"A")
	longB := FormatRemoteFolder(ts, 9911, "채널", "fallback", longTitle+"B")
	if len(longA) > 255 || !utf8.ValidString(longA) || !strings.HasSuffix(longA, " (9911)") {
		t.Fatalf("invalid truncated folder: len=%d valid=%v name=%s", len(longA), utf8.ValidString(longA), longA)
	}
	if longA == longB {
		t.Fatalf("expected distinct hash suffixes for distinct long titles: %s", longA)
	}
}
