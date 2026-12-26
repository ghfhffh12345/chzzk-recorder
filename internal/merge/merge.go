package merge

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/report"
)

const (
	maxDiagnosticLen = 400
	minDurTolerance  = 2.0
	relDurTolerance  = 0.05
)

// Options configures lossless timestamp normalization and merging.
type Options struct {
	FFmpegPath   string
	FFprobePath  string // Optional; empty triggers PATH/bundled lookup.
	OutputDir    string // Optional; empty writes alongside each group's first input.
	Format       string // "" (keep input format), "ts", "mkv", "mp4", "webm".
	DeleteSource bool
	OnEvent      func(report.Event)
	OnLog        func(level, msg string)
}

// OutputFile describes a successfully verified output file produced by Run.
type OutputFile struct {
	Path        string
	SidecarPath string
	Bytes       int64
	Duration    float64
	InputCount  int
	Inputs      []string
	DeletedSrc  int
}

// StreamSpec captures stream parameters checked for lossless concatenation compatibility.
type StreamSpec struct {
	CodecType     string `json:"codec_type"`
	CodecName     string `json:"codec_name"`
	Profile       string `json:"profile"`
	Width         int    `json:"width"`
	Height        int    `json:"height"`
	PixFmt        string `json:"pix_fmt"`
	SampleRate    string `json:"sample_rate"`
	Channels      int    `json:"channels"`
	ChannelLayout string `json:"channel_layout"`
	StartTime     string `json:"start_time"`
	Duration      string `json:"duration"`
}

// MediaInfo holds container and stream metadata returned by ffprobe.
type MediaInfo struct {
	FormatName     string
	StartTime      float64
	Duration       float64
	Streams        []StreamSpec
	Video          []StreamSpec
	Audio          []StreamSpec
	concatDuration float64
}

// FindFFmpeg locates bundled ffmpeg (Windows) or ffmpeg on PATH.
func FindFFmpeg(explicit string) (string, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		p, err := exec.LookPath(trimmed)
		if err != nil {
			return "", fmt.Errorf("ffmpeg not found (%s): %w", chzzk.Redact(trimmed), err)
		}
		return p, nil
	}
	if runtime.GOOS == "windows" {
		if exe, err := os.Executable(); err == nil {
			bundled := filepath.Join(filepath.Dir(exe), "ffmpeg", "bin", "ffmpeg.exe")
			if st, serr := os.Stat(bundled); serr == nil && !st.IsDir() {
				return bundled, nil
			}
		}
	}
	p, err := exec.LookPath("ffmpeg")
	if err != nil {
		return "", errors.New("ffmpeg not found in PATH; please install FFmpeg or pass --ffmpeg")
	}
	return p, nil
}

// FindFFprobe locates ffprobe. An explicit path that cannot be found returns an error;
// automatic lookup returns ("", false, nil) when ffprobe is unavailable.
func FindFFprobe(explicit string) (string, bool, error) {
	if trimmed := strings.TrimSpace(explicit); trimmed != "" {
		p, err := exec.LookPath(trimmed)
		if err != nil {
			return "", false, fmt.Errorf("ffprobe not found (%s): %w", chzzk.Redact(trimmed), err)
		}
		return p, true, nil
	}
	if runtime.GOOS == "windows" {
		if exe, err := os.Executable(); err == nil {
			bundled := filepath.Join(filepath.Dir(exe), "ffmpeg", "bin", "ffprobe.exe")
			if st, serr := os.Stat(bundled); serr == nil && !st.IsDir() {
				return bundled, true, nil
			}
		}
	}
	p, err := exec.LookPath("ffprobe")
	if err != nil {
		return "", false, nil
	}
	return p, true, nil
}

