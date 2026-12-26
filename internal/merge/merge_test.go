package merge

import (
	"context"
	"encoding/json"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"chzzk-recorder/internal/report"
)

func requireMediaTools(t *testing.T) (ffmpeg, ffprobe string) {
	t.Helper()
	var err error
	ffmpeg, err = exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	ffprobe, err = exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("ffprobe not available")
	}
	return ffmpeg, ffprobe
}

func genSyntheticTS(t *testing.T, ffmpeg, outPath string, size string, durSec string, tsOffset string) {
	t.Helper()
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=30:duration=" + durSec,
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + durSec,
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "64k",
		"-f", "mpegts",
	}
	if tsOffset != "" {
		args = append(args, "-output_ts_offset", tsOffset)
	}
	args = append(args, outPath)
	cmd := exec.Command(ffmpeg, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s failed: %v\n%s", outPath, err, string(out))
	}
}

func genSyntheticMKV(t *testing.T, ffmpeg, outPath, size, durSec, tsOffset string) {
	t.Helper()
	args := []string{
		"-hide_banner", "-loglevel", "error", "-y",
		"-f", "lavfi", "-i", "testsrc2=size=" + size + ":rate=30:duration=" + durSec,
		"-f", "lavfi", "-i", "sine=frequency=440:duration=" + durSec,
		"-c:v", "libx264", "-preset", "ultrafast", "-pix_fmt", "yuv420p", "-g", "30", "-bf", "2",
		"-c:a", "aac", "-ar", "48000", "-ac", "2", "-b:a", "64k",
	}
	if tsOffset != "" {
		args = append(args, "-output_ts_offset", tsOffset)
	}
	args = append(args, outPath)
	cmd := exec.Command(ffmpeg, args...)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate %s failed: %v\n%s", outPath, err, string(out))
	}
}

func TestNaturalLess(t *testing.T) {
	if !naturalLess("part_2.ts", "part_10.ts") {
		t.Fatal("expected part_2.ts < part_10.ts")
	}
	if !naturalLess("seg_001.ts", "seg_002.ts") {
		t.Fatal("expected seg_001.ts < seg_002.ts")
	}
	if naturalLess("part_10.ts", "part_2.ts") {
		t.Fatal("expected part_10.ts > part_2.ts")
	}
}

