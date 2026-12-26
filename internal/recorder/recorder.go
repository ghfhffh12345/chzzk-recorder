package recorder

import (
	"bufio"
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/continuity"
	"chzzk-recorder/internal/hls"
	"chzzk-recorder/internal/merge"
	"chzzk-recorder/internal/rclone"
	"chzzk-recorder/internal/report"
)

const (
	FFmpegFinalizeTimeout  = 60 * time.Second
	ReconnectBaseDelay     = 2 * time.Second
	ReconnectMaxDelay      = 30 * time.Second
	StableRecordingWindow  = 60 * time.Second
	DefaultPollInterval    = 60 * time.Second
)

var (
	outTimePattern = regexp.MustCompile(`(\d+):(\d+):(\d+)\.(\d+)`)
)

// Options configures the recorder CLI behavior.
type Options struct {
	ChannelID      string
	OutputDir      string
	Format         string // "ts", "mkv", "webm"
	Quality        string // "best" or specific like "1080p60"
	SplitMinutes   int
	Lookback       time.Duration
	Wait           bool
	Once           bool
	PollInterval   time.Duration
	Threads        int
	FFmpegPath     string
	Proxy          string
	DisableProxy   bool
	Cookies        chzzk.AuthCookies
	ReportPath     string
	Duration       time.Duration
	Verbose        bool
	APIBaseURL     string // optional override for testing
	Quiet          bool
	Out            io.Writer

	RcloneDest        string
	RclonePath        string
	RcloneConfig      string
	RcloneArgs        string
	RcloneArgsList    []string
	RcloneConcurrency int
	RcloneTimeout     time.Duration // 0 means unlimited wait during Drain; negative uses rclone.DefaultDrainTimeout.
	RcloneRunner      rclone.Runner
	RcloneSkipProbe   bool

	MergeEnabled      bool
	MergeFormat       string // "" (keep input), "ts", "mkv", "mp4", "webm"
	MergeDeleteSource bool
	FFprobePath       string
}

// Progress holds live FFmpeg recording metrics.
type Progress struct {
	ChannelName string
	Rendition   string
	CDN         string
	Mode        string
	Bitrate     string
	Speed       string
	TotalSize   string
	OutTime     string
	StartTime   string
}

// Recorder orchestrates live detection, quality selection, continuity streaming, and FFmpeg muxing.
type Recorder struct {
	opts     Options
	api      *chzzk.Client
	cdnHTTP  *http.Client
	proxyCfg chzzk.ProxyConfig
	reporter *report.Writer
	uploader *rclone.Uploader
	out      io.Writer

	splitSecondsOverride int

	logMu          sync.Mutex
	progressActive bool
	progMu         sync.Mutex
	lastProg       Progress

	folderMu        sync.Mutex
	activeFolderKey string
	inactiveDirs    map[string]string
}

// New validates options and initializes a Recorder.
func New(opts Options) (*Recorder, error) {
	if opts.OutputDir == "" {
		opts.OutputDir = "."
	}
	opts.Format = strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.Format), "."))
	if opts.Format == "" {
		opts.Format = "ts"
	}
	if opts.Format != "ts" && opts.Format != "mkv" && opts.Format != "webm" {
		return nil, fmt.Errorf("unsupported format %q (supported: ts, mkv, webm)", opts.Format)
	}
	if opts.Quality == "" {
		opts.Quality = "best"
	}
	if opts.SplitMinutes < 0 {
		opts.SplitMinutes = 0
	}
	if opts.SplitMinutes > 10080 {
		opts.SplitMinutes = 10080
	}
	if opts.PollInterval <= 0 {
		opts.PollInterval = DefaultPollInterval
	}
	if opts.Threads <= 0 {
		opts.Threads = 2
	}
	if opts.Threads > 10 {
		opts.Threads = 10
	}
	if opts.Out == nil {
		opts.Out = os.Stderr
	}
	if opts.MergeDeleteSource && !opts.MergeEnabled {
		return nil, errors.New("--delete-source requires --merge")
	}
	if opts.MergeFormat != "" {
		mf := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(opts.MergeFormat), "."))
		if mf != "ts" && mf != "mkv" && mf != "mp4" && mf != "webm" {
			return nil, fmt.Errorf("unsupported merge format %q (supported: ts, mkv, mp4, webm)", mf)
		}
		opts.MergeFormat = mf
	}
	if opts.MergeEnabled && strings.TrimSpace(opts.FFprobePath) != "" {
		p, _, err := merge.FindFFprobe(opts.FFprobePath)
		if err != nil {
			return nil, err
		}
		opts.FFprobePath = p
	}
	if opts.FFmpegPath == "" {
		p, err := FindFFmpeg()
		if err != nil {
			return nil, err
		}
		opts.FFmpegPath = p
	}

	proxyCfg, err := chzzk.ResolveProxyConfig(opts.Proxy, opts.DisableProxy)
	if err != nil {
		return nil, err
	}
	if err := proxyCfg.ValidateEnv(); err != nil {
		return nil, err
	}
	activeProxy, err := proxyCfg.ResolveForURL("https://api.chzzk.naver.com/")
	if err != nil {
		return nil, err
	}

	api := chzzk.NewClient(opts.Cookies)
	api.SetProxy(proxyCfg)
	if opts.APIBaseURL != "" {
		api.SetBaseURL(opts.APIBaseURL)
	}

	var rep *report.Writer
	if opts.ReportPath != "" {
		var err error
		rep, err = report.Open(opts.ReportPath)
		if err != nil {
			return nil, fmt.Errorf("open continuity report: %w", err)
		}
	}

	r := &Recorder{
		opts:     opts,
		api:      api,
		cdnHTTP: &http.Client{
			Timeout:   10 * time.Second,
			Transport: chzzk.NewDefaultTransport(proxyCfg),
		},
		proxyCfg: proxyCfg,
		reporter: rep,
		out:      opts.Out,
	}

	if dest := strings.TrimSpace(opts.RcloneDest); dest != "" {
		up, uerr := rclone.New(rclone.Config{
			Dest:          dest,
			RclonePath:    opts.RclonePath,
			ConfigPath:    opts.RcloneConfig,
			ExtraArgs:     opts.RcloneArgs,
			ExtraArgsList: opts.RcloneArgsList,
			Concurrency:   opts.RcloneConcurrency,
			DrainTimeout: opts.RcloneTimeout,
			Runner:       opts.RcloneRunner,
			SkipProbe:    opts.RcloneSkipProbe,
			OnEvent: func(ev report.Event) {
				ev.ChannelID = r.opts.ChannelID
				r.reporter.Write(ev)
			},
			OnLog: func(level, msg string) {
				r.logf(level, "%s", msg)
			},
			OnUploaded: func(localPath string) {
				r.tryRemoveInactiveDir(filepath.Dir(localPath))
			},
		})
		if uerr != nil {
			_ = rep.Close()
			return nil, uerr
		}
		r.uploader = up
	}
	if activeProxy != nil {
		r.logf("info", "proxy enabled: %s", chzzk.RedactProxyURL(activeProxy))
	}

	return r, nil
}