// Probe inspects a media file using ffprobe JSON output.
func Probe(ctx context.Context, ffprobePath, mediaPath string) (*MediaInfo, error) {
	args := []string{
		"-v", "error",
		"-print_format", "json",
		"-show_format",
		"-show_streams",
		mediaPath,
	}
	var stdout, stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffprobePath, args...)
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		diag := cleanDiag(stderr.String(), mediaPath)
		if diag != "" {
			return nil, fmt.Errorf("ffprobe failed for %s: %s", filepath.Base(mediaPath), diag)
		}
		return nil, fmt.Errorf("ffprobe failed for %s: %w", filepath.Base(mediaPath), err)
	}
	var raw struct {
		Format struct {
			FormatName string `json:"format_name"`
			StartTime  string `json:"start_time"`
			Duration   string `json:"duration"`
		} `json:"format"`
		Streams []StreamSpec `json:"streams"`
	}
	if err := json.Unmarshal(stdout.Bytes(), &raw); err != nil {
		return nil, fmt.Errorf("parse ffprobe output for %s: %w", filepath.Base(mediaPath), err)
	}
	startTime, hasStartTime := parseTimestampSec(raw.Format.StartTime)
	info := &MediaInfo{
		FormatName: raw.Format.FormatName,
		StartTime:  startTime,
		Duration:   parseDurationSec(raw.Format.Duration),
		Streams:    raw.Streams,
	}
	var (
		hasStreamStart bool
		minStreamStart float64
	)
	for _, s := range raw.Streams {
		switch s.CodecType {
		case "video":
			info.Video = append(info.Video, s)
		case "audio":
			info.Audio = append(info.Audio, s)
		}
		if info.Duration <= 0 {
			if sd := parseDurationSec(s.Duration); sd > info.Duration {
				info.Duration = sd
			}
		}
		if ss, ok := parseTimestampSec(s.StartTime); ok {
			if !hasStreamStart || ss < minStreamStart {
				minStreamStart = ss
				hasStreamStart = true
			}
		}
	}
	if !hasStartTime && hasStreamStart {
		info.StartTime = minStreamStart
	}
	// Matroska/WebM headers store Duration relative to timestamp 0 rather than start_time,
	// so ffprobe reports end_time when start_time > 0. Subtract start_time so concat demuxing
	// does not insert empty gaps and duration verification reflects true media length.
	if isMatroskaFormat(info.FormatName) && info.StartTime > 0 && info.Duration > info.StartTime {
		info.Duration -= info.StartTime
		info.concatDuration = info.Duration
	}
	return info, nil
}

// Compatible reports whether two files can be concatenated losslessly with -c copy.
func Compatible(a, b *MediaInfo) (bool, string) {
	if a == nil || b == nil {
		return false, "missing probe info"
	}
	if len(a.Video) != len(b.Video) {
		return false, fmt.Sprintf("video stream count %d != %d", len(a.Video), len(b.Video))
	}
	if len(a.Audio) != len(b.Audio) {
		return false, fmt.Sprintf("audio stream count %d != %d", len(a.Audio), len(b.Audio))
	}
	for i := range a.Video {
		va, vb := a.Video[i], b.Video[i]
		if va.CodecName != vb.CodecName {
			return false, fmt.Sprintf("video codec %s != %s", va.CodecName, vb.CodecName)
		}
		if va.Width != vb.Width || va.Height != vb.Height {
			return false, fmt.Sprintf("resolution %dx%d != %dx%d", va.Width, va.Height, vb.Width, vb.Height)
		}
		if va.PixFmt != "" && vb.PixFmt != "" && va.PixFmt != vb.PixFmt {
			return false, fmt.Sprintf("pix_fmt %s != %s", va.PixFmt, vb.PixFmt)
		}
	}
	for i := range a.Audio {
		aa, ab := a.Audio[i], b.Audio[i]
		if aa.CodecName != ab.CodecName {
			return false, fmt.Sprintf("audio codec %s != %s", aa.CodecName, ab.CodecName)
		}
		if aa.SampleRate != "" && ab.SampleRate != "" && aa.SampleRate != ab.SampleRate {
			return false, fmt.Sprintf("sample_rate %s != %s", aa.SampleRate, ab.SampleRate)
		}
		if aa.Channels != ab.Channels {
			return false, fmt.Sprintf("audio channels %d != %d", aa.Channels, ab.Channels)
		}
	}
	return true, ""
}