func TestDiscoverGroupsDirectoryAndExplicit(t *testing.T) {
	dir := t.TempDir()
	mustWrite := func(name, content string) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	mustWrite("[2026-12-25 20_00_00] 채널 테스트_010.ts", "x")
	mustWrite("[2026-12-25 20_00_00] 채널 테스트_002.ts", "x")
	mustWrite("[2026-12-25 20_00_00] 채널 테스트_001.ts", "x")
	mustWrite("[2026-12-25 21_00_00] 채널 테스트.ts", "x")
	mustWrite("[2026-12-25 22_00_00] 채널 테스트.ts.part", "x")
	mustWrite("empty.ts", "")
	mustWrite("notes.txt", "hello")

	groups, err := DiscoverGroups([]string{dir}, DiscoverOptions{IncludePart: false}, nil)
	if err != nil {
		t.Fatalf("DiscoverGroups dir failed: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("expected 2 groups (part excluded), got %d: %+v", len(groups), groups)
	}
	if groups[0].BaseName != "[2026-12-25 20_00_00] 채널 테스트" || len(groups[0].Files) != 3 {
		t.Fatalf("unexpected group 0: %+v", groups[0])
	}
	if !strings.HasSuffix(groups[0].Files[0], "_001.ts") || !strings.HasSuffix(groups[0].Files[1], "_002.ts") || !strings.HasSuffix(groups[0].Files[2], "_010.ts") {
		t.Fatalf("unexpected natural segment order: %v", groups[0].Files)
	}
	if len(groups[1].Files) != 1 || !strings.HasSuffix(groups[1].Files[0], "21_00_00] 채널 테스트.ts") {
		t.Fatalf("unexpected group 1: %+v", groups[1])
	}

	// Include .part files.
	groups, err = DiscoverGroups([]string{dir}, DiscoverOptions{IncludePart: true}, nil)
	if err != nil {
		t.Fatalf("DiscoverGroups with IncludePart failed: %v", err)
	}
	if len(groups) != 3 {
		t.Fatalf("expected 3 groups (part included), got %d", len(groups))
	}

	// Explicit files preserve input order by default and reject .part without IncludePart.
	f10 := filepath.Join(dir, "[2026-12-25 20_00_00] 채널 테스트_010.ts")
	f2 := filepath.Join(dir, "[2026-12-25 20_00_00] 채널 테스트_002.ts")
	fPart := filepath.Join(dir, "[2026-12-25 22_00_00] 채널 테스트.ts.part")
	if _, err := DiscoverGroups([]string{fPart}, DiscoverOptions{}, nil); err == nil {
		t.Fatal("expected error for .part without IncludePart")
	}
	exp, err := DiscoverGroups([]string{f10, f2}, DiscoverOptions{Sort: "input"}, nil)
	if err != nil || len(exp) != 1 || exp[0].Files[0] != f10 || exp[0].Files[1] != f2 {
		t.Fatalf("expected input order preserved, got %+v err=%v", exp, err)
	}
	nat, err := DiscoverGroups([]string{f10, f2}, DiscoverOptions{Sort: "natural"}, nil)
	if err != nil || len(nat) != 1 || nat[0].Files[0] != f2 || nat[0].Files[1] != f10 {
		t.Fatalf("expected natural order, got %+v err=%v", nat, err)
	}
	// Mixing directory and file is rejected.
	if _, err := DiscoverGroups([]string{dir, f2}, DiscoverOptions{}, nil); err == nil {
		t.Fatal("expected error when mixing directory and files")
	}
}

func TestNormalizeSingleFileShiftedPTSAndReplace(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)
	dir := t.TempDir()
	inPath := filepath.Join(dir, "[2026-12-25 20_00_00] ch title.ts")
	genSyntheticTS(t, ffmpeg, inPath, "320x180", "2", "30")

	// Default keep source -> creates _normalized.ts with start_time near 0.
	outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch title",
		Files:    []string{inPath},
	}, Options{
		FFmpegPath:  ffmpeg,
		FFprobePath: ffprobe,
	})
	if err != nil {
		t.Fatalf("Run single normalize failed: %v", err)
	}
	if len(outs) != 1 || !strings.HasSuffix(outs[0].Path, "_normalized.ts") {
		t.Fatalf("unexpected outputs: %+v", outs)
	}
	if _, err := os.Stat(inPath); err != nil {
		t.Fatalf("expected original kept, stat err: %v", err)
	}
	// Verify normalized output start_time is reset near 0 (not ~30s).
	startRaw, err := exec.Command(ffprobe, "-v", "error", "-show_entries", "format=start_time", "-of", "csv=p=0", outs[0].Path).Output()
	if err != nil {
		t.Fatalf("ffprobe start_time failed: %v", err)
	}
	startSec := parseDurationSec(strings.TrimSpace(string(startRaw)))
	if startSec > 2.0 {
		t.Fatalf("expected start_time near 0 after normalization, got %.3fs (raw=%q)", startSec, string(startRaw))
	}

	// DeleteSource: true replaces the original atomically.
	outs, err = Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch title",
		Files:    []string{inPath},
	}, Options{
		FFmpegPath:   ffmpeg,
		FFprobePath:  ffprobe,
		DeleteSource: true,
	})
	if err != nil {
		t.Fatalf("Run single replace failed: %v", err)
	}
	if len(outs) != 1 || !samePath(outs[0].Path, inPath) || outs[0].DeletedSrc != 1 {
		t.Fatalf("expected atomic replace of %s, got %+v", inPath, outs)
	}
}

