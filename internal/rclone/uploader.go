package rclone

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/report"
)

const (
	DefaultConcurrency  = 2
	DefaultDrainTimeout = 5 * time.Minute
	RetryBaseDelay      = 5 * time.Second
	RetryMaxDelay       = 2 * time.Minute
	listRemotesTimeout  = 10 * time.Second
	maxDiagnosticLen    = 240
)

// Runner executes an rclone command and returns combined output.
type Runner func(ctx context.Context, path string, args []string) ([]byte, error)

// Config configures an rclone Uploader.
type Config struct {
	Dest          string
	RclonePath    string
	ConfigPath    string
	ExtraArgs     string
	ExtraArgsList []string // When non-empty, passed verbatim without shell/ParseArgs splitting.
	Concurrency   int
	DrainTimeout time.Duration // 0 means unlimited wait during Drain; negative uses DefaultDrainTimeout.
	RetryBase    time.Duration
	RetryMax     time.Duration
	OnEvent      func(report.Event)
	OnLog        func(level, msg string)
	OnUploaded   func(localPath string)
	Runner       Runner
	SkipProbe    bool // skip listremotes check (tests only)
}

// Task describes a finalized local file queued for rclone moveto.
type Task struct {
	LocalPath    string
	RemoteFolder string
	RemoteName   string
	LiveID       int64
	Rendition    string
	Bytes        int64
	Attempts     int
	NextAttempt  time.Time
}

// Uploader asynchronously moves finalized recording files to an rclone remote with infinite retry while recording.
type Uploader struct {
	dest         string
	remotePrefix string
	remoteBase   string
	rclonePath   string
	configPath   string
	extraArgs    []string
	concurrency  int
	drainTimeout time.Duration
	retryBase    time.Duration
	retryMax     time.Duration
	onEvent      func(report.Event)
	onLog        func(level, msg string)
	onUploaded   func(localPath string)
	runner       Runner

	baseCtx    context.Context
	baseCancel context.CancelFunc

	mu          sync.Mutex
	seen        map[string]struct{}
	pending     []*Task
	inFlight    int
	draining    bool
	stopClosed  bool
	abandoned   int
	drainOnce   sync.Once
	stopCh      chan struct{}
	workersDone chan struct{}
	notifyCh    chan struct{}
	wg          sync.WaitGroup
}

// New validates rclone configuration and starts background upload workers.
func New(cfg Config) (*Uploader, error) {
	dest := strings.TrimSpace(cfg.Dest)
	remoteName, remoteBase, err := ParseDest(dest)
	if err != nil {
		return nil, err
	}

	var extraArgs []string
	if len(cfg.ExtraArgsList) > 0 {
		extraArgs = slices.Clone(cfg.ExtraArgsList)
	} else {
		extraArgs, err = ParseArgs(cfg.ExtraArgs)
		if err != nil {
			return nil, fmt.Errorf("invalid --rclone-args: %w", err)
		}
	}

	rclonePath := strings.TrimSpace(cfg.RclonePath)
	if rclonePath == "" {
		p, err := exec.LookPath("rclone")
		if err != nil {
			return nil, errors.New("rclone not found in PATH; install rclone or pass --rclone")
		}
		rclonePath = p
	} else {
		p, err := exec.LookPath(rclonePath)
		if err != nil {
			return nil, fmt.Errorf("rclone executable not found (%s): %w", rclonePath, err)
		}
		rclonePath = p
	}

	runner := cfg.Runner
	if runner == nil {
		runner = defaultRunner
	}

	configPath := strings.TrimSpace(cfg.ConfigPath)
	if !cfg.SkipProbe {
		if err := verifyRemoteConfigured(runner, rclonePath, configPath, remoteName); err != nil {
			return nil, err
		}
	}

	concurrency := cfg.Concurrency
	if concurrency <= 0 {
		concurrency = DefaultConcurrency
	}
	drainTimeout := cfg.DrainTimeout
	if drainTimeout < 0 {
		drainTimeout = DefaultDrainTimeout
	}
	retryBase := cfg.RetryBase
	if retryBase <= 0 {
		retryBase = RetryBaseDelay
	}
	retryMax := cfg.RetryMax
	if retryMax <= 0 {
		retryMax = RetryMaxDelay
	}
	if retryMax < retryBase {
		retryMax = retryBase
	}

	baseCtx, baseCancel := context.WithCancel(context.Background())
	u := &Uploader{
		dest:         dest,
		remotePrefix: remoteName + ":",
		remoteBase:   remoteBase,
		rclonePath:   rclonePath,
		configPath:   configPath,
		extraArgs:    extraArgs,
		concurrency:  concurrency,
		drainTimeout: drainTimeout,
		retryBase:    retryBase,
		retryMax:     retryMax,
		onEvent:      cfg.OnEvent,
		onLog:        cfg.OnLog,
		onUploaded:   cfg.OnUploaded,
		runner:       runner,
		baseCtx:      baseCtx,
		baseCancel:   baseCancel,
		seen:         make(map[string]struct{}),
		stopCh:       make(chan struct{}),
		workersDone:  make(chan struct{}),
		notifyCh:     make(chan struct{}, 1),
	}

	u.wg.Add(concurrency)
	for i := 0; i < concurrency; i++ {
		go u.worker()
	}
	go func() {
		u.wg.Wait()
		close(u.workersDone)
	}()

	return u, nil
}