// Run normalizes and merges a single Group, returning verified outputs.
// When stream specs change mid-group (and ffprobe is available), consecutive compatible runs
// are emitted as separate lossless files (_part1, _part2, ...).
func Run(ctx context.Context, group Group, opts Options) ([]OutputFile, error) {
	if len(group.Files) == 0 {
		return nil, errors.New("merge group has no input files")
	}
	ffmpegPath, err := FindFFmpeg(opts.FFmpegPath)
	if err != nil {
		return nil, err
	}
	ffprobePath, hasFFprobe, err := FindFFprobe(opts.FFprobePath)
	if err != nil {
		return nil, err
	}
	outFmt := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Format), "."))
	if outFmt != "" && outFmt != "ts" && outFmt != "mkv" && outFmt != "mp4" && outFmt != "webm" {
		return nil, fmt.Errorf("unsupported merge format %q (supported: ts, mkv, mp4, webm)", outFmt)
	}

	logf := opts.OnLog
	if logf == nil {
		logf = func(string, string) {}
	}
	emit := opts.OnEvent
	if emit == nil {
		emit = func(report.Event) {}
	}

	// Deduplicate missing or empty files gracefully while keeping order.
	inputs := make([]string, 0, len(group.Files))
	seen := make(map[string]struct{}, len(group.Files))
	for _, f := range group.Files {
		abs, aerr := filepath.Abs(f)
		if aerr != nil {
			abs = filepath.Clean(f)
		}
		k := pathKey(abs)
		if _, dup := seen[k]; dup {
			continue
		}
		seen[k] = struct{}{}
		st, serr := os.Stat(abs)
		if serr != nil {
			logf("warn", fmt.Sprintf("input missing, skipping: %s", filepath.Base(abs)))
			continue
		}
		if st.Size() == 0 {
			logf("warn", fmt.Sprintf("input empty, skipping: %s", filepath.Base(abs)))
			continue
		}
		inputs = append(inputs, abs)
	}
	if len(inputs) == 0 {
		return nil, errors.New("no non-empty input files available for merge")
	}

	type probedInput struct {
		path string
		info *MediaInfo
	}
	type compatRun struct {
		items []probedInput
	}

	var runs []compatRun
	if hasFFprobe {
		var cur compatRun
		for _, in := range inputs {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			info, perr := Probe(ctx, ffprobePath, in)
			if perr != nil {
				emit(report.Event{
					Kind:      "merge",
					LiveID:    group.LiveID,
					Rendition: group.Rendition,
					State:     "failed",
					Category:  "probe_failed",
					Reason:    "ffprobe_error",
					FileName:  filepath.Base(in),
				})
				return nil, perr
			}
			if len(info.Video)+len(info.Audio) == 0 {
				emit(report.Event{
					Kind:      "merge",
					LiveID:    group.LiveID,
					Rendition: group.Rendition,
					State:     "failed",
					Category:  "probe_failed",
					Reason:    "no_input_streams",
					FileName:  filepath.Base(in),
				})
				return nil, fmt.Errorf("input has no video or audio streams: %s", filepath.Base(in))
			}
			if len(cur.items) == 0 {
				cur.items = append(cur.items, probedInput{path: in, info: info})
				continue
			}
			if ok, reason := Compatible(cur.items[0].info, info); !ok {
				logf("warn", fmt.Sprintf("stream parameters changed before %s (%s); splitting into separate lossless output", filepath.Base(in), reason))
				runs = append(runs, cur)
				cur = compatRun{items: []probedInput{{path: in, info: info}}}
			} else {
				cur.items = append(cur.items, probedInput{path: in, info: info})
			}
		}
		if len(cur.items) > 0 {
			runs = append(runs, cur)
		}
		if len(runs) > 1 {
			inCount := len(inputs)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "split",
				Category:   "incompatible_streams",
				Reason:     "stream_spec_changed",
				InputCount: &inCount,
				FileName:   filepath.Base(inputs[0]),
			})
		}
	} else {
		logf("warn", "ffprobe not found; skipping stream compatibility check and disabling source deletion")
		if opts.DeleteSource {
			inCount := len(inputs)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "skipped",
				Category:   "delete_blocked",
				Reason:     "ffprobe_not_found",
				InputCount: &inCount,
				FileName:   filepath.Base(inputs[0]),
			})
		}
		items := make([]probedInput, len(inputs))
		for i, in := range inputs {
			items[i] = probedInput{path: in}
		}
		runs = []compatRun{{items: items}}
	}

	baseName := group.BaseName
	if baseName == "" {
		baseName = deriveGroupBaseName(inputs)
	}

	// Capture original title and sidecar mappings before any files are replaced/removed.
	origTitle := strings.TrimSpace(group.Title)
	inputSidecars := make(map[string]string, len(inputs))
	for _, in := range inputs {
		if sc := findInputSidecar(in); sc != "" {
			inputSidecars[pathKey(in)] = sc
			if origTitle == "" {
				if data, rerr := os.ReadFile(sc); rerr == nil && strings.TrimSpace(string(data)) != "" {
					origTitle = string(data)
				}
			}
		}
	}

	outputs := make([]OutputFile, 0, len(runs))
	var firstErr error
	multiRun := len(runs) > 1
	keptSidecarKeys := make(map[string]struct{})
	deletedInputKeys := make(map[string]struct{})
	type candidateSidecar struct {
		path string
	}
	var candidateDeletedSidecars []candidateSidecar

	for runIdx, run := range runs {
		if ctx.Err() != nil {
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			inCount := len(run.items)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "abandoned",
				Category:   "cancelled",
				Reason:     "context_cancelled",
				InputCount: &inCount,
				FileName:   filepath.Base(run.items[0].path),
			})
			break
		}

		runPaths := make([]string, len(run.items))
		var (
			sumDur         float64
			allDurKnown    = hasFFprobe
			allMPEGTS      = hasFFprobe
			hasAAC         = false
			firstProbeInfo *MediaInfo
		)
		for i, it := range run.items {
			runPaths[i] = it.path
			if it.info != nil {
				if firstProbeInfo == nil {
					firstProbeInfo = it.info
				}
				if it.info.Duration > 0 {
					sumDur += it.info.Duration
				} else {
					allDurKnown = false
				}
				if !strings.Contains(strings.ToLower(it.info.FormatName), "mpegts") {
					allMPEGTS = false
				}
				for _, a := range it.info.Audio {
					if a.CodecName == "aac" {
						hasAAC = true
					}
				}
			}
		}
		if !hasFFprobe {
			allMPEGTS = true
			for _, p := range runPaths {
				if mediaExtFromPath(p) != "ts" {
					allMPEGTS = false
					break
				}
			}
		}

		targetFmt := outFmt
		if targetFmt == "" {
			targetFmt = mediaExtFromPath(runPaths[0])
		}
		if firstProbeInfo != nil {
			if cerr := checkContainerCompatibility(targetFmt, firstProbeInfo); cerr != nil {
				inCount := len(runPaths)
				emit(report.Event{
					Kind:       "merge",
					LiveID:     group.LiveID,
					Rendition:  group.Rendition,
					State:      "failed",
					Category:   "incompatible_container",
					Reason:     containerFailReason(targetFmt),
					InputCount: &inCount,
					FileName:   filepath.Base(runPaths[0]),
				})
				logf("error", fmt.Sprintf("cannot remux into %s: %v", targetFmt, cerr))
				if firstErr == nil {
					firstErr = cerr
				}
				continue
			}
		}

		outDir := strings.TrimSpace(opts.OutputDir)
		if outDir == "" {
			outDir = strings.TrimSpace(group.OutputDir)
		}
		if outDir == "" {
			outDir = filepath.Dir(runPaths[0])
		}
		if err := os.MkdirAll(outDir, 0o755); err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("create output directory: %w", err)
			}
			continue
		}

		canDelete := opts.DeleteSource && hasFFprobe && allDurKnown
		if opts.DeleteSource && hasFFprobe && !allDurKnown {
			logf("warn", "one or more inputs lack duration metadata; keeping source files")
		}

		stem := baseName
		if multiRun {
			stem = fmt.Sprintf("%s_part%d", baseName, runIdx+1)
		} else if len(runPaths) == 1 && !canDelete {
			stem = baseName + "_normalized"
		}

		finalName, shortened := shortenFilename(stem + "." + targetFmt)
		finalPath := filepath.Join(outDir, finalName)
		replacesInput := false
		for _, in := range runPaths {
			if samePath(in, finalPath) {
				replacesInput = true
				break
			}
		}
		if !replacesInput || !canDelete {
			if uniq, uerr := uniquePath(finalPath); uerr == nil {
				finalPath = uniq
				finalName = filepath.Base(finalPath)
			} else if firstErr == nil {
				firstErr = uerr
				continue
			}
		}

		tempPath, terr := reserveTempPart(outDir, finalName)
		if terr != nil {
			if firstErr == nil {
				firstErr = terr
			}
			continue
		}

		var concatListPath string
		if len(runPaths) > 1 {
			lf, lerr := os.CreateTemp("", "chzzk-concat-*.txt")
			if lerr != nil {
				_ = os.Remove(tempPath)
				if firstErr == nil {
					firstErr = lerr
				}
				continue
			}
			concatListPath = lf.Name()
			var b strings.Builder
			for _, it := range run.items {
				fmt.Fprintf(&b, "file '%s'\n", escapeConcatPath(it.path))
				if it.info != nil && it.info.concatDuration > 0 {
					fmt.Fprintf(&b, "duration %.6f\n", it.info.concatDuration)
				}
			}
			_, werr := lf.WriteString(b.String())
			cerr := lf.Close()
			if werr != nil || cerr != nil {
				_ = os.Remove(concatListPath)
				_ = os.Remove(tempPath)
				if werr == nil {
					werr = cerr
				}
				if firstErr == nil {
					firstErr = werr
				}
				continue
			}
		}

		inCount := len(runPaths)
		emit(report.Event{
			Kind:       "merge",
			LiveID:     group.LiveID,
			Rendition:  group.Rendition,
			State:      "started",
			InputCount: &inCount,
			FileName:   filepath.Base(finalPath),
		})
		if len(runPaths) == 1 {
			logf("info", fmt.Sprintf("normalizing: %s -> %s", filepath.Base(runPaths[0]), filepath.Base(finalPath)))
		} else {
			logf("info", fmt.Sprintf("merging %d files -> %s", len(runPaths), filepath.Base(finalPath)))
		}

		useAACBSF := targetFmt == "mp4" && allMPEGTS && (hasAAC || !hasFFprobe)
		ffArgs := BuildFFmpegArgs(concatListPath, runPaths, targetFmt, tempPath, useAACBSF)
		var stderr bytes.Buffer
		cmd := exec.CommandContext(ctx, ffmpegPath, ffArgs...)
		cmd.Stderr = &stderr
		ffErr := cmd.Run()
		if concatListPath != "" {
			_ = os.Remove(concatListPath)
		}

		if ctx.Err() != nil {
			_ = os.Remove(tempPath)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "abandoned",
				Category:   "cancelled",
				Reason:     "context_cancelled",
				InputCount: &inCount,
				FileName:   filepath.Base(finalPath),
			})
			logf("warn", fmt.Sprintf("merge cancelled; partial output removed and sources kept: %s", filepath.Base(finalPath)))
			if firstErr == nil {
				firstErr = ctx.Err()
			}
			break
		}
		if ffErr != nil {
			_ = os.Remove(tempPath)
			diag := cleanDiag(stderr.String(), tempPath)
			reason := "exec_error"
			var exitErr *exec.ExitError
			if errors.As(ffErr, &exitErr) {
				reason = fmt.Sprintf("exit_code=%d", exitErr.ExitCode())
			}
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "failed",
				Category:   "ffmpeg_error",
				Reason:     reason,
				InputCount: &inCount,
				FileName:   filepath.Base(finalPath),
			})
			errMsg := fmt.Errorf("ffmpeg merge failed for %s: %s", filepath.Base(finalPath), diagOrErr(diag, ffErr))
			logf("error", errMsg.Error())
			if firstErr == nil {
				firstErr = errMsg
			}
			continue
		}

		st, serr := os.Stat(tempPath)
		if serr != nil || st.Size() == 0 {
			_ = os.Remove(tempPath)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "failed",
				Category:   "verify_failed",
				Reason:     "empty_output",
				InputCount: &inCount,
				FileName:   filepath.Base(finalPath),
			})
			errMsg := fmt.Errorf("merge produced empty output for %s", filepath.Base(finalPath))
			logf("error", errMsg.Error())
			if firstErr == nil {
				firstErr = errMsg
			}
			continue
		}

		var outDur float64
		if hasFFprobe {
			outInfo, perr := Probe(ctx, ffprobePath, tempPath)
			if perr != nil {
				_ = os.Remove(tempPath)
				if ctx.Err() != nil {
					emit(report.Event{
						Kind:       "merge",
						LiveID:     group.LiveID,
						Rendition:  group.Rendition,
						State:      "abandoned",
						Category:   "cancelled",
						Reason:     "context_cancelled",
						InputCount: &inCount,
						FileName:   filepath.Base(finalPath),
					})
					if firstErr == nil {
						firstErr = ctx.Err()
					}
					break
				}
				emit(report.Event{
					Kind:       "merge",
					LiveID:     group.LiveID,
					Rendition:  group.Rendition,
					State:      "failed",
					Category:   "verify_failed",
					Reason:     "probe_output_failed",
					InputCount: &inCount,
					FileName:   filepath.Base(finalPath),
				})
				logf("error", perr.Error())
				if firstErr == nil {
					firstErr = perr
				}
				continue
			}
			if len(outInfo.Video)+len(outInfo.Audio) == 0 {
				_ = os.Remove(tempPath)
				emit(report.Event{
					Kind:       "merge",
					LiveID:     group.LiveID,
					Rendition:  group.Rendition,
					State:      "failed",
					Category:   "verify_failed",
					Reason:     "no_output_streams",
					InputCount: &inCount,
					FileName:   filepath.Base(finalPath),
				})
				errMsg := fmt.Errorf("merge verification failed: no streams in %s", filepath.Base(finalPath))
				logf("error", errMsg.Error())
				if firstErr == nil {
					firstErr = errMsg
				}
				continue
			}
			outDur = outInfo.Duration
			if outDur <= 0 {
				_ = os.Remove(tempPath)
				emit(report.Event{
					Kind:       "merge",
					LiveID:     group.LiveID,
					Rendition:  group.Rendition,
					State:      "failed",
					Category:   "verify_failed",
					Reason:     "missing_output_duration",
					InputCount: &inCount,
					FileName:   filepath.Base(finalPath),
				})
				errMsg := fmt.Errorf("merge verification failed: missing duration in %s", filepath.Base(finalPath))
				logf("error", errMsg.Error())
				if firstErr == nil {
					firstErr = errMsg
				}
				continue
			}
			if allDurKnown && sumDur > 0 {
				tol := math.Max(minDurTolerance, sumDur*relDurTolerance)
				if math.Abs(outDur-sumDur) > tol {
					_ = os.Remove(tempPath)
					emit(report.Event{
						Kind:            "merge",
						LiveID:          group.LiveID,
						Rendition:       group.Rendition,
						State:           "failed",
						Category:        "verify_failed",
						Reason:          "duration_mismatch",
						InputCount:      &inCount,
						DurationSeconds: &outDur,
						FileName:        filepath.Base(finalPath),
					})
					errMsg := fmt.Errorf("merge verification failed for %s: output duration %.2fs != expected %.2fs (tolerance %.2fs)", filepath.Base(finalPath), outDur, sumDur, tol)
					logf("error", errMsg.Error())
					if firstErr == nil {
						firstErr = errMsg
					}
					continue
				}
			}
		}

		if rerr := os.Rename(tempPath, finalPath); rerr != nil {
			_ = os.Remove(tempPath)
			emit(report.Event{
				Kind:       "merge",
				LiveID:     group.LiveID,
				Rendition:  group.Rendition,
				State:      "failed",
				Category:   "rename_error",
				Reason:     "rename_failed",
				InputCount: &inCount,
				FileName:   filepath.Base(finalPath),
			})
			errMsg := fmt.Errorf("failed to finalize %s: %w", filepath.Base(finalPath), rerr)
			logf("error", errMsg.Error())
			if firstErr == nil {
				firstErr = errMsg
			}
			continue
		}

		var outSidecar string
		if origTitle != "" && (shortened || len(inputSidecars) > 0) {
			if sc, scerr := saveOriginalTitlePath(finalPath, origTitle); scerr == nil {
				outSidecar = sc
				keptSidecarKeys[pathKey(sc)] = struct{}{}
			} else {
				logf("warn", fmt.Sprintf("failed to save title sidecar for %s: %v", filepath.Base(finalPath), chzzk.Redact(scerr.Error())))
			}
		}

		deletedCount := 0
		if canDelete {
			for _, src := range runPaths {
				if samePath(src, finalPath) {
					deletedCount++
					deletedInputKeys[pathKey(src)] = struct{}{}
					if sc := inputSidecars[pathKey(src)]; sc != "" {
						candidateDeletedSidecars = append(candidateDeletedSidecars, candidateSidecar{path: sc})
					}
					continue
				}
				if rmErr := os.Remove(src); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
					logf("warn", fmt.Sprintf("failed to remove source file %s: %s", filepath.Base(src), chzzk.Redact(rmErr.Error())))
				} else {
					deletedCount++
					deletedInputKeys[pathKey(src)] = struct{}{}
					if sc := inputSidecars[pathKey(src)]; sc != "" {
						candidateDeletedSidecars = append(candidateDeletedSidecars, candidateSidecar{path: sc})
					}
				}
			}
		}

		size := st.Size()
		var durPtr *float64
		if outDur > 0 {
			d := outDur
			durPtr = &d
		}
		emit(report.Event{
			Kind:            "merge",
			LiveID:          group.LiveID,
			Rendition:       group.Rendition,
			State:           "succeeded",
			InputCount:      &inCount,
			Bytes:           &size,
			DurationSeconds: durPtr,
			FileName:        filepath.Base(finalPath),
		})
		logf("info", fmt.Sprintf("saved merged file: %s (%d bytes)", filepath.Base(finalPath), size))

		outputs = append(outputs, OutputFile{
			Path:        finalPath,
			SidecarPath: outSidecar,
			Bytes:       size,
			Duration:    outDur,
			InputCount:  inCount,
			Inputs:      runPaths,
			DeletedSrc:  deletedCount,
		})
	}

	// Clean up source title sidecars only if no output or undeleted input still references them.
	if len(candidateDeletedSidecars) > 0 {
		for k, sc := range inputSidecars {
			if _, deleted := deletedInputKeys[k]; !deleted {
				keptSidecarKeys[pathKey(sc)] = struct{}{}
			}
		}
		removedSidecars := make(map[string]struct{})
		for _, cs := range candidateDeletedSidecars {
			sk := pathKey(cs.path)
			if _, keep := keptSidecarKeys[sk]; keep {
				continue
			}
			if _, done := removedSidecars[sk]; done {
				continue
			}
			removedSidecars[sk] = struct{}{}
			if rmErr := os.Remove(cs.path); rmErr != nil && !errors.Is(rmErr, os.ErrNotExist) {
				logf("warn", fmt.Sprintf("failed to remove source sidecar %s: %s", filepath.Base(cs.path), chzzk.Redact(rmErr.Error())))
			}
		}
	}

	if group.SourceDir != "" && len(deletedInputKeys) > 0 {
		if rmErr := os.Remove(group.SourceDir); rmErr == nil {
			logf("debug", fmt.Sprintf("removed empty folder: %s", filepath.Base(group.SourceDir)))
		}
	}

	return outputs, firstErr
}