func TestMergeSplitSpecialCharsSidecarAndReport(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)
	dir := t.TempDir()
	// Exercise spaces, brackets, Korean, literal %, and single quote in concat list escaping.
	base := "[2026-12-25 20_00_00] 테스터 100% live's test"
	seg1 := filepath.Join(dir, base+"_001.ts")
	seg2 := filepath.Join(dir, base+"_002.ts")
	genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
	genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")
	sc1 := filepath.Join(dir, base+"_001.txt")
	sc2 := filepath.Join(dir, base+"_002.txt")
	_ = os.WriteFile(sc1, []byte("원본 긴 제목"), 0o644)
	_ = os.WriteFile(sc2, []byte("원본 긴 제목"), 0o644)

	var events []report.Event
	outs, err := Run(context.Background(), Group{
		BaseName: base,
		Files:    []string{seg1, seg2},
		LiveID:   42,
	}, Options{
		FFmpegPath:   ffmpeg,
		FFprobePath:  ffprobe,
		DeleteSource: true,
		OnEvent: func(ev report.Event) {
			events = append(events, ev)
		},
	})
	if err != nil {
		t.Fatalf("Run merge failed: %v", err)
	}
	if len(outs) != 1 {
		t.Fatalf("expected 1 merged output, got %d", len(outs))
	}
	wantOut := filepath.Join(dir, base+".ts")
	if !samePath(outs[0].Path, wantOut) {
		t.Fatalf("output=%q want %q", outs[0].Path, wantOut)
	}
	if math.Abs(outs[0].Duration-4.0) > 1.5 {
		t.Fatalf("expected merged duration ~4s, got %.2fs", outs[0].Duration)
	}
	// Source chunks and old sidecars deleted; merged sidecar preserved.
	for _, gone := range []string{seg1, seg2, sc1, sc2} {
		if _, serr := os.Stat(gone); !os.IsNotExist(serr) {
			t.Fatalf("expected %s deleted, stat err=%v", gone, serr)
		}
	}
	mergedSC := filepath.Join(dir, base+".txt")
	data, err := os.ReadFile(mergedSC)
	if err != nil || string(data) != "원본 긴 제목" {
		t.Fatalf("expected merged sidecar %s, err=%v data=%q", mergedSC, err, string(data))
	}

	rawEv, _ := json.Marshal(events)
	evStr := string(rawEv)
	if !strings.Contains(evStr, `"kind":"merge"`) || !strings.Contains(evStr, `"state":"succeeded"`) {
		t.Fatalf("expected merge succeeded event: %s", evStr)
	}
	if strings.Contains(evStr, dir) {
		t.Fatalf("event leaked local directory path: %s", evStr)
	}
}

func TestMergeIncompatibleStreamsSplitsLosslessly(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)
	dir := t.TempDir()
	seg1 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mix_001.ts")
	seg2 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mix_002.ts")
	genSyntheticTS(t, ffmpeg, seg1, "640x360", "2", "")
	genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")

	var sawSplit bool
	outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch mix",
		Files:    []string{seg1, seg2},
	}, Options{
		FFmpegPath:  ffmpeg,
		FFprobePath: ffprobe,
		OnEvent: func(ev report.Event) {
			if ev.Kind == "merge" && ev.State == "split" && ev.Category == "incompatible_streams" {
				sawSplit = true
			}
		},
	})
	if err != nil {
		t.Fatalf("Run split merge failed: %v", err)
	}
	if !sawSplit {
		t.Fatal("expected split event for incompatible streams")
	}
	if len(outs) != 2 {
		t.Fatalf("expected 2 outputs (_part1/_part2), got %d", len(outs))
	}
	if !strings.HasSuffix(outs[0].Path, "_part1.ts") || !strings.HasSuffix(outs[1].Path, "_part2.ts") {
		t.Fatalf("unexpected output names: %s, %s", outs[0].Path, outs[1].Path)
	}
}

func TestMergeRemuxTSConcatToMP4(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)
	dir := t.TempDir()
	seg1 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mp4_001.ts")
	seg2 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mp4_002.ts")
	genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
	genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")

	outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch mp4",
		Files:    []string{seg1, seg2},
	}, Options{
		FFmpegPath:  ffmpeg,
		FFprobePath: ffprobe,
		Format:      "mp4",
	})
	if err != nil {
		t.Fatalf("Run MP4 merge failed: %v", err)
	}
	if len(outs) != 1 || !strings.HasSuffix(outs[0].Path, ".mp4") {
		t.Fatalf("unexpected MP4 output: %+v", outs)
	}
	info, err := Probe(context.Background(), ffprobe, outs[0].Path)
	if err != nil {
		t.Fatalf("probe MP4 failed: %v", err)
	}
	if len(info.Video) != 1 || len(info.Audio) != 1 || math.Abs(info.Duration-4.0) > 1.5 {
		t.Fatalf("unexpected MP4 media info: %+v", info)
	}
}