// Drain waits for pending rclone uploads until ctx is cancelled or RcloneTimeout expires.
// Returns the number of abandoned (un-uploaded) files.
func (r *Recorder) Drain(ctx context.Context) int {
	if r.uploader == nil {
		r.pruneInactiveDirs()
		return 0
	}
	abandoned := r.uploader.Drain(ctx)
	r.pruneInactiveDirs()
	return abandoned
}

// Close drains any remaining uploads and releases optional report resources.
func (r *Recorder) Close() error {
	if r.uploader != nil {
		r.uploader.Drain(context.Background())
	}
	r.pruneInactiveDirs()
	return r.reporter.Close()
}

// FindFFmpeg locates bundled ffmpeg (Windows) or ffmpeg on PATH.
func FindFFmpeg() (string, error) {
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

func (r *Recorder) logf(level, format string, args ...any) {
	if level == "debug" && !r.opts.Verbose {
		return
	}
	if r.opts.Quiet && level != "error" {
		return
	}
	msg := chzzk.Redact(fmt.Sprintf(format, args...))
	ts := time.Now().Format("2006-01-02 15:04:05")
	r.logMu.Lock()
	if r.progressActive {
		fmt.Fprintln(r.out)
		r.progressActive = false
	}
	fmt.Fprintf(r.out, "%s [%s] %s\n", ts, strings.ToUpper(level), msg)
	r.logMu.Unlock()
}

func (r *Recorder) effectiveSplitSeconds() int {
	if r.splitSecondsOverride > 0 {
		return r.splitSecondsOverride
	}
	return r.opts.SplitMinutes * 60
}

func dirKey(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func (r *Recorder) setActiveSplitDir(dir string) {
	if dir == "" {
		return
	}
	clean := filepath.Clean(dir)
	key := dirKey(clean)
	if key == dirKey(r.opts.OutputDir) {
		return
	}
	r.folderMu.Lock()
	r.activeFolderKey = key
	delete(r.inactiveDirs, key)
	r.folderMu.Unlock()
}

func (r *Recorder) markSplitDirInactive(dir string) {
	if dir == "" {
		return
	}
	clean := filepath.Clean(dir)
	key := dirKey(clean)
	if key == dirKey(r.opts.OutputDir) {
		return
	}
	r.folderMu.Lock()
	if r.activeFolderKey == key {
		r.activeFolderKey = ""
	}
	if r.inactiveDirs == nil {
		r.inactiveDirs = make(map[string]string)
	}
	r.inactiveDirs[key] = clean
	r.folderMu.Unlock()
	r.tryRemoveInactiveDir(clean)
}

func (r *Recorder) tryRemoveInactiveDir(dir string) {
	if dir == "" {
		return
	}
	key := dirKey(dir)
	r.folderMu.Lock()
	if r.activeFolderKey == key {
		r.folderMu.Unlock()
		return
	}
	target, ok := r.inactiveDirs[key]
	r.folderMu.Unlock()
	if !ok {
		return
	}
	err := os.Remove(target)
	if err == nil || errors.Is(err, os.ErrNotExist) {
		r.folderMu.Lock()
		delete(r.inactiveDirs, key)
		r.folderMu.Unlock()
		if err == nil {
			r.logf("debug", "removed empty folder: %s", target)
		}
	}
}

func (r *Recorder) pruneInactiveDirs() {
	r.folderMu.Lock()
	dirs := make([]string, 0, len(r.inactiveDirs))
	for key, dir := range r.inactiveDirs {
		if key == r.activeFolderKey {
			continue
		}
		dirs = append(dirs, dir)
	}
	r.folderMu.Unlock()
	for _, dir := range dirs {
		r.tryRemoveInactiveDir(dir)
	}
}

type liveBatch struct {
	liveID       int64
	channelName  string
	liveTitle    string
	rendition    string
	remoteFolder string
	splitDir     string
	files        []string
	seen         map[string]struct{}
}

func (b *liveBatch) addFiles(paths []string) {
	if b == nil || len(paths) == 0 {
		return
	}
	if b.seen == nil {
		b.seen = make(map[string]struct{})
	}
	for _, p := range paths {
		clean := filepath.Clean(p)
		if clean == "" || clean == "." {
			continue
		}
		if _, dup := b.seen[clean]; dup {
			continue
		}
		b.seen[clean] = struct{}{}
		b.files = append(b.files, clean)
	}
}

func (r *Recorder) finalizeBatch(ctx context.Context, b *liveBatch) {
	if b == nil {
		return
	}
	if b.splitDir != "" {
		defer r.markSplitDirInactive(b.splitDir)
	}
	if !r.opts.MergeEnabled || len(b.files) == 0 {
		return
	}
	outputs, err := merge.Run(ctx, merge.Group{
		Files:     b.files,
		LiveID:    b.liveID,
		Rendition: b.rendition,
		Title:     b.liveTitle,
	}, merge.Options{
		FFmpegPath:   r.opts.FFmpegPath,
		FFprobePath:  r.opts.FFprobePath,
		OutputDir:    r.opts.OutputDir,
		Format:       r.opts.MergeFormat,
		DeleteSource: r.opts.MergeDeleteSource,
		OnEvent: func(ev report.Event) {
			ev.ChannelID = r.opts.ChannelID
			r.reporter.Write(ev)
		},
		OnLog: func(level, msg string) {
			r.logf(level, "%s", msg)
		},
	})
	if err != nil {
		r.logf("warn", "post-recording merge finished with error: %v", err)
	}
	if r.uploader != nil {
		for _, out := range outputs {
			r.enqueueUploadedFile(out.Path, out.SidecarPath, b.remoteFolder, b.liveID, b.rendition, out.Bytes)
		}
	}
}

func (r *Recorder) enqueueUploadedFile(localPath, sidecarPath, remoteFolder string, liveID int64, rendition string, size int64) {
	if r.uploader == nil {
		return
	}
	r.uploader.Enqueue(rclone.Task{
		LocalPath:    localPath,
		RemoteFolder: remoteFolder,
		RemoteName:   filepath.Base(localPath),
		LiveID:       liveID,
		Rendition:    rendition,
		Bytes:        size,
	})
	if sidecarPath != "" {
		var scSize int64
		if scst, scerr := os.Stat(sidecarPath); scerr == nil {
			scSize = scst.Size()
		}
		if scSize > 0 {
			r.uploader.Enqueue(rclone.Task{
				LocalPath:    sidecarPath,
				RemoteFolder: remoteFolder,
				RemoteName:   filepath.Base(sidecarPath),
				LiveID:       liveID,
				Rendition:    rendition,
				Bytes:        scSize,
			})
		}
	}
}

// Run monitors the target channel and records broadcasts until ctx is cancelled (or --once / --duration finishes).
func (r *Recorder) Run(ctx context.Context) error {
	return r.RunWithPostContext(ctx, context.Background())
}

// RunWithPostContext runs recording under ctx while executing post-recording merge/normalization
// under postCtx so a first Ctrl+C stops recording and a second Ctrl+C aborts post-processing.
func (r *Recorder) RunWithPostContext(ctx, postCtx context.Context) error {
	if postCtx == nil {
		postCtx = context.Background()
	}
	if r.opts.Duration > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, r.opts.Duration)
		defer cancel()
	}

	var (
		currentLiveID int64
		endedLiveID   int64
		resume        *continuity.ResumeState
		lookbackUsed  bool
		failures      int
		bufDir           string
		bufLiveID        int64
		broadcastFolders = make(map[int64]string)
		activeBatch      *liveBatch
	)
	defer func() {
		if activeBatch != nil {
			r.finalizeBatch(postCtx, activeBatch)
			activeBatch = nil
		}
		if bufDir != "" {
			_ = os.RemoveAll(bufDir)
		}
	}()

	for ctx.Err() == nil {
		detail, err := r.api.GetLiveDetail(ctx, r.opts.ChannelID)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			r.logf("error", "failed to fetch live info: %v", err)
			if r.opts.Once {
				return err
			}
			sleepCtx(ctx, r.opts.PollInterval)
			continue
		}
		if detail == nil || detail.Status != chzzk.StatusOpen {
			if detail != nil && detail.Status == chzzk.StatusBlock {
				r.logf("error", "channel %s is blocked", r.opts.ChannelID)
				return errors.New("channel is blocked")
			}
			if activeBatch != nil {
				r.finalizeBatch(postCtx, activeBatch)
				activeBatch = nil
			}
			if bufDir != "" {
				_ = os.RemoveAll(bufDir)
				bufDir = ""
			}
			if r.opts.Once || !r.opts.Wait {
				r.logf("info", "channel %s is not live", r.opts.ChannelID)
				return nil
			}
			r.logf("info", "channel %s is offline; waiting %s...", r.opts.ChannelID, r.opts.PollInterval)
			sleepCtx(ctx, r.opts.PollInterval)
			continue
		}

		if detail.LiveID > 0 && detail.LiveID == endedLiveID {
			if activeBatch != nil {
				r.finalizeBatch(postCtx, activeBatch)
				activeBatch = nil
			}
			if bufDir != "" {
				_ = os.RemoveAll(bufDir)
				bufDir = ""
			}
			if r.opts.Once || !r.opts.Wait {
				return nil
			}
			r.logf("info", "broadcast %d for %s already ended; waiting %s...", detail.LiveID, detail.ChannelName, r.opts.PollInterval)
			sleepCtx(ctx, r.opts.PollInterval)
			continue
		}

		if detail.MembershipBenefitType == chzzk.MembershipMemberOnly && !r.api.HasAuthCookies() {
			r.logf("error", "%s requires membership authentication (set NID_AUT and NID_SES)", detail.ChannelName)
			return errors.New("membership authentication required")
		}
		if len(detail.SourcePaths) == 0 {
			if detail.MembershipBenefitType == chzzk.MembershipMemberOnly {
				r.logf("error", "%s requires valid membership cookies (NID_AUT/NID_SES)", detail.ChannelName)
				return errors.New("membership access denied")
			}
			if detail.Adult {
				r.logf("error", "%s is age-restricted; valid adult-verified cookies (NID_AUT/NID_SES) required", detail.ChannelName)
				return errors.New("adult verification required")
			}
			r.logf("warn", "%s has no playable HLS sources yet", detail.ChannelName)
			if r.opts.Once || !r.opts.Wait {
				return errors.New("no playable HLS sources")
			}
			sleepCtx(ctx, r.opts.PollInterval)
			continue
		}

		// Reset resume/lookback and finalize any previous broadcast batch when switching LiveID.
		if detail.LiveID != currentLiveID {
			if activeBatch != nil {
				r.finalizeBatch(postCtx, activeBatch)
				activeBatch = nil
			}
			currentLiveID = detail.LiveID
			endedLiveID = 0
			resume = nil
			lookbackUsed = false
			failures = 0
		}
		broadcastFolder := broadcastFolders[detail.LiveID]
		if broadcastFolder == "" {
			folderTS := detail.OpenTime
			if folderTS.IsZero() {
				folderTS = time.Now()
			}
			broadcastFolder = FormatRemoteFolder(folderTS, detail.LiveID, detail.ChannelName, r.opts.ChannelID, detail.LiveTitle)
			broadcastFolders[detail.LiveID] = broadcastFolder
		}

		sel, err := r.resolveInitialVariant(ctx, detail, resume)
		if err != nil {
			if ctx.Err() != nil {
				break
			}
			r.logf("warn", "could not resolve stream variant for %s: %v", detail.ChannelName, err)
			if r.opts.Once || !r.opts.Wait {
				return err
			}
			sleepCtx(ctx, reconnectDelay(failures+1))
			failures++
			continue
		}

		if bufDir != "" && bufLiveID != detail.LiveID {
			_ = os.RemoveAll(bufDir)
			bufDir = ""
		}
		if err := os.MkdirAll(r.opts.OutputDir, 0o755); err != nil {
			return fmt.Errorf("create output directory: %w", err)
		}
		if bufDir == "" {
			if td, terr := os.MkdirTemp(r.opts.OutputDir, ".chzzk-buffer-*"); terr == nil {
				bufDir = td
				bufLiveID = detail.LiveID
			} else {
				r.logf("warn", "could not create disk recovery buffer: %v", terr)
			}
		}

		lookback := time.Duration(0)
		if r.opts.Lookback > 0 && !lookbackUsed && resume == nil {
			lookback = r.opts.Lookback
		}

		splitDir := ""
		if r.effectiveSplitSeconds() > 0 {
			splitDir = filepath.Join(r.opts.OutputDir, broadcastFolder)
		}
		if activeBatch == nil {
			activeBatch = &liveBatch{
				liveID:       detail.LiveID,
				channelName:  detail.ChannelName,
				liveTitle:    detail.LiveTitle,
				rendition:    sel.Rendition,
				remoteFolder: broadcastFolder,
				splitDir:     splitDir,
			}
		} else {
			if activeBatch.rendition == "" {
				activeBatch.rendition = sel.Rendition
			}
			if activeBatch.splitDir == "" && splitDir != "" {
				activeBatch.splitDir = splitDir
			}
		}

		res, produced, attemptErr := r.recordAttempt(ctx, detail, sel, resume, lookback, bufDir, broadcastFolder)
		lookbackUsed = true
		activeBatch.addFiles(produced)
		if attemptErr != nil && ctx.Err() == nil {
			r.logf("error", "recording attempt failed: %v", attemptErr)
		}

		if ctx.Err() != nil {
			break
		}
		if (res.Boundary && (res.Ended || res.Reason == "broadcast_ended")) || res.Ended {
			resume = nil
			if detail.LiveID > 0 {
				endedLiveID = detail.LiveID
			}
			r.finalizeBatch(postCtx, activeBatch)
			activeBatch = nil
			if bufDir != "" {
				_ = os.RemoveAll(bufDir)
				bufDir = ""
			}
			r.logf("info", "broadcast ended for %s", detail.ChannelName)
			if r.opts.Once || !r.opts.Wait {
				return nil
			}
			sleepCtx(ctx, r.opts.PollInterval)
			continue
		}
		if res.Boundary {
			if res.Changed || res.Reason == "broadcast_changed" {
				r.finalizeBatch(postCtx, activeBatch)
				activeBatch = nil
				resume = nil
				continue
			}
			if res.Resume != nil && res.Resume.HasFrom {
				resume = res.Resume
				r.logf("info", "reopening recording at %s (%s)", res.Resume.From.Local().Format("15:04:05.000"), res.Reason)
				continue
			}
		}

		if res.BytesWritten > 0 && time.Duration(res.SegmentsWritten)*time.Second >= StableRecordingWindow {
			failures = 0
		}
		failures++
		delay := reconnectDelay(failures)
		if r.opts.Once {
			return attemptErr
		}
		r.logf("info", "reconnecting to %s in %s (attempt %d)...", detail.ChannelName, delay, failures)
		sleepCtx(ctx, delay)
	}
	return nil
}