// BuildFFmpegArgs constructs lossless FFmpeg arguments for normalization or concat demuxing.
func BuildFFmpegArgs(concatListPath string, inputs []string, format, outputPath string, useAACAdtsToAsc bool) []string {
	args := []string{
		"-hide_banner",
		"-nostats",
		"-loglevel", "warning",
		"-y",
		"-fflags", "+genpts+discardcorrupt",
	}
	if concatListPath != "" {
		args = append(args, "-f", "concat", "-safe", "0", "-i", concatListPath)
	} else {
		args = append(args, "-i", inputs[0])
	}
	args = append(args, "-map", "0:v?", "-map", "0:a?")
	if format == "mkv" {
		args = append(args, "-map", "0:s?")
	}
	args = append(args, "-c", "copy", "-map_metadata", "0")

	switch format {
	case "ts":
		args = append(args,
			"-f", "mpegts",
			"-mpegts_flags", "resend_headers",
			"-mpegts_copyts", "0",
			"-avoid_negative_ts", "make_zero",
			"-muxpreload", "0",
			"-muxdelay", "0",
		)
	case "mkv":
		args = append(args, "-f", "matroska", "-avoid_negative_ts", "make_zero")
	case "mp4":
		if useAACAdtsToAsc {
			args = append(args, "-bsf:a", "aac_adtstoasc")
		}
		args = append(args, "-f", "mp4", "-movflags", "+faststart", "-avoid_negative_ts", "make_zero")
	case "webm":
		args = append(args, "-f", "webm", "-avoid_negative_ts", "make_zero")
	}
	args = append(args, outputPath)
	return args
}