func TestMergeMissingFFprobeBlocksDeleteSource(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	dir := t.TempDir()
	seg1 := filepath.Join(dir, "[2026-12-25 20_00_00] ch noprobe_001.ts")
	seg2 := filepath.Join(dir, "[2026-12-25 20_00_00] ch noprobe_002.ts")
	genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
	genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")

	// Empty PATH hides ffprobe while explicit FFmpegPath still runs ffmpeg.
	t.Setenv("PATH", t.TempDir())
	var sawBlocked bool
	outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch noprobe",
		Files:    []string{seg1, seg2},
	}, Options{
		FFmpegPath:   ffmpeg,
		DeleteSource: true,
		OnEvent: func(ev report.Event) {
			if ev.Kind == "merge" && ev.Category == "delete_blocked" && ev.Reason == "ffprobe_not_found" {
				sawBlocked = true
			}
		},
	})
	if err != nil {
		t.Fatalf("expected merge to proceed without ffprobe, got err=%v", err)
	}
	if !sawBlocked {
		t.Fatal("expected delete_blocked report event when ffprobe is missing")
	}
	if len(outs) != 1 || outs[0].DeletedSrc != 0 {
		t.Fatalf("expected 1 output with 0 deleted sources, got %+v", outs)
	}
	for _, kept := range []string{seg1, seg2} {
		if _, serr := os.Stat(kept); serr != nil {
			t.Fatalf("expected source kept when ffprobe missing: %s err=%v", kept, serr)
		}
	}
}

