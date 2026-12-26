package recorder

import (
	"bytes"
	"strings"
	"testing"
)

func TestLogfBreaksActiveProgressLine(t *testing.T) {
	var buf bytes.Buffer
	r := &Recorder{
		opts: Options{Quiet: false},
		out:  &buf,
	}

	progress := "total_size=1024\nout_time=00:00:02.000000\nprogress=continue\n"
	r.readFFmpegProgress(strings.NewReader(progress), "", "", "", nil, nil)
	r.logf("warn", "stream stall detected")

	got := buf.String()
	lines := strings.Split(got, "\n")
	if len(lines) < 2 {
		t.Fatalf("expected progress and warning on separate lines, got %q", got)
	}
	if !strings.HasPrefix(lines[0], "\r[REC] ") {
		t.Fatalf("expected first line to start with progress prefix, got %q", lines[0])
	}
	if !strings.Contains(lines[1], "[WARN] stream stall detected") {
		t.Fatalf("expected warning on second line, got %q", lines[1])
	}
}