func checkContainerCompatibility(targetFmt string, info *MediaInfo) error {
	switch targetFmt {
	case "mp4":
		for _, v := range info.Video {
			switch v.CodecName {
			case "h264", "hevc", "av1", "vp9", "mpeg4", "h263", "mjpeg":
			default:
				return fmt.Errorf("video codec %q is not supported in mp4 without re-encoding", v.CodecName)
			}
		}
		for _, a := range info.Audio {
			switch a.CodecName {
			case "aac", "mp3", "ac3", "eac3", "flac", "alac", "opus", "mp2":
			default:
				return fmt.Errorf("audio codec %q is not supported in mp4 without re-encoding", a.CodecName)
			}
		}
	case "webm":
		for _, v := range info.Video {
			switch v.CodecName {
			case "vp8", "vp9", "av1":
			default:
				return fmt.Errorf("video codec %q is not supported in webm without re-encoding", v.CodecName)
			}
		}
		for _, a := range info.Audio {
			switch a.CodecName {
			case "opus", "vorbis":
			default:
				return fmt.Errorf("audio codec %q is not supported in webm without re-encoding", a.CodecName)
			}
		}
	case "ts":
		for _, v := range info.Video {
			switch v.CodecName {
			case "h264", "hevc", "mpeg2video", "mpeg1video", "mpeg4":
			default:
				return fmt.Errorf("video codec %q is not supported in mpegts without re-encoding", v.CodecName)
			}
		}
		for _, a := range info.Audio {
			switch a.CodecName {
			case "aac", "mp3", "mp2", "ac3", "eac3", "opus":
			default:
				return fmt.Errorf("audio codec %q is not supported in mpegts without re-encoding", a.CodecName)
			}
		}
	}
	return nil
}