type resolvedStream struct {
	URL       string
	Mode      string
	CDN       string
	Rendition string
	Variant   hls.Variant
}

func (r *Recorder) resolveInitialVariant(ctx context.Context, detail *chzzk.LiveDetail, resume *continuity.ResumeState) (*resolvedStream, error) {
	wantRendition := ""
	if resume != nil && resume.LiveID == detail.LiveID && resume.Rendition != "" && resume.Rendition != "unknown" {
		wantRendition = resume.Rendition
	}
	for _, sp := range detail.SourcePaths {
		if sp.History {
			continue
		}
		body, err := r.fetchText(ctx, sp.URL)
		if err != nil {
			continue
		}
		pl, err := hls.Parse(body, sp.URL)
		if err != nil {
			continue
		}
		if !pl.IsMaster {
			if len(pl.Media.Segments) == 0 || pl.Media.IFramesOnly {
				continue
			}
			rend := hls.QualityFromURL(sp.URL)
			if rend == "" {
				rend = "source"
			}
			return &resolvedStream{
				URL:       sp.URL,
				Mode:      sp.Mode,
				CDN:       sp.CDN,
				Rendition: rend,
			}, nil
		}
		var chosen hls.Variant
		ok := false
		if wantRendition != "" {
			for _, v := range pl.Master.Variants {
				if hls.MatchesVariant(v, wantRendition) {
					chosen = v
					ok = true
					break
				}
			}
		}
		if !ok {
			chosen, ok = hls.SelectVariant(pl.Master.Variants, r.opts.Quality)
		}
		if !ok {
			continue
		}
		// If this source is an Akamai probe, verify non-Korean segment & media reachability before selecting as initial.
		if sp.Probe {
			mediaBody, merr := r.fetchText(ctx, chosen.URI)
			if merr != nil {
				continue
			}
			mpl, perr := hls.Parse(mediaBody, chosen.URI)
			if perr != nil || mpl.IsMaster || len(mpl.Media.Segments) == 0 {
				continue
			}
			if chzzk.CDNFromURL(mpl.Media.Segments[0].URI) == chzzk.CDNKorean {
				continue
			}
		}
		return &resolvedStream{
			URL:       chosen.URI,
			Mode:      sp.Mode,
			CDN:       sp.CDN,
			Rendition: hls.VariantLabel(chosen),
			Variant:   chosen,
		}, nil
	}
	return nil, errors.New("no valid HLS streams found")
}