// ParseDest validates remote:path syntax and rejects local Windows drive paths.
func ParseDest(dest string) (remoteName, remoteBase string, err error) {
	dest = strings.TrimSpace(dest)
	if dest == "" {
		return "", "", errors.New("rclone destination is empty")
	}
	colon := strings.IndexByte(dest, ':')
	if colon <= 0 {
		return "", "", fmt.Errorf("invalid rclone destination %q (expected remote:path)", chzzk.Redact(dest))
	}
	name := dest[:colon]
	rest := dest[colon+1:]

	// Reject Windows local drive paths such as C:\dir or D:/dir.
	if len(name) == 1 && isASCIIAlpha(name[0]) && (strings.HasPrefix(rest, `\`) || strings.HasPrefix(rest, `/`)) {
		return "", "", fmt.Errorf("invalid rclone destination %q: looks like a local drive path, expected remote:path", dest)
	}
	if strings.HasPrefix(name, "-") {
		return "", "", fmt.Errorf("invalid rclone remote name %q", name)
	}
	for _, r := range name {
		if r == '/' || r == '\\' || r < 0x20 || r == 0x7f {
			return "", "", fmt.Errorf("invalid rclone remote name %q", name)
		}
	}
	return name, rest, nil
}

// ParseArgs splits a CLI flag string into argv tokens without invoking a shell.
// Single quotes are literal; double quotes support \" and \\ escapes.
func ParseArgs(raw string) ([]string, error) {
	var args []string
	var cur strings.Builder
	inToken := false
	quote := byte(0)

	for i := 0; i < len(raw); i++ {
		ch := raw[i]
		if quote != 0 {
			if quote == '"' && ch == '\\' && i+1 < len(raw) && (raw[i+1] == '"' || raw[i+1] == '\\') {
				cur.WriteByte(raw[i+1])
				i++
				continue
			}
			if ch == quote {
				quote = 0
				continue
			}
			cur.WriteByte(ch)
			continue
		}
		if unicode.IsSpace(rune(ch)) {
			if inToken {
				args = append(args, cur.String())
				cur.Reset()
				inToken = false
			}
			continue
		}
		if ch == '\'' || ch == '"' {
			quote = ch
			inToken = true
			continue
		}
		cur.WriteByte(ch)
		inToken = true
	}
	if quote != 0 {
		return nil, errors.New("unclosed quote")
	}
	if inToken {
		args = append(args, cur.String())
	}
	return args, nil
}

func isASCIIAlpha(b byte) bool {
	return (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z')
}

func verifyRemoteConfigured(runner Runner, rclonePath, configPath, remoteName string) error {
	ctx, cancel := context.WithTimeout(context.Background(), listRemotesTimeout)
	defer cancel()

	args := []string{"listremotes"}
	if configPath != "" {
		args = append(args, "--config", configPath)
	}
	out, err := runner(ctx, rclonePath, args)
	if err != nil {
		return fmt.Errorf("rclone listremotes failed: %s", sanitizeDiag(err, out, "", ""))
	}
	want := remoteName + ":"
	for _, line := range strings.Split(string(out), "\n") {
		if strings.TrimSpace(line) == want {
			return nil
		}
	}
	return fmt.Errorf("rclone remote %q is not configured (run `rclone listremotes` to verify)", remoteName)
}

// JoinRemote appends folder and fileName to the destination base using forward slashes.
func (u *Uploader) JoinRemote(folder, fileName string) string {
	base := u.remoteBase
	if base != "/" {
		base = strings.TrimRight(base, "/")
	}
	var parts []string
	if base != "" {
		parts = append(parts, base)
	}
	if f := strings.Trim(folder, `/\`); f != "" {
		parts = append(parts, f)
	}
	if n := strings.Trim(fileName, `/\`); n != "" {
		parts = append(parts, n)
	}
	if len(parts) == 0 {
		return u.remotePrefix
	}
	if base == "/" {
		return u.remotePrefix + "/" + strings.Join(parts[1:], "/")
	}
	return u.remotePrefix + strings.Join(parts, "/")
}

// Enqueue adds a completed local file to the upload queue.
// Returns false if the path was already queued or Drain has started.
func (u *Uploader) Enqueue(t Task) bool {
	clean := filepath.Clean(t.LocalPath)
	if clean == "" || clean == "." {
		return false
	}
	if t.RemoteName == "" {
		t.RemoteName = filepath.Base(clean)
	}
	t.LocalPath = clean

	u.mu.Lock()
	if u.draining {
		u.mu.Unlock()
		u.logf("warn", "upload queue is draining; leaving file locally: %s", t.RemoteName)
		return false
	}
	if _, exists := u.seen[clean]; exists {
		u.mu.Unlock()
		return false
	}
	u.seen[clean] = struct{}{}
	u.pending = append(u.pending, &t)
	u.mu.Unlock()

	u.notify()
	u.emit(report.Event{
		Kind:      "rclone_upload",
		LiveID:    t.LiveID,
		Rendition: t.Rendition,
		State:     "queued",
		FileName:  t.RemoteName,
		Bytes:     int64Ptr(t.Bytes),
		Attempt:   intPtr(0),
	})
	u.logf("info", "queued upload: %s (%d bytes)", t.RemoteName, t.Bytes)
	return true
}

// PendingCount returns the number of queued and in-flight upload tasks.
func (u *Uploader) PendingCount() int {
	u.mu.Lock()
	defer u.mu.Unlock()
	return len(u.pending) + u.inFlight
}

// Drain stops accepting new tasks and waits for queued uploads to finish until
// ctx is cancelled or DrainTimeout elapses. Any unfinished files remain on disk.
// Returns the number of abandoned (un-uploaded) files.
func (u *Uploader) Drain(ctx context.Context) int {
	if u == nil {
		return 0
	}
	u.drainOnce.Do(func() {
		u.mu.Lock()
		u.draining = true
		waiting := len(u.pending) + u.inFlight
		if waiting == 0 {
			u.closeStopLocked()
		}
		u.mu.Unlock()
		u.notify()

		if waiting > 0 {
			if u.drainTimeout > 0 {
				u.logf("info", "waiting for %d pending rclone upload(s) (timeout %s; press Ctrl+C again to abort)", waiting, u.drainTimeout)
			} else {
				u.logf("info", "waiting for %d pending rclone upload(s) (no timeout; press Ctrl+C again to abort)", waiting)
			}
		}

		waitCtx := ctx
		if waitCtx == nil {
			waitCtx = context.Background()
		}
		var cancel context.CancelFunc
		if u.drainTimeout > 0 {
			waitCtx, cancel = context.WithTimeout(waitCtx, u.drainTimeout)
			defer cancel()
		}

		watchDone := make(chan struct{})
		go func() {
			defer close(watchDone)
			select {
			case <-waitCtx.Done():
				u.baseCancel()
			case <-u.workersDone:
			}
		}()

		<-u.workersDone
		<-watchDone
		u.baseCancel()

		reason := "cancelled"
		if errors.Is(waitCtx.Err(), context.DeadlineExceeded) {
			reason = "timeout"
		}

		u.mu.Lock()
		leftovers := append([]*Task(nil), u.pending...)
		u.pending = nil
		u.mu.Unlock()

		for _, t := range leftovers {
			st, err := os.Stat(t.LocalPath)
			if errors.Is(err, os.ErrNotExist) {
				continue
			}
			size := t.Bytes
			if err == nil {
				size = st.Size()
			}
			u.abandoned++
			u.logf("warn", "upload abandoned (%s); local file kept: %s", reason, t.LocalPath)
			u.emit(report.Event{
				Kind:      "rclone_upload",
				LiveID:    t.LiveID,
				Rendition: t.Rendition,
				State:     "abandoned",
				Category:  reason,
				FileName:  t.RemoteName,
				Bytes:     int64Ptr(size),
				Attempt:   intPtr(t.Attempts),
			})
		}
	})
	return u.abandoned
}

func (u *Uploader) notify() {
	select {
	case u.notifyCh <- struct{}{}:
	default:
	}
}

func (u *Uploader) closeStopLocked() {
	if !u.stopClosed {
		u.stopClosed = true
		close(u.stopCh)
	}
}

func (u *Uploader) worker() {
	defer u.wg.Done()
	for {
		now := time.Now()
		u.mu.Lock()
		if u.baseCtx.Err() != nil {
			u.mu.Unlock()
			return
		}
		idx := -1
		var earliest time.Time
		for i, t := range u.pending {
			if !t.NextAttempt.After(now) {
				idx = i
				break
			}
			if earliest.IsZero() || t.NextAttempt.Before(earliest) {
				earliest = t.NextAttempt
			}
		}
		if idx >= 0 {
			task := u.pending[idx]
			u.pending = slices.Delete(u.pending, idx, idx+1)
			u.inFlight++
			u.mu.Unlock()
			u.runTask(task)
			continue
		}
		if u.draining && len(u.pending) == 0 && u.inFlight == 0 {
			u.closeStopLocked()
			u.mu.Unlock()
			return
		}
		u.mu.Unlock()

		if earliest.IsZero() {
			select {
			case <-u.notifyCh:
			case <-u.stopCh:
				return
			case <-u.baseCtx.Done():
				return
			}
			continue
		}
		waitDur := time.Until(earliest)
		if waitDur < 10*time.Millisecond {
			waitDur = 10 * time.Millisecond
		}
		timer := time.NewTimer(waitDur)
		select {
		case <-timer.C:
		case <-u.notifyCh:
		case <-u.stopCh:
			timer.Stop()
			return
		case <-u.baseCtx.Done():
			timer.Stop()
			return
		}
		timer.Stop()
	}
}

func (u *Uploader) runTask(task *Task) {
	requeue := false
	defer func() {
		u.mu.Lock()
		u.inFlight--
		if requeue {
			u.pending = append(u.pending, task)
		}
		if u.draining && len(u.pending) == 0 && u.inFlight == 0 {
			u.closeStopLocked()
		}
		u.mu.Unlock()
		u.notify()
	}()

	st, err := os.Stat(task.LocalPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			u.logf("warn", "upload skipped; local file no longer exists: %s", task.RemoteName)
			u.emit(report.Event{
				Kind:      "rclone_upload",
				LiveID:    task.LiveID,
				Rendition: task.Rendition,
				State:     "failed",
				Category:  "missing_file",
				FileName:  task.RemoteName,
				Bytes:     int64Ptr(task.Bytes),
				Attempt:   intPtr(task.Attempts),
			})
			return
		}
		task.Attempts++
		delay := u.backoff(task.Attempts)
		task.NextAttempt = time.Now().Add(delay)
		requeue = true
		u.logf("warn", "stat failed before upload (%s, attempt %d): %s; retrying in %s", task.RemoteName, task.Attempts, chzzk.Redact(err.Error()), delay)
		return
	}
	if st.Size() == 0 {
		_ = os.Remove(task.LocalPath)
		u.logf("warn", "empty file discarded before upload: %s", task.RemoteName)
		if u.onUploaded != nil {
			u.onUploaded(task.LocalPath)
		}
		return
	}
	task.Bytes = st.Size()
	task.Attempts++

	remoteTarget := u.JoinRemote(task.RemoteFolder, task.RemoteName)
	args := u.buildMoveToArgs(task.LocalPath, remoteTarget)
	out, rerr := u.runner(u.baseCtx, u.rclonePath, args)
	if rerr == nil {
		u.logf("info", "uploaded and removed: %s (%d bytes, attempt %d)", task.RemoteName, task.Bytes, task.Attempts)
		u.emit(report.Event{
			Kind:      "rclone_upload",
			LiveID:    task.LiveID,
			Rendition: task.Rendition,
			State:     "succeeded",
			FileName:  task.RemoteName,
			Bytes:     int64Ptr(task.Bytes),
			Attempt:   intPtr(task.Attempts),
		})
		if u.onUploaded != nil {
			u.onUploaded(task.LocalPath)
		}
		return
	}

	if u.baseCtx.Err() != nil {
		requeue = true
		return
	}

	delay := u.backoff(task.Attempts)
	task.NextAttempt = time.Now().Add(delay)
	requeue = true

	diag := sanitizeDiag(rerr, out, task.LocalPath, remoteTarget)
	reportReason := "exec_error"
	var exitErr *exec.ExitError
	if errors.As(rerr, &exitErr) {
		reportReason = fmt.Sprintf("exit_code=%d", exitErr.ExitCode())
	}
	u.logf("warn", "upload failed (%s, attempt %d): %s; retrying in %s", task.RemoteName, task.Attempts, diag, delay)
	u.emit(report.Event{
		Kind:      "rclone_upload",
		LiveID:    task.LiveID,
		Rendition: task.Rendition,
		State:     "failed",
		Category:  "rclone_error",
		Reason:    reportReason,
		FileName:  task.RemoteName,
		Bytes:     int64Ptr(task.Bytes),
		Attempt:   intPtr(task.Attempts),
	})
}

func (u *Uploader) buildMoveToArgs(localPath, remoteTarget string) []string {
	args := make([]string, 0, len(u.extraArgs)+6)
	args = append(args, "moveto")
	if u.configPath != "" {
		args = append(args, "--config", u.configPath)
	}
	args = append(args, u.extraArgs...)
	args = append(args, "--", localPath, remoteTarget)
	return args
}

func (u *Uploader) backoff(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	shift := attempt - 1
	if shift > 10 {
		shift = 10
	}
	d := u.retryBase * time.Duration(1<<shift)
	if d <= 0 || d > u.retryMax {
		return u.retryMax
	}
	return d
}

func (u *Uploader) emit(ev report.Event) {
	if u.onEvent != nil {
		u.onEvent(ev)
	}
}

func (u *Uploader) logf(level, format string, args ...any) {
	if u.onLog != nil {
		u.onLog(level, chzzk.Redact(fmt.Sprintf(format, args...)))
	}
}

func defaultRunner(ctx context.Context, path string, args []string) ([]byte, error) {
	return exec.CommandContext(ctx, path, args...).CombinedOutput()
}

func sanitizeDiag(err error, out []byte, localPath, remoteTarget string) string {
	msg := strings.TrimSpace(string(bytes.TrimSpace(out)))
	if msg == "" && err != nil {
		msg = err.Error()
	}
	if localPath != "" {
		msg = strings.ReplaceAll(msg, localPath, "[file]")
	}
	if remoteTarget != "" {
		msg = strings.ReplaceAll(msg, remoteTarget, "[remote]")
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

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	s = s[:maxBytes]
	for len(s) > 0 && !utf8.ValidString(s) {
		s = s[:len(s)-1]
	}
	return s
}

func int64Ptr(v int64) *int64 { return &v }
func intPtr(v int) *int       { return &v }