func containerFailReason(targetFmt string) string {
	if targetFmt == "mp4" {
		return "mp4_incompatible"
	}
	return targetFmt + "_incompatible"
}

func isMatroskaFormat(formatName string) bool {
	lower := strings.ToLower(formatName)
	return strings.Contains(lower, "matroska") || strings.Contains(lower, "webm")
}

func parseTimestampSec(raw string) (float64, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "N/A") {
		return 0, false
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0, false
	}
	return v, true
}

func parseDurationSec(raw string) float64 {
	raw = strings.TrimSpace(raw)
	if raw == "" || strings.EqualFold(raw, "N/A") {
		return 0
	}
	v, err := strconv.ParseFloat(raw, 64)
	if err != nil || v <= 0 || math.IsNaN(v) || math.IsInf(v, 0) {
		return 0
	}
	return v
}

func cleanDiag(raw, localPath string) string {
	msg := strings.TrimSpace(raw)
	if localPath != "" {
		msg = strings.ReplaceAll(msg, localPath, "[file]")
	}
	msg = strings.ReplaceAll(msg, "\r\n", " | ")
	msg = strings.ReplaceAll(msg, "\n", " | ")
	msg = strings.ReplaceAll(msg, "\r", " | ")
	msg = chzzk.Redact(msg)
	if len(msg) > maxDiagnosticLen {
		msg = truncateUTF8(msg, maxDiagnosticLen) + "..."
	}
	return msg
}

func diagOrErr(diag string, err error) string {
	if diag != "" {
		return diag
	}
	return chzzk.Redact(err.Error())
}