func (r *Recorder) fetchText(ctx context.Context, rawURL string) (string, error) {
	reqCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return "", err
	}
	req.Header = chzzk.CommonHeaders()
	resp, err := r.cdnHTTP.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, 4*1024*1024))
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (r *Recorder) recordAttempt(
	ctx context.Context,
	detail *chzzk.LiveDetail,
	sel *resolvedStream,
	resume *continuity.ResumeState,
	lookback time.Duration,
	bufDir string,
	remoteFolder string,
) (continuity.Result, []string, error) {
	channelName := SanitizeFilenameComponent(detail.ChannelName, r.opts.ChannelID)
	liveTitle := SanitizeFilenameComponent(detail.LiveTitle, "untitled")
	startTime := time.Now()
	displayTime := startTime.Format("2006-01-02 15:04:05")
	safeTime := startTime.Format("2006-01-02 15_04_05")
	baseName := fmt.Sprintf("[%s] %s %s", safeTime, channelName, liveTitle)

	splitSeconds := r.effectiveSplitSeconds()
	var (
		tempPath       string
		finalPath      string
		outputPath     string
		segDir         string
		segTemplate    string
		segListPath    string
		reservedPath   string
		titleShortened bool
		producedFiles  []string
		err            error
	)
	if splitSeconds > 0 {
		segDir = filepath.Join(r.opts.OutputDir, remoteFolder)
		if err := os.MkdirAll(segDir, 0o755); err != nil {
			return continuity.Result{}, nil, fmt.Errorf("create segment directory: %w", err)
		}
		r.setActiveSplitDir(segDir)
		outputPath, segTemplate, titleShortened, err = ReserveSegmentTemplate(segDir, baseName, r.opts.Format)
		if err != nil {
			return continuity.Result{}, nil, err
		}
		reservedPath = filepath.Join(segDir, segmentFilename(segTemplate, 1))
		if r.uploader != nil && !r.opts.MergeEnabled {
			tf, terr := os.CreateTemp("", "chzzk-seglist-*.csv")
			if terr == nil {
				segListPath = tf.Name()
				_ = tf.Close()
				defer func() { _ = os.Remove(segListPath) }()
			} else {
				r.logf("warn", "could not create segment list temp file (will enqueue on attempt end): %v", terr)
			}
		}
	} else {
		tempPath, finalPath, titleShortened, err = ReserveRecordingPaths(r.opts.OutputDir, baseName, r.opts.Format)
		if err != nil {
			return continuity.Result{}, nil, err
		}
		outputPath = tempPath
		reservedPath = tempPath
	}

	defer func() {
		if reservedPath != "" {
			if st, serr := os.Stat(reservedPath); serr == nil && st.Size() == 0 {
				_ = os.Remove(reservedPath)
			}
		}
	}()

	args := buildFFmpegArgs(r.opts.Format, outputPath, splitSeconds, segListPath)
	cmd := exec.Command(r.opts.FFmpegPath, args...)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return continuity.Result{}, nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		_ = stdin.Close()
		return continuity.Result{}, nil, err
	}
	if err := cmd.Start(); err != nil {
		_ = stdin.Close()
		return continuity.Result{}, nil, fmt.Errorf("start ffmpeg: %w", err)
	}

	outputLabel := filepath.Base(outputPath)
	if segDir != "" {
		outputLabel = filepath.Join(remoteFolder, outputLabel)
	}
	r.logf("info", "recording %s [%s] (%s/%s) -> %s", detail.ChannelName, sel.Rendition, sel.CDN, sel.Mode, outputLabel)
	if detail.LiveTitle != "" {
		r.logf("info", "title: %s", detail.LiveTitle)
	}
	if sel.Variant.Width > 0 && sel.Variant.Height > 0 {
		r.logf("info", "stream: %dx%d @ %.2ffps (%d bps)", sel.Variant.Width, sel.Variant.Height, sel.Variant.FrameRate, sel.Variant.Bandwidth)
	}

	r.progMu.Lock()
	r.lastProg = Progress{
		ChannelName: detail.ChannelName,
		Rendition:   sel.Rendition,
		CDN:         sel.CDN,
		Mode:        sel.Mode,
		StartTime:   displayTime,
	}
	r.progMu.Unlock()

	segSizes := newSegmentSizeTracker()
	var (
		enqueuedMu  sync.Mutex
		enqueued    = make(map[string]struct{})
		savedCount  int
		segWatchWG  sync.WaitGroup
		segWatchCtx context.Context
		segWatchEnd context.CancelFunc
	)
	processCompletedSegment := func(path string) {
		clean := filepath.Clean(path)
		enqueuedMu.Lock()
		if _, done := enqueued[clean]; done {
			enqueuedMu.Unlock()
			return
		}
		st, serr := os.Stat(clean)
		if serr != nil {
			enqueuedMu.Unlock()
			return
		}
		if st.Size() == 0 {
			_ = os.Remove(clean)
			enqueuedMu.Unlock()
			return
		}
		enqueued[clean] = struct{}{}
		savedCount++
		producedFiles = append(producedFiles, clean)
		enqueuedMu.Unlock()

		segSizes.Record(clean, st.Size())
		var sidecarPath string
		if titleShortened && detail.LiveTitle != "" {
			sp, serr := SaveOriginalTitlePath(clean, detail.LiveTitle)
			if serr != nil {
				r.logf("warn", "failed to save title sidecar: %v", serr)
			} else {
				sidecarPath = sp
			}
		}
		r.logf("info", "saved segment: %s", clean)
		if r.uploader != nil && !r.opts.MergeEnabled {
			r.enqueueUploadedFile(clean, sidecarPath, remoteFolder, detail.LiveID, sel.Rendition, st.Size())
		}
	}

	var lastSegListErr string
	readSegList := func() []string {
		files, rerr := parseSegmentListFiles(segListPath, segDir)
		if rerr != nil {
			msg := strings.ReplaceAll(chzzk.Redact(rerr.Error()), segListPath, "[segment-list]")
			if msg != lastSegListErr {
				lastSegListErr = msg
				r.logf("warn", "failed to read segment list: %s", msg)
			}
			return nil
		}
		lastSegListErr = ""
		return files
	}

	if segListPath != "" && r.uploader != nil && !r.opts.MergeEnabled {
		segWatchCtx, segWatchEnd = context.WithCancel(context.Background())
		segWatchWG.Add(1)
		go func() {
			defer segWatchWG.Done()
			ticker := time.NewTicker(500 * time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-segWatchCtx.Done():
					return
				case <-ticker.C:
					for _, f := range readSegList() {
						processCompletedSegment(f)
					}
				}
			}
		}()
	}

	var (
		stderrWG   sync.WaitGroup
		ffDiagMu   sync.Mutex
		ffDiagLine []string
	)
	recordFFDiag := func(line string) {
		ffDiagMu.Lock()
		ffDiagLine = append(ffDiagLine, line)
		if len(ffDiagLine) > 20 {
			ffDiagLine = ffDiagLine[len(ffDiagLine)-20:]
		}
		ffDiagMu.Unlock()
	}
	stderrWG.Add(1)
	go func() {
		defer stderrWG.Done()
		progressDir := r.opts.OutputDir
		if segDir != "" {
			progressDir = segDir
		}
		r.readFFmpegProgress(stderr, tempPath, progressDir, segTemplate, segSizes, recordFFDiag)
	}()

	paths := make([]continuity.SourcePath, len(detail.SourcePaths))
	for i, sp := range detail.SourcePaths {
		paths[i] = continuity.SourcePath{
			URL:     sp.URL,
			History: sp.History,
			Mode:    sp.Mode,
			CDN:     sp.CDN,
			Probe:   sp.Probe,
		}
	}

	eng := continuity.NewEngine(continuity.Config{
		LiveID:            detail.LiveID,
		Rendition:         sel.Rendition,
		InitialURL:        sel.URL,
		InitialMode:       sel.Mode,
		InitialCDN:        sel.CDN,
		Paths:             paths,
		TimeMachineActive: detail.TimeMachineActive,
		Lookback:          lookback,
		Resume:            resume,
		Threads:           r.opts.Threads,
		Proxy:             r.proxyCfg,
		BufferDir:         bufDir,
		Provider: func(pctx context.Context) (*continuity.Snapshot, error) {
			d, derr := r.api.GetLiveDetail(pctx, r.opts.ChannelID)
			if derr != nil {
				return nil, derr
			}
			if d == nil || d.Status != chzzk.StatusOpen {
				return nil, nil
			}
			spList := make([]continuity.SourcePath, len(d.SourcePaths))
			for i, sp := range d.SourcePaths {
				spList[i] = continuity.SourcePath{
					URL:     sp.URL,
					History: sp.History,
					Mode:    sp.Mode,
					CDN:     sp.CDN,
					Probe:   sp.Probe,
				}
			}
			return &continuity.Snapshot{
				LiveID:            d.LiveID,
				Paths:             spList,
				TimeMachineActive: d.TimeMachineActive,
			}, nil
		},
		OnEvent: func(ev report.Event) {
			ev.ChannelID = r.opts.ChannelID
			r.reporter.Write(ev)
			switch ev.Kind {
			case "start":
				if ev.RequestedSeconds != nil && *ev.RequestedSeconds > 0 && ev.AvailableSeconds != nil {
					r.logf("info", "lookback started with %.0fs available", *ev.AvailableSeconds)
				}
			case "source":
				if ev.State == "selected" {
					r.logf("info", "active source: %s (%s)", ev.CDN, ev.Mode)
				}
			case "recovery_started":
				r.logf("warn", "stream stall detected; starting recovery (at %s)", ev.At)
			}
		},
		OnLog: func(level, msg string) {
			r.logf(level, "%s", msg)
		},
	}, stdin)

	res := eng.Run(ctx)
	// Signal EOF so ffmpeg flushes container headers/trailers cleanly.
	_ = stdin.Close()

	waitCh := make(chan error, 1)
	go func() {
		waitCh <- cmd.Wait()
	}()
	var ffErr error
	select {
	case ffErr = <-waitCh:
	case <-time.After(FFmpegFinalizeTimeout):
		r.logf("warn", "ffmpeg finalize timed out; terminating")
		_ = cmd.Process.Kill()
		ffErr = <-waitCh
	}
	stderrWG.Wait()
	if segWatchEnd != nil {
		segWatchEnd()
		segWatchWG.Wait()
	}

	if !r.opts.Quiet {
		r.logMu.Lock()
		if r.progressActive {
			fmt.Fprintln(r.out)
			r.progressActive = false
		}
		r.logMu.Unlock()
	}

	if splitSeconds > 0 && segTemplate != "" {
		if segListPath != "" {
			for _, f := range readSegList() {
				processCompletedSegment(f)
			}
		}
		for _, f := range listSegmentFiles(segDir, segTemplate) {
			processCompletedSegment(f)
		}
		enqueuedMu.Lock()
		totalSaved := savedCount
		enqueuedMu.Unlock()
		if ffErr != nil {
			ffDiagMu.Lock()
			diag := strings.Join(ffDiagLine, " | ")
			ffDiagMu.Unlock()
			if diag != "" {
				r.logf("warn", "ffmpeg exited with error (%v: %s)", ffErr, diag)
			} else {
				r.logf("warn", "ffmpeg exited with error (%v)", ffErr)
			}
		}
		if totalSaved == 0 {
			r.logf("warn", "no non-empty segments recorded")
		}
	} else if tempPath != "" {
		st, serr := os.Stat(tempPath)
		if serr == nil {
			if st.Size() == 0 {
				_ = os.Remove(tempPath)
				r.logf("warn", "empty recording discarded")
			} else if ffErr != nil {
				ffDiagMu.Lock()
				diag := strings.Join(ffDiagLine, " | ")
				ffDiagMu.Unlock()
				if diag != "" {
					r.logf("warn", "ffmpeg exited with error (%v: %s); incomplete file kept at %s", ffErr, diag, tempPath)
				} else {
					r.logf("warn", "ffmpeg exited with error (%v); incomplete file kept at %s", ffErr, tempPath)
				}
				if titleShortened && detail.LiveTitle != "" {
					_ = SaveOriginalTitle(tempPath, detail.LiveTitle)
				}
				if r.opts.MergeEnabled {
					producedFiles = append(producedFiles, filepath.Clean(tempPath))
				}
			} else {
				dest, uerr := UniquePath(finalPath)
				if uerr != nil {
					dest = finalPath
				}
				if rerr := os.Rename(tempPath, dest); rerr != nil {
					r.logf("warn", "failed to rename %s -> %s: %v", tempPath, dest, rerr)
				} else {
					r.logf("info", "saved: %s (%s)", dest, formatBytes(st.Size()))
					producedFiles = append(producedFiles, filepath.Clean(dest))
					var sidecarPath string
					if titleShortened && detail.LiveTitle != "" {
						if sp, serr := SaveOriginalTitlePath(dest, detail.LiveTitle); serr != nil {
							r.logf("warn", "failed to save title sidecar: %v", serr)
						} else {
							sidecarPath = sp
						}
					}
					if r.uploader != nil && !r.opts.MergeEnabled {
						r.enqueueUploadedFile(dest, sidecarPath, remoteFolder, detail.LiveID, sel.Rendition, st.Size())
					}
				}
			}
		}
	}

	return res, producedFiles, ffErr
}