func TestMergeShiftedMKVConcatHasNoGap(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)
	dir := t.TempDir()

	// Verify Probe leaves non-Matroska duration untouched when start_time > 0.
	tsOff := filepath.Join(dir, "offset.ts")
	genSyntheticTS(t, ffmpeg, tsOff, "320x180", "2", "30")
	tsInfo, err := Probe(context.Background(), ffprobe, tsOff)
	if err != nil {
		t.Fatalf("probe offset ts failed: %v", err)
	}
	if tsInfo.Duration < 1.5 || tsInfo.Duration > 3.0 {
		t.Fatalf("expected TS duration ~2s untouched, got start=%.3f dur=%.3f", tsInfo.StartTime, tsInfo.Duration)
	}

	seg1 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mkv_001.mkv")
	seg2 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mkv_002.mkv")
	seg3 := filepath.Join(dir, "[2026-12-25 20_00_00] ch mkv_003.mkv")
	genSyntheticMKV(t, ffmpeg, seg1, "320x180", "2", "30")
	genSyntheticMKV(t, ffmpeg, seg2, "320x180", "2", "")
	genSyntheticMKV(t, ffmpeg, seg3, "320x180", "2", "35")

	info1, err := Probe(context.Background(), ffprobe, seg1)
	if err != nil {
		t.Fatalf("probe seg1 failed: %v", err)
	}
	if info1.StartTime < 29.0 || info1.Duration < 1.5 || info1.Duration > 3.0 {
		t.Fatalf("expected adjusted Matroska duration ~2s for start_time ~30s, got start=%.3f dur=%.3f", info1.StartTime, info1.Duration)
	}

	// Single shifted MKV normalization passes verification against true duration.
	singleOut, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch mkv_single",
		Files:    []string{seg1},
	}, Options{
		FFmpegPath:  ffmpeg,
		FFprobePath: ffprobe,
	})
	if err != nil {
		t.Fatalf("Run single shifted MKV failed: %v", err)
	}
	if len(singleOut) != 1 || math.Abs(singleOut[0].Duration-2.0) > 1.0 {
		t.Fatalf("unexpected single shifted MKV output: %+v", singleOut)
	}

	// Multi-file MKV concat with shifted start times must not insert 30s/35s gaps or drop packets.
	countPackets := func(p string) (int, int) {
		out, cerr := exec.Command(ffprobe, "-v", "error", "-count_packets", "-show_entries", "stream=codec_type,nb_read_packets", "-of", "csv=p=0", p).Output()
		if cerr != nil {
			t.Fatalf("count_packets failed for %s: %v", p, cerr)
		}
		var v, a int
		for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
			parts := strings.Split(strings.TrimSpace(line), ",")
			if len(parts) != 2 {
				continue
			}
			var n int
			for _, ch := range parts[1] {
				n = n*10 + int(ch-'0')
			}
			if parts[0] == "video" {
				v = n
			} else if parts[0] == "audio" {
				a = n
			}
		}
		return v, a
	}
	v1, a1 := countPackets(seg1)
	v2, a2 := countPackets(seg2)
	v3, a3 := countPackets(seg3)

	outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch mkv",
		Files:    []string{seg1, seg2, seg3},
	}, Options{
		FFmpegPath:   ffmpeg,
		FFprobePath:  ffprobe,
		DeleteSource: true,
	})
	if err != nil {
		t.Fatalf("Run shifted MKV merge failed: %v", err)
	}
	if len(outs) != 1 || outs[0].DeletedSrc != 3 {
		t.Fatalf("expected 1 merged MKV with 3 deleted sources, got %+v", outs)
	}
	if math.Abs(outs[0].Duration-6.0) > 1.0 {
		t.Fatalf("expected merged MKV duration ~6s without gaps, got %.3fs", outs[0].Duration)
	}
	vo, ao := countPackets(outs[0].Path)
	if vo != v1+v2+v3 || ao != a1+a2+a3 {
		t.Fatalf("packet count mismatch: got v=%d a=%d, want v=%d a=%d", vo, ao, v1+v2+v3, a1+a2+a3)
	}

	// Verify there is no large video PTS jump across concat boundaries.
	ptsOut, err := exec.Command(ffprobe, "-v", "error", "-select_streams", "v:0", "-show_entries", "packet=pts_time", "-of", "csv=p=0", outs[0].Path).Output()
	if err != nil {
		t.Fatalf("ffprobe pts_time failed: %v", err)
	}
	var prevPTS float64
	hasPrev := false
	for _, line := range strings.Split(strings.TrimSpace(string(ptsOut)), "\n") {
		pts, ok := parseTimestampSec(line)
		if !ok {
			continue
		}
		if hasPrev && math.Abs(pts-prevPTS) > 0.5 {
			t.Fatalf("unexpected video PTS jump in merged MKV: %.3fs -> %.3fs", prevPTS, pts)
		}
		prevPTS = pts
		hasPrev = true
	}

	// Also ensure shifted MKV -> MP4 concat has no gap.
	mp4Seg1 := filepath.Join(dir, "mp4_001.mkv")
	mp4Seg2 := filepath.Join(dir, "mp4_002.mkv")
	genSyntheticMKV(t, ffmpeg, mp4Seg1, "320x180", "2", "30")
	genSyntheticMKV(t, ffmpeg, mp4Seg2, "320x180", "2", "35")
	mp4Outs, err := Run(context.Background(), Group{
		BaseName: "[2026-12-25 20_00_00] ch mkv2mp4",
		Files:    []string{mp4Seg1, mp4Seg2},
	}, Options{
		FFmpegPath:  ffmpeg,
		FFprobePath: ffprobe,
		Format:      "mp4",
	})
	if err != nil {
		t.Fatalf("Run shifted MKV->MP4 merge failed: %v", err)
	}
	if len(mp4Outs) != 1 || math.Abs(mp4Outs[0].Duration-4.0) > 1.0 {
		t.Fatalf("expected shifted MKV->MP4 duration ~4s without gap, got %+v", mp4Outs)
	}
}