// BuildFFmpegArgs constructs the FFmpeg command line matching Chzzk-Rekoda's container options.
func BuildFFmpegArgs(format, outputPath string, splitSeconds int) []string {
	return buildFFmpegArgs(format, outputPath, splitSeconds, "")
}

func buildFFmpegArgs(format, outputPath string, splitSeconds int, segListPath string) []string {
	args := []string{
		"-hide_banner",
		"-nostats",
		"-loglevel", "warning",
		"-fflags", "+genpts+discardcorrupt",
		"-i", "pipe:0",
		"-y",
	}

	if format == "webm" {
		args = append(args,
			"-c:v", "libvpx-vp9",
			"-deadline", "realtime",
			"-cpu-used", "5",
			"-b:v", "0",
			"-crf", "32",
			"-c:a", "libopus",
			"-b:a", "128k",
		)
	} else {
		args = append(args,
			"-c", "copy",
			"-map_metadata", "0",
		)
	}

	args = append(args, "-progress", "pipe:2")
	if format == "ts" || format == "mkv" {
		args = append(args, "-copy_unknown")
	}

	if splitSeconds > 0 {
		segFmt := map[string]string{
			"ts":   "mpegts",
			"mkv":  "matroska",
			"webm": "webm",
		}[format]
		args = append(args,
			"-f", "segment",
			"-segment_time", strconv.Itoa(splitSeconds),
			"-segment_start_number", "1",
			"-reset_timestamps", "1",
			"-segment_format", segFmt,
		)
		if format == "ts" {
			args = append(args, "-segment_format_options", "mpegts_flags=resend_headers:mpegts_copyts=0")
		}
		if segListPath != "" {
			args = append(args,
				"-segment_list", segListPath,
				"-segment_list_type", "csv",
			)
		}
		args = append(args, EscapeFFmpegSegmentPath(outputPath))
		return args
	}

	switch format {
	case "ts":
		args = append(args,
			"-f", "mpegts",
			"-mpegts_flags", "resend_headers",
			"-mpegts_copyts", "0",
			"-avoid_negative_ts", "make_zero",
			"-muxpreload", "0",
			"-muxdelay", "0",
			"-avioflags", "direct",
			outputPath,
		)
	case "mkv":
		args = append(args, "-f", "matroska", outputPath)
	case "webm":
		args = append(args, "-f", "webm", outputPath)
	}
	return args
}

type segmentSizeTracker struct {
	mu    sync.Mutex
	sizes map[string]int64
	total int64
}

func newSegmentSizeTracker() *segmentSizeTracker {
	return &segmentSizeTracker{sizes: make(map[string]int64)}
}

func (s *segmentSizeTracker) Record(path string, size int64) {
	if s == nil || size <= 0 {
		return
	}
	clean := filepath.Clean(path)
	s.mu.Lock()
	if prev := s.sizes[clean]; size > prev {
		s.sizes[clean] = size
		s.total += size - prev
	}
	s.mu.Unlock()
}

func (s *segmentSizeTracker) Total() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.total
}

func readSegmentListFiles(listPath, outDir string) []string {
	paths, _ := parseSegmentListFiles(listPath, outDir)
	return paths
}

func parseSegmentListFiles(listPath, outDir string) ([]string, error) {
	data, err := os.ReadFile(listPath)
	if err != nil {
		return nil, err
	}
	if len(data) == 0 {
		return nil, nil
	}
	// Only parse newline-terminated records so partially written trailing lines are skipped.
	lastNL := strings.LastIndexByte(string(data), '\n')
	if lastNL < 0 {
		return nil, nil
	}
	r := csv.NewReader(strings.NewReader(string(data[:lastNL+1])))
	r.FieldsPerRecord = -1
	rows, err := r.ReadAll()
	if err != nil {
		return nil, err
	}
	paths := make([]string, 0, len(rows))
	for _, row := range rows {
		if len(row) == 0 {
			continue
		}
		name := strings.TrimSpace(row[0])
		if name == "" {
			continue
		}
		if filepath.IsAbs(name) {
			paths = append(paths, filepath.Clean(name))
		} else {
			paths = append(paths, filepath.Clean(filepath.Join(outDir, name)))
		}
	}
	return paths, nil
}