func TestDiscoverGroupsBroadcastSubdirs(t *testing.T) {
	parent := t.TempDir()
	mustWrite := func(rel, content string) string {
		p := filepath.Join(parent, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
		return p
	}

	b1 := "[2026-12-26 14_30_00] 채널 테스트 (123)"
	mustWrite(filepath.Join(b1, "[2026-12-26 14_30_00] 채널 테스트_002.ts"), "x")
	mustWrite(filepath.Join(b1, "[2026-12-26 15_00_00] 채널 테스트_001.ts"), "x")
	mustWrite(filepath.Join(b1, "[2026-12-26 14_30_00] 채널 테스트_001.ts"), "x")
	mustWrite(filepath.Join(b1, "[2026-12-26 15_00_00] 채널 테스트_002.ts"), "x")
	// Nested grandchild broadcast folder must be ignored (1-level only).
	mustWrite(filepath.Join(b1, "[2026-12-26 16_00_00] 중첩 (999)", "[2026-12-26 16_00_00] 중첩_001.ts"), "x")

	// Mixed extensions inside one broadcast folder stay separate per extension.
	b2 := "[2026-12-26 18_00_00] 혼합 (456)"
	mustWrite(filepath.Join(b2, "[2026-12-26 18_00_00] 혼합_001.ts"), "x")
	mustWrite(filepath.Join(b2, "[2026-12-26 18_30_00] 혼합_001.mkv"), "x")

	// Unrelated subfolder and empty broadcast subfolder are ignored.
	mustWrite(filepath.Join("misc", "unrelated.ts"), "x")
	if err := os.MkdirAll(filepath.Join(parent, "[2026-12-26 19_00_00] 빈폴더 (789)"), 0o755); err != nil {
		t.Fatal(err)
	}

	// Top-level file remains discovered alongside subfolders.
	mustWrite("[2026-12-26 20_00_00] 단일.ts", "x")

	groups, err := DiscoverGroups([]string{parent}, DiscoverOptions{}, nil)
	if err != nil {
		t.Fatalf("DiscoverGroups parent failed: %v", err)
	}
	if len(groups) != 4 {
		t.Fatalf("expected 4 groups (b1 ts, b2 ts, b2 mkv, top-level single), got %d: %+v", len(groups), groups)
	}
	g0 := groups[0]
	if g0.BaseName != "[2026-12-26 14_30_00] 채널 테스트" || len(g0.Files) != 4 {
		t.Fatalf("unexpected b1 group: %+v", g0)
	}
	if !samePath(g0.OutputDir, parent) || !samePath(g0.SourceDir, filepath.Join(parent, b1)) {
		t.Fatalf("unexpected b1 dirs: OutputDir=%q SourceDir=%q", g0.OutputDir, g0.SourceDir)
	}
	wantOrder := []string{
		"[2026-12-26 14_30_00] 채널 테스트_001.ts",
		"[2026-12-26 14_30_00] 채널 테스트_002.ts",
		"[2026-12-26 15_00_00] 채널 테스트_001.ts",
		"[2026-12-26 15_00_00] 채널 테스트_002.ts",
	}
	for i, want := range wantOrder {
		if filepath.Base(g0.Files[i]) != want {
			t.Fatalf("b1 file[%d]=%q want %q", i, filepath.Base(g0.Files[i]), want)
		}
	}

	// Directly passing the broadcast subfolder merges reconnect prefixes into 1 group and outputs inside it.
	b1Path := filepath.Join(parent, b1)
	direct, err := DiscoverGroups([]string{b1Path}, DiscoverOptions{}, nil)
	if err != nil {
		t.Fatalf("DiscoverGroups direct broadcast subdir failed: %v", err)
	}
	if len(direct) != 1 || len(direct[0].Files) != 4 {
		t.Fatalf("expected 1 group with 4 files, got %+v", direct)
	}
	if direct[0].OutputDir != "" || !samePath(direct[0].SourceDir, b1Path) {
		t.Fatalf("unexpected direct subdir dirs: OutputDir=%q SourceDir=%q", direct[0].OutputDir, direct[0].SourceDir)
	}
}

func TestMergeBroadcastSubdirOutputAndEmptyCleanup(t *testing.T) {
	ffmpeg, ffprobe := requireMediaTools(t)

	t.Run("parent_dir_outputs_to_parent_and_removes_empty_subdir", func(t *testing.T) {
		parent := t.TempDir()
		sub := filepath.Join(parent, "[2026-12-26 14_30_00] ch test (123)")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		seg1 := filepath.Join(sub, "[2026-12-26 14_30_00] ch test_001.ts")
		seg2 := filepath.Join(sub, "[2026-12-26 15_00_00] ch test_001.ts")
		genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
		genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")
		_ = os.WriteFile(filepath.Join(sub, "[2026-12-26 14_30_00] ch test_001.txt"), []byte("원본 제목"), 0o644)
		_ = os.WriteFile(filepath.Join(sub, "[2026-12-26 15_00_00] ch test_001.txt"), []byte("원본 제목"), 0o644)

		groups, err := DiscoverGroups([]string{parent}, DiscoverOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if len(groups) != 1 {
			t.Fatalf("expected 1 group, got %d", len(groups))
		}
		outs, err := Run(context.Background(), groups[0], Options{
			FFmpegPath:   ffmpeg,
			FFprobePath:  ffprobe,
			DeleteSource: true,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		wantOut := filepath.Join(parent, "[2026-12-26 14_30_00] ch test.ts")
		if len(outs) != 1 || !samePath(outs[0].Path, wantOut) {
			t.Fatalf("output=%+v want %q", outs, wantOut)
		}
		if math.Abs(outs[0].Duration-4.0) > 1.5 {
			t.Fatalf("expected duration ~4s, got %.2fs", outs[0].Duration)
		}
		if _, serr := os.Stat(filepath.Join(parent, "[2026-12-26 14_30_00] ch test.txt")); serr != nil {
			t.Fatalf("expected merged sidecar in parent dir: %v", serr)
		}
		if _, serr := os.Stat(sub); !os.IsNotExist(serr) {
			t.Fatalf("expected empty broadcast subdir removed, stat err=%v", serr)
		}
	})

	t.Run("non_empty_subdir_kept_when_extra_file_exists", func(t *testing.T) {
		parent := t.TempDir()
		sub := filepath.Join(parent, "[2026-12-26 14_30_00] ch keep (124)")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		seg1 := filepath.Join(sub, "[2026-12-26 14_30_00] ch keep_001.ts")
		genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
		extra := filepath.Join(sub, "keep.txt")
		_ = os.WriteFile(extra, []byte("keep"), 0o644)

		groups, err := DiscoverGroups([]string{parent}, DiscoverOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := Run(context.Background(), groups[0], Options{
			FFmpegPath:   ffmpeg,
			FFprobePath:  ffprobe,
			DeleteSource: true,
		}); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		if _, serr := os.Stat(extra); serr != nil {
			t.Fatalf("expected extra file kept: %v", serr)
		}
		if _, serr := os.Stat(sub); serr != nil {
			t.Fatalf("expected non-empty subdir kept: %v", serr)
		}
	})

	t.Run("direct_subdir_outputs_inside_subdir", func(t *testing.T) {
		parent := t.TempDir()
		sub := filepath.Join(parent, "[2026-12-26 14_30_00] ch direct (125)")
		if err := os.MkdirAll(sub, 0o755); err != nil {
			t.Fatal(err)
		}
		seg1 := filepath.Join(sub, "[2026-12-26 14_30_00] ch direct_001.ts")
		seg2 := filepath.Join(sub, "[2026-12-26 14_35_00] ch direct_001.ts")
		genSyntheticTS(t, ffmpeg, seg1, "320x180", "2", "")
		genSyntheticTS(t, ffmpeg, seg2, "320x180", "2", "")

		groups, err := DiscoverGroups([]string{sub}, DiscoverOptions{}, nil)
		if err != nil {
			t.Fatal(err)
		}
		outs, err := Run(context.Background(), groups[0], Options{
			FFmpegPath:  ffmpeg,
			FFprobePath: ffprobe,
		})
		if err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		wantOut := filepath.Join(sub, "[2026-12-26 14_30_00] ch direct.ts")
		if len(outs) != 1 || !samePath(outs[0].Path, wantOut) {
			t.Fatalf("output=%+v want %q", outs, wantOut)
		}
	})
}