func (r *Recorder) readFFmpegProgress(rd io.Reader, tempPath, outDir, segTemplate string, segSizes *segmentSizeTracker, onDiag func(string)) {
	scanner := bufio.NewScanner(rd)
	scanner.Buffer(make([]byte, 0, 64*1024), 512*1024)
	kv := make(map[string]string)
	var (
		prevSize int64
		prevTime time.Time
		samples  []float64
	)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			if onDiag != nil {
				onDiag(line)
			}
			r.logf("debug", "ffmpeg: %s", line)
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if k != "total_size" && k != "out_time" && k != "progress" {
			continue
		}
		kv[k] = v
		if k != "progress" {
			continue
		}
		var totalSize int64
		if segTemplate != "" {
			for _, f := range listSegmentFiles(outDir, segTemplate) {
				if st, err := os.Stat(f); err == nil {
					segSizes.Record(f, st.Size())
				}
			}
			totalSize = segSizes.Total()
		} else if n, err := strconv.ParseInt(kv["total_size"], 10, 64); err == nil && n >= 0 {
			totalSize = n
		} else if tempPath != "" {
			if st, err := os.Stat(tempPath); err == nil {
				totalSize = st.Size()
			}
		}
		outTimeStr := kv["out_time"]
		outSec := parseOutTime(outTimeStr)
		bitrateStr := "N/A"
		if outSec > 0 {
			bitrateStr = fmt.Sprintf("%.2f kbps", (float64(totalSize)*8)/outSec/1000.0)
		}
		now := time.Now()
		speedStr := "N/A"
		if !prevTime.IsZero() {
			dt := now.Sub(prevTime).Seconds()
			if dt > 0 {
				diff := totalSize - prevSize
				if diff < 0 {
					diff = 0
				}
				samples = append(samples, float64(diff)/dt)
				if len(samples) > 5 {
					samples = samples[len(samples)-5:]
				}
				var sum float64
				for _, s := range samples {
					sum += s
				}
				speedStr = formatBytes(int64(sum/float64(len(samples)))) + "/s"
			}
		}
		prevSize = totalSize
		prevTime = now

		if !r.opts.Quiet {
			r.logMu.Lock()
			fmt.Fprintf(r.out, "\r[REC] time=%s  size=%s  bitrate=%s  speed=%s    ", outTimeStr, formatBytes(totalSize), bitrateStr, speedStr)
			r.progressActive = true
			r.logMu.Unlock()
		}
		clear(kv)
	}
}

func parseOutTime(s string) float64 {
	m := outTimePattern.FindStringSubmatch(s)
	if len(m) != 5 {
		return 0
	}
	h, _ := strconv.Atoi(m[1])
	min, _ := strconv.Atoi(m[2])
	sec, _ := strconv.Atoi(m[3])
	frac, _ := strconv.ParseFloat("0."+m[4], 64)
	return float64(h*3600+min*60+sec) + frac
}

func formatBytes(n int64) string {
	if n <= 0 {
		return "0 B"
	}
	units := []string{"B", "KB", "MB", "GB", "TB"}
	val := float64(n)
	i := 0
	for val >= 1024 && i < len(units)-1 {
		val /= 1024
		i++
	}
	return fmt.Sprintf("%.2f %s", val, units[i])
}

func reconnectDelay(failures int) time.Duration {
	if failures < 1 {
		failures = 1
	}
	if failures > 5 {
		failures = 5
	}
	d := ReconnectBaseDelay * time.Duration(1<<(failures-1))
	if d > ReconnectMaxDelay {
		return ReconnectMaxDelay
	}
	return d
}

func sleepCtx(ctx context.Context, d time.Duration) {
	if d <= 0 {
		return
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}
