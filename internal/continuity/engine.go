package continuity

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"math"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"chzzk-recorder/internal/buffer"
	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/hls"
	"chzzk-recorder/internal/media"
	"chzzk-recorder/internal/report"
)

type partKey struct {
	num      uint64
	uri      string
	hasBR    bool
	brOffset int64
	brLen    int64
	mapURI   string
}

type partFuture struct {
	done chan struct{}
	data []byte
	err  error
}

type queuedItem struct {
	seg    LocatedSegment
	done   chan struct{}
	result *Download
	err    error
}

// Engine runs one ordered HLS/LL-HLS streaming session, writing validated bytes to out.
type Engine struct {
	cfg    Config
	source *sourceState
	out    io.Writer

	bufMu        sync.RWMutex
	mediaBuffer  *buffer.MediaBuffer
	bufWritable  bool
	bufWarned    bool

	partsMu   sync.Mutex
	parts     map[partKey]*partFuture
	partOrder []partKey
	partSem   chan struct{}

	captureMu      sync.Mutex
	captureStarted bool
	captureFrom    time.Time
	capturePending map[string]struct{}

	refreshMu   sync.Mutex
	refreshDone chan struct{}

	standbyMu      sync.Mutex
	standbyRunning bool
	standbyPath    string

	deliveryMu    sync.Mutex
	prev          *LocatedSegment
	initBytes     []byte
	selectedCDN   string
	selectedMode  string
	bytesWritten  int64
	segsWritten   int64
	startDownload *Download
	boundarySet   bool
	boundaryRes   Result
	waitingResume bool

	captureCancel context.CancelFunc
	wg            sync.WaitGroup
}

// NewEngine creates a continuity engine for a single resolved broadcast rendition.
func NewEngine(cfg Config, out io.Writer) *Engine {
	if cfg.Threads <= 0 {
		cfg.Threads = 2
	}
	if cfg.Threads > 10 {
		cfg.Threads = 10
	}
	if cfg.RequestTimeout <= 0 {
		cfg.RequestTimeout = DefaultRequestTimeout
	}
	e := &Engine{
		cfg:            cfg,
		source:         newSourceState(cfg),
		out:            out,
		parts:          make(map[partKey]*partFuture),
		partSem:        make(chan struct{}, 2*cfg.Threads-1),
		capturePending: make(map[string]struct{}),
	}
	if cfg.BufferDir != "" && cfg.BufferDir != "-" {
		mb, err := buffer.New(cfg.BufferDir, cfg.LiveID, cfg.Rendition, buffer.MaxBytes, buffer.MaxSeconds)
		if err != nil {
			e.bufferFailed(true)
		} else {
			e.mediaBuffer = mb
			e.bufWritable = true
			if cfg.Resume != nil && cfg.Resume.HasFrom {
				mb.DiscardBefore(cfg.Resume.From)
			}
		}
	}
	return e
}

func (e *Engine) bufferFailed(disable bool) {
	e.bufMu.Lock()
	if disable {
		e.bufWritable = false
	}
	warn := !e.bufWarned
	e.bufWarned = true
	e.bufMu.Unlock()
	if warn {
		e.source.emit(report.Event{Kind: "buffer_status", State: "unavailable"})
		e.source.logf("warn", "disk recovery buffer unavailable")
	}
}

func (e *Engine) bufferedSegments() []LocatedSegment {
	e.bufMu.RLock()
	mb := e.mediaBuffer
	e.bufMu.RUnlock()
	if mb == nil {
		return nil
	}
	rows := mb.Entries()
	out := make([]LocatedSegment, 0, len(rows))
	for i := range rows {
		row := rows[i]
		at, err := time.Parse(time.RFC3339Nano, row.At)
		if err != nil {
			continue
		}
		m := &Manifest{Mode: row.Mode, CDN: row.CDN, Buffered: true}
		seg := hls.Segment{
			Num:           row.Number,
			Date:          at,
			HasDate:       true,
			Duration:      row.Duration,
			Discontinuity: row.Discontinuity,
		}
		if row.DiscontinuityID != nil {
			seg.DiscontinuityID = *row.DiscontinuityID
			seg.HasDiscID = true
		}
		out = append(out, LocatedSegment{
			Segment:   seg,
			Manifest:  m,
			LiveID:    row.LiveID,
			Rendition: row.Rendition,
			BufferRow: &row,
		})
	}
	return out
}

func (e *Engine) bufferedDownload(target LocatedSegment) *Download {
	e.bufMu.RLock()
	mb := e.mediaBuffer
	e.bufMu.RUnlock()
	if mb == nil || !target.Segment.HasDate {
		return nil
	}
	for _, loc := range e.bufferedSegments() {
		if !matchesSegment(target, loc) || loc.BufferRow == nil {
			continue
		}
		initData, mediaData, err := mb.Load(*loc.BufferRow)
		if err != nil {
			mb.Remove(loc.BufferRow.Key)
			e.bufferFailed(false)
			continue
		}
		if len(initData) > 0 && media.Validate(initData, true) != nil {
			mb.Remove(loc.BufferRow.Key)
			continue
		}
		if media.Validate(mediaData, false) != nil {
			mb.Remove(loc.BufferRow.Key)
			continue
		}
		if len(initData) == 0 && len(mediaData) > 0 && mediaData[0] != 0x47 {
			mb.Remove(loc.BufferRow.Key)
			continue
		}
		return &Download{
			Located:   loc,
			Init:      initData,
			Media:     mediaData,
			Mode:      loc.BufferRow.Mode,
			BufferRow: loc.BufferRow,
		}
	}
	return nil
}

func (e *Engine) preserve(dl *Download) *Download {
	e.bufMu.RLock()
	mb := e.mediaBuffer
	writable := e.bufWritable
	e.bufMu.RUnlock()
	if dl == nil || dl.BufferRow != nil || mb == nil || !writable || !dl.Located.Segment.HasDate {
		return dl
	}
	var discID *int
	if dl.Located.Segment.HasDiscID {
		v := dl.Located.Segment.DiscontinuityID
		discID = &v
	}
	row, err := mb.Store(
		dl.Located.Segment.Date,
		dl.Located.Segment.Duration,
		dl.Located.Segment.Num,
		dl.Located.Segment.Discontinuity,
		discID,
		dl.Located.Manifest.CDN,
		dl.Mode,
		dl.Init,
		dl.Media,
	)
	if err != nil {
		var fe *buffer.FullError
		if !errors.As(err, &fe) {
			e.bufferFailed(true)
		}
		return dl
	}
	dl.BufferRow = &row
	return dl
}

// Run executes the worker and writer loops until broadcast end, boundary, or context cancellation.
func (e *Engine) Run(ctx context.Context) Result {
	runCtx, cancel := context.WithCancel(ctx)
	defer func() {
		cancel()
		e.captureMu.Lock()
		if e.captureCancel != nil {
			e.captureCancel()
		}
		e.captureMu.Unlock()
		e.wg.Wait()
	}()

	queueCap := max(4, e.cfg.Threads*2)
	queueCh := make(chan *queuedItem, queueCap)
	fetchCh := make(chan *queuedItem, queueCap)
	workerDone := make(chan struct{})
	var terminalMu sync.Mutex
	var terminalKind, terminalReason string
	setTerminal := func(kind, reason string) {
		terminalMu.Lock()
		if terminalKind == "" {
			terminalKind = kind
			terminalReason = reason
		}
		terminalMu.Unlock()
	}

	e.prepareStandby(runCtx)

	// Fixed-size FIFO fetch worker pool caps active primary segment downloads at cfg.Threads
	// and avoids starting per-segment hedge timers while items sit queued.
	for range e.cfg.Threads {
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			for {
				select {
				case <-runCtx.Done():
					return
				case item, ok := <-fetchCh:
					if !ok {
						return
					}
					dl, err := e.fetchWithBuffer(runCtx, item.seg)
					item.result = dl
					item.err = err
					close(item.done)
				}
			}
		}()
	}

	// Worker goroutine: polls playlist and queues ordered segments for fetching/delivery.
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer close(workerDone)
		defer close(queueCh)
		defer close(fetchCh)
		e.workerLoop(runCtx, queueCh, fetchCh, setTerminal)
	}()

	// Writer loop (runs on caller goroutine).
	for item := range queueCh {
		if runCtx.Err() != nil {
			break
		}
		if e.hasBoundary() {
			break
		}
		waitedAt := time.Now()
		hedgeDelay := e.hedgeDelayFor(item.seg)
		announced := false
		var dl *Download
		var fetchErr error
	waitItem:
		for {
			select {
			case <-item.done:
				dl, fetchErr = item.result, item.err
				break waitItem
			case <-runCtx.Done():
				break waitItem
			case <-time.After(200 * time.Millisecond):
				if !announced && time.Since(waitedAt) >= hedgeDelay {
					e.source.emit(report.Event{
						Kind: "recovery_started",
						At:   tsPtr(item.seg.Segment.Date, item.seg.Segment.HasDate),
					})
					e.source.setRecovering(true)
					if !e.isLookbackLagging(item.seg) {
						e.startCapture(runCtx, item.seg.Segment.Date)
					}
					announced = true
				}
			}
		}
		if runCtx.Err() != nil {
			break
		}
		if fetchErr != nil {
			switch {
			case errors.Is(fetchErr, ErrBroadcastEnded):
				e.failBoundary(cancel, e.getPrev(), &item.seg, "broadcast_ended")
			case errors.Is(fetchErr, ErrBroadcastChanged):
				e.emitBoundary(cancel, nil, "broadcast_changed", time.Time{}, false)
			default:
				e.failBoundary(cancel, e.getPrev(), &item.seg, "segment_unavailable")
			}
			break
		}
		if dl == nil {
			e.failBoundary(cancel, e.getPrev(), &item.seg, "segment_unavailable")
			break
		}
		if !e.writeSegment(runCtx, cancel, item.seg, dl) {
			break
		}
	}

	<-workerDone
	terminalMu.Lock()
	tk, tr := terminalKind, terminalReason
	terminalMu.Unlock()
	if !e.hasBoundary() && tk != "" && runCtx.Err() == nil {
		if tk == "gap" {
			e.failBoundary(cancel, e.getPrev(), nil, tr)
		} else {
			e.emitBoundary(cancel, nil, tr, time.Time{}, false)
		}
	}

	e.deliveryMu.Lock()
	res := e.boundaryRes
	res.BytesWritten = e.bytesWritten
	res.SegmentsWritten = e.segsWritten
	res.SelectedRendition = e.cfg.Rendition
	res.SelectedCDN = e.selectedCDN
	res.SelectedMode = e.selectedMode
	res.Ended = e.source.isEnded() || res.Reason == "broadcast_ended"
	res.Changed = e.source.isChanged()
	e.deliveryMu.Unlock()
	return res
}

func (e *Engine) hasBoundary() bool {
	e.deliveryMu.Lock()
	defer e.deliveryMu.Unlock()
	return e.boundarySet
}

func (e *Engine) getPrev() *LocatedSegment {
	e.deliveryMu.Lock()
	defer e.deliveryMu.Unlock()
	if e.prev == nil {
		return nil
	}
	cp := *e.prev
	return &cp
}

func (e *Engine) workerLoop(ctx context.Context, queueCh, fetchCh chan<- *queuedItem, setTerminal func(kind, reason string)) {
	var (
		last     *LocatedSegment
		hasStart bool
	)
	for ctx.Err() == nil && !e.hasBoundary() {
		if e.source.isEnded() {
			setTerminal("boundary", "broadcast_ended")
			return
		}
		if e.source.isChanged() {
			setTerminal("boundary", "broadcast_changed")
			return
		}
		if !hasStart {
			if err := e.source.discover(ctx, false); err != nil {
				if errors.Is(err, ErrBroadcastEnded) {
					setTerminal("boundary", "broadcast_ended")
					return
				}
				if errors.Is(err, ErrBroadcastChanged) {
					setTerminal("boundary", "broadcast_changed")
					return
				}
			}
		}
		if e.source.shouldRefresh(APIRefreshInterval) {
			_ = e.source.discover(ctx, false)
			e.prepareStandby(ctx)
		}

		// Re-queue buffered segments beyond last.
		if last != nil {
			lastEnd, lastOK := last.End()
			for _, saved := range e.bufferedSegments() {
				if lastOK && saved.Segment.HasDate && !saved.Segment.Date.Before(lastEnd.Add(-TimeTolerance)) {
					if !e.enqueue(ctx, queueCh, fetchCh, saved) {
						return
					}
					cp := saved
					last = &cp
					lastEnd, lastOK = last.End()
				}
			}
		}

		manifest := e.source.getPrimary()
		e.captureMu.Lock()
		capturing := e.captureStarted
		e.captureMu.Unlock()

		pl, actual, err := e.source.loadPlaylist(ctx, manifest, capturing, hasStart && !capturing, true)
		if err != nil {
			if errors.Is(err, ErrBroadcastEnded) {
				setTerminal("boundary", "broadcast_ended")
				return
			}
			if errors.Is(err, ErrBroadcastChanged) {
				setTerminal("boundary", "broadcast_changed")
				return
			}
			if ctx.Err() != nil || e.hasBoundary() {
				return
			}
			limit := e.source.recoveryLimit(e.source.getLastProgress().Add(RecoveryTimeout))
			if !e.isWaitingResume() && time.Now().After(limit) {
				setTerminal("gap", "playlist_unavailable")
				return
			}
			e.source.setRecovering(true)
			e.refreshStalledPlaylist(ctx, last)
			sleepCtx(ctx, time.Second)
			continue
		}
		manifest = actual
		e.source.setPrimary(manifest)
		e.prefetchParts(ctx, manifest, pl)

		segments := make([]LocatedSegment, len(pl.Segments))
		for i, seg := range pl.Segments {
			segments[i] = LocatedSegment{
				Segment:   seg,
				Manifest:  manifest,
				LiveID:    e.cfg.LiveID,
				Rendition: e.cfg.Rendition,
			}
		}

		if !hasStart {
			if e.cfg.Resume != nil && e.cfg.Resume.LiveID == e.cfg.LiveID && e.cfg.Resume.Rendition == e.cfg.Rendition && e.cfg.Resume.HasFrom {
				e.setWaitingResume(true)
				resumed, done := e.resumeSegments(ctx, setTerminal)
				if !done {
					if ctx.Err() != nil || e.hasBoundary() {
						return
					}
					sleepCtx(ctx, time.Second)
					continue
				}
				e.setWaitingResume(false)
				if len(resumed) == 0 {
					return
				}
				segments = resumed
				manifest = e.source.getPrimary()
				if mpl, _ := manifest.getPlaylist(); mpl != nil {
					pl = mpl
				}
			} else if e.cfg.Lookback > 0 && len(segments) > 0 {
				if latestEnd, ok := segments[len(segments)-1].End(); ok {
					cutoff := latestEnd.Add(-e.cfg.Lookback)
					cands, histCount, histErrs, _ := e.source.lookbackCandidates(ctx, e.bufferedSegments())
					hasHistory := false
					var avail []LocatedSegment
					for _, mp := range cands {
						if mp.manifest.Probe && !mp.manifest.Validated {
							continue
						}
						if mp.manifest.History {
							for _, s := range mp.segments {
								if s.Segment.HasDate {
									hasHistory = true
									break
								}
							}
						}
						for _, s := range mp.segments {
							if s.Segment.HasDate && !s.Segment.Date.Before(cutoff) {
								avail = append(avail, s)
							}
						}
					}
					if hasHistory && len(avail) > 0 {
						slices.SortFunc(avail, compareLookbackSegment)
						segments = e.accessibleStart(ctx, avail, pl, manifest)
					} else {
						if !hasHistory {
							if len(histErrs) > 0 {
								e.source.logf("warn", "lookback history unavailable (configured=%d, %s); starting near live edge", histCount, strings.Join(histErrs, ", "))
							} else {
								e.source.logf("warn", "lookback history unavailable (configured=%d); starting near live edge", histCount)
							}
						} else {
							e.source.logf("warn", "no history segments within requested lookback window; starting near live edge")
						}
						segments = liveEdge(segments, 3)
					}
				} else {
					e.source.logf("warn", "live playlist lacks segment timestamps; starting near live edge")
					segments = liveEdge(segments, 3)
				}
			} else if !pl.IsEndlist {
				segments = liveEdge(segments, 3)
			}

			if len(segments) == 0 {
				sleepCtx(ctx, time.Second)
				continue
			}
			var availSec float64
			if end, ok := segments[len(segments)-1].End(); ok && segments[0].Segment.HasDate {
				availSec = math.Round(end.Sub(segments[0].Segment.Date).Seconds()*1000) / 1000
			}
			reqSec := int(e.cfg.Lookback.Seconds())
			e.source.emit(report.Event{
				Kind:              "start",
				At:                tsPtr(segments[0].Segment.Date, segments[0].Segment.HasDate),
				RequestedSeconds:  intPtr(reqSec),
				AvailableSeconds:  floatPtr(availSec),
				TimeMachineActive: e.source.timeMachineActive,
			})
			hasStart = true
		}

		queued := false
		for _, seg := range segments {
			if last != nil {
				lastEnd, lastOK := last.End()
				if lastOK && seg.Segment.HasDate {
					if seg.Segment.Date.Sub(lastEnd) < -TimeTolerance {
						continue
					}
				} else if seg.Manifest.URL == last.Manifest.URL && seg.Segment.Num <= last.Segment.Num {
					continue
				}
			}
			if !e.enqueue(ctx, queueCh, fetchCh, seg) {
				return
			}
			cp := seg
			last = &cp
			queued = true
		}
		if pl.IsEndlist && !manifest.History {
			setTerminal("boundary", "broadcast_ended")
			return
		}
		if !queued && time.Since(e.source.getLastProgress()) >= 5*time.Second {
			limit := e.source.recoveryLimit(e.source.getLastProgress().Add(RecoveryTimeout))
			if time.Now().After(limit) {
				setTerminal("gap", "playlist_stalled")
				return
			}
			e.refreshStalledPlaylist(ctx, last)
		}
		interval := time.Duration(pl.TargetDuration * float64(time.Second))
		if pl.PartTarget > 0 {
			interval = time.Duration(pl.PartTarget * float64(time.Second))
		}
		if interval <= 0 || interval > 2*time.Second {
			interval = 2 * time.Second
		}
		if manifest.Mode == chzzk.ModeLLHLS && pl.CanBlockReload {
			interval = 50 * time.Millisecond
		}
		sleepCtx(ctx, interval)
	}
}

func (e *Engine) enqueue(ctx context.Context, queueCh, fetchCh chan<- *queuedItem, seg LocatedSegment) bool {
	item := &queuedItem{seg: seg, done: make(chan struct{})}
	// Submit to fetchCh first so the writer can never dequeue an item not yet scheduled.
	select {
	case fetchCh <- item:
	case <-ctx.Done():
		return false
	}
	select {
	case queueCh <- item:
		return true
	case <-ctx.Done():
		return false
	}
}

func (e *Engine) isLookbackLagging(seg LocatedSegment) bool {
	if seg.Manifest == nil || !seg.Manifest.History {
		return false
	}
	if seg.Segment.HasDate {
		if primary := e.source.getPrimary(); primary != nil {
			if ppl, _ := primary.getPlaylist(); ppl != nil && len(ppl.Segments) > 0 {
				if latestEnd, ok := ppl.Segments[len(ppl.Segments)-1].End(); ok {
					return latestEnd.Sub(seg.Segment.Date) > lookbackLagThreshold
				}
			}
		}
	}
	return true
}

func (e *Engine) hedgeDelayFor(seg LocatedSegment) time.Duration {
	if e.isLookbackLagging(seg) {
		return LookbackHedgeDelay
	}
	return HedgeDelay
}

func liveEdge(segs []LocatedSegment, n int) []LocatedSegment {
	if len(segs) <= n {
		return segs
	}
	return segs[len(segs)-n:]
}

func (e *Engine) isWaitingResume() bool {
	e.deliveryMu.Lock()
	defer e.deliveryMu.Unlock()
	return e.waitingResume
}

func (e *Engine) setWaitingResume(v bool) {
	e.deliveryMu.Lock()
	defer e.deliveryMu.Unlock()
	e.waitingResume = v
}

func (e *Engine) refreshStalledPlaylist(ctx context.Context, last *LocatedSegment) {
	e.source.mu.RLock()
	since := time.Since(e.source.lastDiscovery)
	e.source.mu.RUnlock()
	if since < RecoveryRefreshInterval {
		return
	}
	e.source.mu.Lock()
	e.source.lastDiscovery = time.Now()
	e.source.mu.Unlock()

	cands := e.resumeCandidates(ctx)
	if last == nil {
		for _, mp := range cands {
			if !mp.manifest.Buffered {
				e.source.setPrimary(mp.manifest)
				return
			}
		}
		return
	}
	lastEnd, lastOK := last.End()
	for _, mp := range cands {
		if mp.manifest.Buffered {
			continue
		}
		for _, loc := range mp.segments {
			ahead := false
			if lastOK && loc.Segment.HasDate {
				ahead = !loc.Segment.Date.Before(lastEnd.Add(-TimeTolerance))
			} else if !lastOK && mp.manifest.URL == last.Manifest.URL && loc.Segment.Num > last.Segment.Num {
				ahead = true
			}
			if ahead && inHistoryWindow(mp.manifest, mp.playlist, loc.Segment) {
				e.source.setPrimary(mp.manifest)
				return
			}
		}
	}
}

func (e *Engine) resumeCandidates(ctx context.Context) []manifestPlaylist {
	type grpRes struct {
		group string
		mps   []manifestPlaylist
	}
	resCh := make(chan grpRes, 2)
	started := time.Now()
	limit := started.Add(HistoryBudget + 5*time.Second)
	buffered := e.bufferedSegments()
	launch := func(group string) {
		go func() {
			mps, _ := e.source.candidates(ctx, true, group, buffered)
			resCh <- grpRes{group: group, mps: mps}
		}()
	}

	launch("korean")
	pending := 1
	akamaiStarted := !e.source.hasAkamai()
	var result []manifestPlaylist
	for ctx.Err() == nil && time.Now().Before(limit) {
		wait := 50 * time.Millisecond
		select {
		case r := <-resCh:
			pending--
			result = append(result, r.mps...)
		case <-ctx.Done():
			return result
		case <-time.After(wait):
		}
		if !akamaiStarted && (pending == 0 || time.Since(started) >= HistoryBudget) {
			launch("akamai")
			pending++
			akamaiStarted = true
		}
		if pending == 0 && akamaiStarted {
			break
		}
	}
	return result
}

func (e *Engine) resumeSegments(ctx context.Context, setTerminal func(kind, reason string)) ([]LocatedSegment, bool) {
	resume := e.cfg.Resume
	cutoff := resume.From
	cached := e.bufferedSegments()
	hasExactCached := false
	for _, s := range cached {
		if s.Segment.HasDate && s.Segment.Date.Equal(cutoff) {
			hasExactCached = true
			break
		}
	}
	var cands []manifestPlaylist
	if hasExactCached {
		for _, s := range cached {
			cands = append(cands, manifestPlaylist{manifest: s.Manifest, segments: []LocatedSegment{s}})
		}
	} else {
		cands = e.resumeCandidates(ctx)
	}
	primary := e.source.getPrimary()
	if ppl, _ := primary.getPlaylist(); ppl != nil {
		segs := make([]LocatedSegment, len(ppl.Segments))
		for i, seg := range ppl.Segments {
			segs[i] = LocatedSegment{Segment: seg, Manifest: primary, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
		}
		cands = append(cands, manifestPlaylist{manifest: primary, playlist: ppl, segments: segs})
	}

	var avail []LocatedSegment
	seen := make(map[string]struct{})
	for _, mp := range cands {
		for _, s := range mp.segments {
			if !s.Segment.HasDate || s.Segment.Date.Before(cutoff.Add(-TimeTolerance)) {
				continue
			}
			if !inHistoryWindow(mp.manifest, mp.playlist, s.Segment) {
				continue
			}
			k := s.Segment.Date.UTC().Format(time.RFC3339Nano) + "|" + s.Segment.URI + "|" + s.Manifest.CDN + "|" + s.Manifest.Mode
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			avail = append(avail, s)
		}
	}
	slices.SortFunc(avail, func(a, b LocatedSegment) int {
		if c := a.Segment.Date.Compare(b.Segment.Date); c != 0 {
			return c
		}
		aAk := a.Manifest.CDN == chzzk.CDNAkamai
		bAk := b.Manifest.CDN == chzzk.CDNAkamai
		if aAk != bAk {
			if aAk {
				return 1
			}
			return -1
		}
		aLL := a.Manifest.Mode == chzzk.ModeLLHLS
		bLL := b.Manifest.Mode == chzzk.ModeLLHLS
		if aLL != bLL {
			if aLL {
				return -1
			}
			return 1
		}
		return 0
	})

	var exact []LocatedSegment
	for _, s := range avail {
		diff := s.Segment.Date.Sub(cutoff)
		if diff < 0 {
			diff = -diff
		}
		if diff <= TimeTolerance {
			exact = append(exact, s)
		}
	}
	pending := resume.HasDeadline
	expired := pending && time.Now().After(e.source.recoveryLimit(time.Time{}))
	if len(exact) == 0 && !resume.AfterGap {
		setTerminal("gap", "resume_unavailable")
		return nil, true
	}
	if pending && !expired && len(exact) == 0 {
		return nil, false
	}

	attempts := exact
	if expired || !pending {
		attempts = avail
	}
	for _, target := range attempts {
		dl := e.bufferedDownload(target)
		if dl == nil {
			if target.Manifest.Buffered {
				continue
			}
			pCtx, cancel := context.WithTimeout(ctx, e.cfg.RequestTimeout)
			var err error
			dl, err = e.download(pCtx, target, target, false)
			cancel()
			if err != nil {
				continue
			}
			dl = e.preserve(dl)
		}
		e.deliveryMu.Lock()
		e.startDownload = dl
		e.deliveryMu.Unlock()
		if !target.Manifest.Buffered {
			e.source.setPrimary(target.Manifest)
		}
		out := []LocatedSegment{target}
		for _, s := range avail {
			if s.Segment.Date.After(target.Segment.Date) {
				out = append(out, s)
			}
		}
		return out, true
	}
	return nil, false
}

func compareLookbackSegment(a, b LocatedSegment) int {
	if c := a.Segment.Date.Compare(b.Segment.Date); c != 0 {
		return c
	}
	// Prefer non-probe, history, Korean CDN, then complete HLS segments on timestamp ties.
	ap := a.Manifest.Probe && !a.Manifest.Validated
	bp := b.Manifest.Probe && !b.Manifest.Validated
	if ap != bp {
		if ap {
			return 1
		}
		return -1
	}
	if a.Manifest.History != b.Manifest.History {
		if a.Manifest.History {
			return -1
		}
		return 1
	}
	ac, _, am := SourcePath{CDN: a.Manifest.CDN, History: a.Manifest.History, Mode: a.Manifest.Mode}.Priority()
	bc, _, bm := SourcePath{CDN: b.Manifest.CDN, History: b.Manifest.History, Mode: b.Manifest.Mode}.Priority()
	if ac != bc {
		return ac - bc
	}
	if am != bm {
		return bm - am
	}
	return 0
}

func isTransientLookbackErr(err error) bool {
	if err == nil || errors.Is(err, ErrStopped) || errors.Is(err, context.Canceled) {
		return false
	}
	var fe *FailureError
	if errors.As(err, &fe) {
		if fe.Status == http.StatusTooManyRequests || fe.Status >= 500 {
			return true
		}
		switch fe.Category {
		case "timeout", "network", "connect", "truncated", "dns":
			return true
		}
	}
	return false
}

func formatLookbackErr(err error) string {
	if err == nil {
		return ""
	}
	var fe *FailureError
	if errors.As(err, &fe) {
		if fe.Status > 0 {
			return "http " + strconv.Itoa(fe.Status)
		}
		if fe.Message == "rendition mismatch" || fe.Message == "rendition unavailable" || fe.Message == "no complete segments" {
			return fe.Message
		}
		if fe.Category != "" {
			return fe.Category
		}
	}
	return classifyErr(err)
}

func (e *Engine) accessibleStart(ctx context.Context, segments []LocatedSegment, ordinary *hls.MediaPlaylist, manifest *Manifest) []LocatedSegment {
	seen := make(map[int64]struct{})
	var ordered []LocatedSegment
	for _, s := range segments {
		ns := s.Segment.Date.UnixNano()
		if _, ok := seen[ns]; ok {
			continue
		}
		seen[ns] = struct{}{}
		ordered = append(ordered, s)
	}
	deadline := time.Now().Add(30 * time.Second)
	probeCtx, probeCancel := context.WithDeadline(ctx, deadline)
	defer probeCancel()
	low, high, found := 0, len(ordered)-1, -1
	var foundDL *Download
	var lastErr error
	idx := 0
	for low <= high && time.Now().Before(deadline) && ctx.Err() == nil {
		target := ordered[idx]
		dl, err := e.download(probeCtx, target, target, false)
		if err != nil && isTransientLookbackErr(err) && time.Now().Before(deadline) && ctx.Err() == nil {
			sleepCtx(probeCtx, 250*time.Millisecond)
			if time.Now().Before(deadline) && ctx.Err() == nil {
				dl, err = e.download(probeCtx, target, target, false)
			}
		}
		if err == nil {
			found = idx
			foundDL = dl
			if idx == 0 {
				break
			}
			high = idx - 1
		} else {
			lastErr = err
			var fe *FailureError
			if !errors.As(err, &fe) || (fe.Status != http.StatusNotFound && fe.Status != http.StatusGone) {
				break
			}
			low = idx + 1
		}
		idx = (low + high) / 2
	}
	if found >= 0 && foundDL != nil {
		e.deliveryMu.Lock()
		e.startDownload = foundDL
		e.deliveryMu.Unlock()
		return ordered[found:]
	}
	if lastErr != nil {
		e.source.logf("warn", "lookback probe failed (%s); starting near live edge", formatLookbackErr(lastErr))
	} else {
		e.source.logf("warn", "no accessible history segments found; starting near live edge")
	}
	fallback := make([]LocatedSegment, len(ordinary.Segments))
	for i, seg := range ordinary.Segments {
		fallback[i] = LocatedSegment{Segment: seg, Manifest: manifest, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
	}
	return liveEdge(fallback, 3)
}

func (e *Engine) prepareStandby(ctx context.Context) {
	e.standbyMu.Lock()
	if e.standbyRunning {
		e.standbyMu.Unlock()
		return
	}
	e.standbyRunning = true
	e.standbyMu.Unlock()

	primary := e.source.getPrimary()
	e.deliveryMu.Lock()
	first := e.selectedCDN == "" && e.selectedMode == ""
	if first {
		e.selectedCDN = primary.CDN
		e.selectedMode = primary.Mode
	}
	e.deliveryMu.Unlock()
	if first {
		e.source.emit(report.Event{Kind: "source", CDN: primary.CDN, Mode: primary.Mode, State: "selected"})
	}

	akamaiPaths := func() []SourcePath {
		var out []SourcePath
		for _, p := range e.source.getPaths() {
			if p.CDN == chzzk.CDNAkamai && !p.History {
				out = append(out, p)
			}
		}
		return out
	}
	pending := akamaiPaths()
	if len(pending) == 0 {
		e.standbyMu.Lock()
		e.standbyRunning = false
		e.standbyMu.Unlock()
		if first {
			e.source.emit(report.Event{Kind: "source", CDN: "akamai", Mode: "hls", State: "absent"})
		}
		return
	}

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer func() {
			e.standbyMu.Lock()
			e.standbyRunning = false
			e.standbyMu.Unlock()
		}()
		refreshed := false
		lastMode := "hls"
		for len(pending) > 0 && ctx.Err() == nil && !e.source.isEnded() && !e.source.isChanged() {
			p := pending[0]
			pending = pending[1:]
			lastMode = p.Mode
			m, pl, err := e.source.resolvePath(ctx, p, refreshed, false)
			if err != nil {
				var fe *FailureError
				if !refreshed && errors.As(err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) {
					refreshed = true
					_ = e.source.refreshAPI(ctx, true)
					pending = akamaiPaths()
					sleepCtx(ctx, 250*time.Millisecond)
				}
				continue
			}
			mode, err := e.checkStandby(ctx, m, pl)
			if err != nil {
				var fe *FailureError
				if !refreshed && errors.As(err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) {
					refreshed = true
					_ = e.source.refreshAPI(ctx, true)
					pending = akamaiPaths()
					sleepCtx(ctx, 250*time.Millisecond)
				}
				continue
			}
			if ctx.Err() == nil && !e.source.isEnded() && !e.source.isChanged() {
				e.standbyMu.Lock()
				e.standbyPath = p.URL
				e.standbyMu.Unlock()
				indep := m.CDN != e.source.getPrimary().CDN
				e.source.emit(report.Event{
					Kind:           "source",
					CDN:            "akamai",
					Mode:           mode,
					State:          "ready",
					IndependentCDN: boolPtr(indep),
				})
				e.source.logf("info", "standby Akamai path verified (%s, independent=%v)", mode, indep)
			}
			return
		}
		if ctx.Err() == nil && !e.source.isEnded() && !e.source.isChanged() {
			e.source.emit(report.Event{Kind: "source", CDN: "akamai", Mode: lastMode, State: "unavailable"})
		}
	}()
}

func (e *Engine) checkStandby(ctx context.Context, m *Manifest, pl *hls.MediaPlaylist) (string, error) {
	if !m.Probe {
		last := pl.Segments[len(pl.Segments)-1]
		loc := LocatedSegment{Segment: last, Manifest: m, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
		if _, err := e.source.loadMap(ctx, loc); err != nil {
			return "", err
		}
		return m.Mode, nil
	}
	limit := time.Now().Add(HistoryBudget)
	var primary *Manifest
	var primaryPL *hls.MediaPlaylist
	for time.Now().Before(limit) && ctx.Err() == nil {
		primary = e.source.getPrimary()
		primaryPL, _ = primary.getPlaylist()
		if primaryPL != nil {
			break
		}
		sleepCtx(ctx, 50*time.Millisecond)
	}
	if primaryPL == nil {
		return "", failErr("primary playlist unavailable", 0, "unavailable")
	}
	var cand, target *LocatedSegment
	for i := len(pl.Segments) - 1; i >= 0; i-- {
		c := LocatedSegment{Segment: pl.Segments[i], Manifest: m, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
		for j := range primaryPL.Segments {
			t := LocatedSegment{Segment: primaryPL.Segments[j], Manifest: primary, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
			if matchesSegment(t, c) {
				cand = &c
				target = &t
				break
			}
		}
		if cand != nil {
			break
		}
	}
	if cand == nil || target == nil {
		return "", failErr("probe interval unavailable", 0, "unavailable")
	}
	if chzzk.CDNFromURL(cand.Segment.URI) == chzzk.CDNKorean {
		return "", failErr("probe points back to primary CDN", 0, "unavailable")
	}
	dl, err := e.download(ctx, *cand, *target, false)
	if err != nil {
		return "", err
	}
	m.stateMu.Lock()
	m.Validated = true
	m.stateMu.Unlock()
	return dl.Mode, nil
}

func makePartKey(num uint64, p hls.Part) partKey {
	pk := partKey{num: num, uri: p.URI}
	if p.ByteRange != nil {
		pk.hasBR = true
		pk.brOffset = p.ByteRange.Offset
		pk.brLen = p.ByteRange.Length
	}
	if p.Map != nil {
		pk.mapURI = p.Map.URI
	}
	return pk
}

func (e *Engine) partBytes(ctx context.Context, p hls.Part) ([]byte, error) {
	data, err := e.source.httpBytes(ctx, p.URI, p.ByteRange, e.cfg.RequestTimeout)
	if err != nil {
		return nil, err
	}
	if err := media.Validate(data, false); err != nil {
		return nil, failErr(err.Error(), 0, "invalid_media")
	}
	if len(data) > 0 && data[0] == 0x47 {
		return nil, failErr("partial TS unsupported", 0, "invalid_media")
	}
	return data, nil
}

func (e *Engine) prefetchParts(ctx context.Context, m *Manifest, pl *hls.MediaPlaylist) {
	if m.Mode != chzzk.ModeLLHLS || m.History || ctx.Err() != nil {
		return
	}
	nextNum := pl.MediaSequence + uint64(len(pl.Segments))
	for _, part := range pl.TrailingParts {
		if part.Gap || part.Map == nil || (part.Key != nil && part.Key.Method != "NONE") || (part.ByteRange != nil && !part.ByteRange.HasOff) {
			continue
		}
		pk := makePartKey(nextNum, part)
		e.partsMu.Lock()
		if _, exists := e.parts[pk]; exists {
			e.partsMu.Unlock()
			continue
		}
		select {
		case e.partSem <- struct{}{}:
		default:
			e.partsMu.Unlock()
			continue
		}
		pf := &partFuture{done: make(chan struct{})}
		e.parts[pk] = pf
		e.partOrder = append(e.partOrder, pk)
		for len(e.partOrder) > 64 {
			old := e.partOrder[0]
			e.partOrder = e.partOrder[1:]
			delete(e.parts, old)
		}
		e.partsMu.Unlock()

		p := part
		e.wg.Add(1)
		go func() {
			defer e.wg.Done()
			defer func() { <-e.partSem }()
			defer close(pf.done)
			pf.data, pf.err = e.partBytes(ctx, p)
		}()
	}
}

func (e *Engine) downloadParts(ctx context.Context, loc LocatedSegment) ([]byte, error) {
	parts := loc.Segment.Parts
	if len(parts) == 0 || loc.Segment.Map == nil || (loc.Segment.Key != nil && loc.Segment.Key.Method != "NONE") {
		return nil, failErr("incomplete or unsupported partial group", 0, "unavailable")
	}
	var sum float64
	seenRef := make(map[string]struct{}, len(parts))
	for _, p := range parts {
		if p.Gap || p.Map == nil || p.Map.URI != loc.Segment.Map.URI || (p.Key != nil && p.Key.Method != "NONE") {
			return nil, failErr("incomplete or unsupported partial group", 0, "unavailable")
		}
		sum += p.Duration
		ref := p.URI
		if p.ByteRange != nil {
			ref += "|" + strconv.FormatInt(p.ByteRange.Offset, 10) + ":" + strconv.FormatInt(p.ByteRange.Length, 10)
		}
		if _, dup := seenRef[ref]; dup {
			return nil, failErr("duplicate partial ref", 0, "unavailable")
		}
		seenRef[ref] = struct{}{}
	}
	if math.Abs(sum-loc.Segment.Duration) > TimeTolerance.Seconds() {
		return nil, failErr("partial duration mismatch", 0, "unavailable")
	}

	seenDigest := make(map[[32]byte]struct{}, len(parts))
	var combined []byte
	for _, p := range parts {
		pk := makePartKey(loc.Segment.Num, p)
		e.partsMu.Lock()
		pf := e.parts[pk]
		e.partsMu.Unlock()

		var data []byte
		var err error
		if pf != nil {
			select {
			case <-pf.done:
				data, err = pf.data, pf.err
			case <-ctx.Done():
				return nil, ErrStopped
			case <-time.After(e.cfg.RequestTimeout):
				return nil, failErr("partial timeout", 0, "timeout")
			}
		} else {
			data, err = e.partBytes(ctx, p)
		}
		if err != nil {
			return nil, err
		}
		digest := sha256.Sum256(data)
		if _, dup := seenDigest[digest]; dup {
			return nil, failErr("duplicate partial media", 0, "invalid_media")
		}
		seenDigest[digest] = struct{}{}
		combined = append(combined, data...)
	}
	if err := media.Validate(combined, false); err != nil {
		return nil, failErr(err.Error(), 0, "invalid_media")
	}
	return combined, nil
}

func (e *Engine) download(ctx context.Context, loc, target LocatedSegment, capture bool) (*Download, error) {
	stage := "initialization"
	initData, err := e.source.loadMap(ctx, loc)
	if err != nil {
		e.source.reportFailure(stage, dlRole(loc, target), err, &loc, loc.Manifest)
		return nil, err
	}
	if loc.Manifest != target.Manifest || loc.Segment.URI != target.Segment.URI {
		expected, err := e.source.loadMap(ctx, target)
		if err != nil {
			e.source.reportFailure(stage, dlRole(loc, target), err, &loc, loc.Manifest)
			return nil, err
		}
		if hashBytes(initData) != hashBytes(expected) {
			fe := failErr("different initialization", 0, "initialization")
			e.source.reportFailure(stage, dlRole(loc, target), fe, &loc, loc.Manifest)
			return nil, fe
		}
	}

	stage = "media"
	var mediaData []byte
	usedParts := false
	if loc.Manifest.Mode == chzzk.ModeLLHLS && len(loc.Segment.Parts) > 0 && !capture {
		data, perr := e.downloadParts(ctx, loc)
		if perr == nil {
			mediaData = data
			usedParts = true
		} else {
			e.source.reportFailure(stage, "primary", perr, &loc, loc.Manifest)
		}
	}
	if mediaData == nil {
		timeout := e.cfg.RequestTimeout
		if capture && timeout > 2*time.Second {
			timeout = 2 * time.Second
		}
		raw, err := e.source.httpBytes(ctx, loc.Segment.URI, loc.Segment.ByteRange, timeout)
		if err != nil {
			e.source.reportFailure(stage, dlRole(loc, target), err, &loc, loc.Manifest)
			return nil, err
		}
		dec, err := e.source.decrypt(ctx, raw, loc.Segment.Key, loc.Segment.Num)
		if err != nil {
			e.source.reportFailure(stage, dlRole(loc, target), err, &loc, loc.Manifest)
			return nil, err
		}
		if err := media.Validate(dec, false); err != nil {
			fe := failErr(err.Error(), 0, "invalid_media")
			e.source.reportFailure(stage, dlRole(loc, target), fe, &loc, loc.Manifest)
			return nil, fe
		}
		mediaData = dec
	}
	if len(initData) == 0 && len(mediaData) > 0 && mediaData[0] != 0x47 {
		fe := failErr("missing fragment initialization", 0, "initialization")
		e.source.reportFailure(stage, dlRole(loc, target), fe, &loc, loc.Manifest)
		return nil, fe
	}
	mode := chzzk.ModeHLS
	if usedParts {
		mode = chzzk.ModeLLHLS
	}
	return &Download{
		Located: loc,
		Init:    initData,
		Media:   mediaData,
		Mode:    mode,
	}, nil
}

func dlRole(loc, target LocatedSegment) string {
	if loc.Segment.URI == target.Segment.URI {
		return "primary"
	}
	return "alternate"
}

func (e *Engine) startCapture(ctx context.Context, at time.Time) {
	e.bufMu.RLock()
	mb := e.mediaBuffer
	writable := e.bufWritable
	e.bufMu.RUnlock()
	if mb == nil || !writable {
		return
	}
	e.captureMu.Lock()
	if e.captureStarted {
		e.captureMu.Unlock()
		return
	}
	e.captureStarted = true
	if prev := e.getPrev(); prev != nil {
		if end, ok := prev.End(); ok {
			e.captureFrom = end
		}
	} else if !at.IsZero() {
		e.captureFrom = at
	}
	mb.NotePending(e.captureFrom)
	capCtx, cancel := context.WithCancel(ctx)
	e.captureCancel = cancel
	e.captureMu.Unlock()

	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		for capCtx.Err() == nil && !e.hasBoundary() {
			m := e.source.getPrimary()
			if pl, _, err := e.source.loadPlaylist(capCtx, m, true, false, true); err == nil {
				e.capturePlaylist(capCtx, m, pl)
			}
			sleepCtx(capCtx, 500*time.Millisecond)
		}
	}()
}

func (e *Engine) capturePlaylist(ctx context.Context, m *Manifest, pl *hls.MediaPlaylist) {
	e.bufMu.RLock()
	mb := e.mediaBuffer
	writable := e.bufWritable
	e.bufMu.RUnlock()
	if mb == nil || !writable || ctx.Err() != nil {
		return
	}
	m.stateMu.RLock()
	unvalidatedProbe := m.Probe && !m.Validated
	m.stateMu.RUnlock()
	if unvalidatedProbe {
		return
	}

	buffered := e.bufferedSegments()
	for _, seg := range pl.Segments {
		if !seg.HasDate {
			continue
		}
		e.captureMu.Lock()
		from := e.captureFrom
		e.captureMu.Unlock()
		if !from.IsZero() && seg.Date.Before(from.Add(-TimeTolerance)) {
			continue
		}
		if !mb.CanStore(seg.Date, seg.Duration) {
			continue
		}
		loc := LocatedSegment{Segment: seg, Manifest: m, LiveID: e.cfg.LiveID, Rendition: e.cfg.Rendition}
		dup := false
		for _, c := range buffered {
			if matchesSegment(loc, c) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		k := seg.Date.UTC().Format(time.RFC3339Nano)
		e.captureMu.Lock()
		if _, pending := e.capturePending[k]; pending || len(e.capturePending) >= 128 {
			e.captureMu.Unlock()
			continue
		}
		e.capturePending[k] = struct{}{}
		e.captureMu.Unlock()

		item := loc
		dl, err := e.download(ctx, item, item, true)
		if err == nil {
			e.preserve(dl)
		}
		e.captureMu.Lock()
		delete(e.capturePending, k)
		e.captureMu.Unlock()
	}
}

func (e *Engine) fetchWithBuffer(ctx context.Context, target LocatedSegment) (*Download, error) {
	if dl := e.bufferedDownload(target); dl != nil {
		return dl, nil
	}
	dl, err := e.fetch(ctx, target)
	if err != nil {
		return nil, err
	}
	return e.preserve(dl), nil
}

func (e *Engine) triggerRefresh(ctx context.Context) chan struct{} {
	e.refreshMu.Lock()
	if e.refreshDone != nil {
		select {
		case <-e.refreshDone:
		default:
			ch := e.refreshDone
			e.refreshMu.Unlock()
			return ch
		}
	}
	ch := make(chan struct{})
	e.refreshDone = ch
	e.refreshMu.Unlock()
	e.wg.Add(1)
	go func() {
		defer e.wg.Done()
		defer close(ch)
		_ = e.source.discover(ctx, true)
	}()
	return ch
}

type dlOutcome struct {
	dl  *Download
	err error
}

type altLookupOutcome struct {
	group string
	alts  []LocatedSegment
	err   error
}

func (e *Engine) fetch(ctx context.Context, target LocatedSegment) (*Download, error) {
	e.deliveryMu.Lock()
	if e.startDownload != nil && matchesSegment(target, e.startDownload.Located) {
		dl := e.startDownload
		e.deliveryMu.Unlock()
		return dl, nil
	}
	e.deliveryMu.Unlock()

	deadline := time.Now().Add(RecoveryTimeout)
	for ctx.Err() == nil && time.Now().Before(deadline) {
		attemptCtx, attemptCancel := context.WithDeadline(ctx, deadline)
		primaryCh := make(chan dlOutcome, 1)
		go func() {
			dl, err := e.download(attemptCtx, target, target, false)
			primaryCh <- dlOutcome{dl: dl, err: err}
		}()

		refreshNeeded := false
		refreshCands := false
		var refreshCh chan struct{}
		primaryActive := true

		select {
		case res := <-primaryCh:
			primaryActive = false
			if res.err == nil && res.dl != nil {
				attemptCancel()
				return res.dl, nil
			}
			refreshCands = true
			var fe *FailureError
			if errors.As(res.err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) && !e.source.isEnded() {
				refreshCh = e.triggerRefresh(ctx)
				refreshNeeded = true
			}
		case <-time.After(e.hedgeDelayFor(target)):
		case <-ctx.Done():
			attemptCancel()
			return nil, ErrStopped
		}

		// Hedge/recovery path: Korean current + history first, then Akamai after HistoryBudget.
		deadline = e.source.recoveryLimit(deadline)
		if time.Now().Before(deadline) {
			deadline = minTime(deadline, time.Now().Add(RecoveryTimeout))
		}
		lookupCh := make(chan altLookupOutcome, 2)
		activeLookups := 0
		buffered := e.bufferedSegments()
		launchLookup := func(group string) {
			activeLookups++
			go func() {
				alts, err := e.source.alternatives(attemptCtx, target, refreshCands, group, buffered)
				lookupCh <- altLookupOutcome{group: group, alts: alts, err: err}
			}()
		}

		koreanPending := false
		if !e.source.isEnded() {
			launchLookup("korean")
			koreanPending = true
		}
		historyStarted := time.Now()
		akamaiStarted := false
		hasAkamai := e.source.hasAkamai()
		var pendingAlts []LocatedSegment
		altCh := make(chan dlOutcome, 4)
		activeAlts := 0

		for ctx.Err() == nil && time.Now().Before(deadline) {
			for len(pendingAlts) > 0 && activeAlts < 2 {
				alt := pendingAlts[0]
				pendingAlts = pendingAlts[1:]
				activeAlts++
				go func(a LocatedSegment) {
					dl, err := e.download(attemptCtx, a, target, false)
					altCh <- dlOutcome{dl: dl, err: err}
				}(alt)
			}
			if e.source.isChanged() {
				attemptCancel()
				return nil, ErrBroadcastChanged
			}
			if e.source.isEnded() {
				akamaiStarted = true
			}
			exhausted := !koreanPending && len(pendingAlts) == 0 && !primaryActive && activeAlts == 0
			if hasAkamai && !akamaiStarted && (exhausted || time.Since(historyStarted) >= HistoryBudget) {
				launchLookup("akamai")
				akamaiStarted = true
			}
			if !primaryActive && activeAlts == 0 && activeLookups == 0 && len(pendingAlts) == 0 && (!hasAkamai || akamaiStarted) {
				break
			}

			var pWait <-chan dlOutcome
			if primaryActive {
				pWait = primaryCh
			}
			select {
			case res := <-pWait:
				primaryActive = false
				if res.err == nil && res.dl != nil {
					attemptCancel()
					return res.dl, nil
				}
				var fe *FailureError
				if errors.As(res.err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) && !e.source.isEnded() {
					refreshCh = e.triggerRefresh(ctx)
					refreshNeeded = true
				}
			case res := <-altCh:
				activeAlts--
				if res.err == nil && res.dl != nil {
					attemptCancel()
					return res.dl, nil
				}
				var fe *FailureError
				if errors.As(res.err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) && !e.source.isEnded() {
					refreshCh = e.triggerRefresh(ctx)
					refreshNeeded = true
				}
			case lres := <-lookupCh:
				activeLookups--
				if lres.group == "korean" {
					koreanPending = false
				}
				if errors.Is(lres.err, ErrBroadcastChanged) {
					attemptCancel()
					return nil, ErrBroadcastChanged
				}
				if lres.err == nil {
					pendingAlts = append(pendingAlts, lres.alts...)
				}
			case <-time.After(50 * time.Millisecond):
			case <-ctx.Done():
				attemptCancel()
				return nil, ErrStopped
			}
		}
		attemptCancel()
		if refreshNeeded && refreshCh != nil {
			rem := time.Until(deadline)
			if rem > 0 {
				select {
				case <-refreshCh:
				case <-time.After(rem):
				case <-ctx.Done():
					return nil, ErrStopped
				}
			}
		}
		if ctx.Err() != nil {
			return nil, ErrStopped
		}
		wait := time.Until(deadline)
		if wait > time.Second {
			wait = time.Second
		}
		if wait > 0 {
			sleepCtx(ctx, wait)
		}
	}
	e.source.reportFailure("media", "primary", failErr("recovery deadline", 0, "timeout"), &target, target.Manifest)
	return nil, failErr("required segment unavailable", 0, "unavailable")
}

func (e *Engine) repairChain(ctx context.Context, prev, following LocatedSegment, refresh bool, deadline time.Time) ([]LocatedSegment, error) {
	buffered := e.bufferedSegments()
	if chain, err := e.source.between(prev, following, e.source.retainedCandidates("", buffered)); err == nil && len(chain) > 0 {
		return chain, nil
	}
	if e.source.isEnded() {
		return nil, failErr("required interval unavailable", 0, "unavailable")
	}
	type grpOutcome struct {
		cands []manifestPlaylist
		err   error
	}
	ch := make(chan grpOutcome, 2)
	active := 0
	launch := func(group string) {
		active++
		go func() {
			mps, err := e.source.candidates(ctx, refresh, group, buffered)
			ch <- grpOutcome{cands: mps, err: err}
		}()
	}
	started := time.Now()
	launch("korean")
	akamaiStarted := false
	hasAkamai := e.source.hasAkamai()
	for ctx.Err() == nil && time.Now().Before(deadline) {
		select {
		case res := <-ch:
			active--
			if errors.Is(res.err, ErrBroadcastChanged) {
				return nil, ErrBroadcastChanged
			}
			if res.err == nil {
				if chain, err := e.source.between(prev, following, res.cands); err == nil && len(chain) > 0 {
					return chain, nil
				}
			}
		case <-time.After(50 * time.Millisecond):
		case <-ctx.Done():
			return nil, ErrStopped
		}
		if hasAkamai && !akamaiStarted && !e.source.isEnded() && (active == 0 || time.Since(started) >= HistoryBudget) {
			launch("akamai")
			akamaiStarted = true
		}
		if active == 0 && (!hasAkamai || akamaiStarted) {
			break
		}
	}
	return nil, failErr("required interval unavailable", 0, "unavailable")
}

func (e *Engine) writeSegment(ctx context.Context, cancel context.CancelFunc, target LocatedSegment, dl *Download) bool {
	prev := e.getPrev()
	if prev != nil {
		prevEnd, prevOK := prev.End()
		missing := false
		if prevOK && target.Segment.HasDate {
			delta := target.Segment.Date.Sub(prevEnd)
			if delta < -TimeTolerance {
				e.emitBoundary(cancel, &target, "discontinuity", time.Time{}, false)
				return false
			}
			missing = delta > TimeTolerance
		} else {
			if prev.Manifest.URL != target.Manifest.URL {
				e.failBoundary(cancel, prev, &target, "position_unknown")
				return false
			}
			missing = target.Segment.Num != prev.Segment.Num+1
		}
		if missing {
			e.source.emit(report.Event{
				Kind: "recovery_started",
				At:   tsPtr(prevEnd, prevOK),
			})
			e.source.setRecovering(true)
			if !e.isLookbackLagging(target) {
				e.startCapture(ctx, prevEnd)
			}
			deadline := e.source.recoveryLimit(time.Time{})
			refresh := false
			for ctx.Err() == nil {
				chain, err := e.repairChain(ctx, *e.getPrev(), target, refresh, deadline)
				if err != nil {
					if errors.Is(err, ErrBroadcastEnded) {
						e.failBoundary(cancel, e.getPrev(), &target, "broadcast_ended")
						return false
					}
					if errors.Is(err, ErrBroadcastChanged) {
						e.emitBoundary(cancel, nil, "broadcast_changed", time.Time{}, false)
						return false
					}
					if time.Now().After(deadline) {
						e.failBoundary(cancel, e.getPrev(), &target, "interval_unavailable")
						return false
					}
					refresh = true
					sleepCtx(ctx, time.Second)
					continue
				}
				for _, seg := range chain {
					mdl, ferr := e.fetchWithBuffer(ctx, seg)
					if ferr != nil {
						e.failBoundary(cancel, e.getPrev(), &target, "interval_unavailable")
						return false
					}
					if !e.deliver(ctx, cancel, seg, mdl) {
						return false
					}
					deadline = e.source.recoveryLimit(time.Time{})
				}
				break
			}
		}
	}
	if ctx.Err() != nil {
		return false
	}
	return e.deliver(ctx, cancel, target, dl)
}

func (e *Engine) deliver(ctx context.Context, cancel context.CancelFunc, target LocatedSegment, dl *Download) bool {
	e.deliveryMu.Lock()
	if e.boundarySet || ctx.Err() != nil {
		e.deliveryMu.Unlock()
		return false
	}
	initData, mediaData := dl.Init, dl.Media
	if dl.BufferRow != nil && e.mediaBuffer != nil {
		var err error
		initData, mediaData, err = e.mediaBuffer.Load(*dl.BufferRow)
		if err != nil {
			e.mediaBuffer.Remove(dl.BufferRow.Key)
			e.bufferFailed(false)
			e.deliveryMu.Unlock()
			refetched, ferr := e.fetch(ctx, target)
			if ferr != nil {
				e.failBoundary(cancel, e.getPrev(), &target, "segment_unavailable")
				return false
			}
			return e.deliver(ctx, cancel, target, refetched)
		}
	}

	if e.prev != nil && (target.Segment.Discontinuity || !bytes.Equal(initData, e.initBytes)) {
		reason := "initialization_changed"
		if target.Segment.Discontinuity {
			reason = "discontinuity"
		}
		e.deliveryMu.Unlock()
		e.emitBoundary(cancel, &target, reason, time.Time{}, false)
		return false
	}

	var written int64
	if e.prev == nil {
		if len(initData) > 0 {
			n, err := e.out.Write(initData)
			written += int64(n)
			if err != nil {
				e.deliveryMu.Unlock()
				cancel()
				return false
			}
		}
		e.initBytes = append([]byte(nil), initData...)
	}
	n, err := e.out.Write(mediaData)
	written += int64(n)
	if err != nil {
		e.deliveryMu.Unlock()
		cancel()
		return false
	}
	e.bytesWritten += written
	e.segsWritten++
	if e.cfg.OnBytes != nil {
		e.cfg.OnBytes(written)
	}

	isFirst := e.prev == nil
	cp := target
	e.prev = &cp
	e.startDownload = nil
	selChanged := dl.Located.Manifest.CDN != e.selectedCDN || dl.Mode != e.selectedMode
	if selChanged {
		e.selectedCDN = dl.Located.Manifest.CDN
		e.selectedMode = dl.Mode
	}
	e.deliveryMu.Unlock()

	if isFirst && e.cfg.Resume != nil && e.cfg.Resume.HasFrom && target.Segment.HasDate {
		if target.Segment.Date.Sub(e.cfg.Resume.From) > TimeTolerance {
			e.source.emit(report.Event{
				Kind:   "gap",
				Reason: "resume_unavailable",
				From:   tsPtr(e.cfg.Resume.From, true),
				To:     tsPtr(target.Segment.Date, true),
			})
			e.source.logf("warn", "gap after resume from %s to %s", e.cfg.Resume.From.Local().Format("15:04:05.000"), target.Segment.Date.Local().Format("15:04:05.000"))
		}
	}
	end, endOK := target.End()
	e.source.emit(report.Event{
		Kind: "checkpoint",
		From: tsPtr(target.Segment.Date, target.Segment.HasDate),
		To:   tsPtr(end, endOK),
	})
	if endOK && e.mediaBuffer != nil {
		e.mediaBuffer.DiscardBefore(end)
	}
	if selChanged {
		e.source.emit(report.Event{Kind: "source", CDN: dl.Located.Manifest.CDN, Mode: dl.Mode, State: "selected"})
	}
	e.partsMu.Lock()
	for k := range e.parts {
		if k.num <= target.Segment.Num {
			delete(e.parts, k)
		}
	}
	e.partsMu.Unlock()

	e.source.progressed()
	if e.source.isRecovering() {
		e.source.setRecovering(false)
		e.captureMu.Lock()
		if e.captureCancel != nil {
			e.captureCancel()
			e.captureCancel = nil
		}
		e.captureStarted = false
		e.captureMu.Unlock()
		e.source.emit(report.Event{Kind: "recovery_completed", At: tsPtr(end, endOK)})
		e.source.logf("info", "recovery completed at %s", end.Local().Format("15:04:05.000"))
	}
	return true
}

func (e *Engine) emitBoundary(cancel context.CancelFunc, following *LocatedSegment, reason string, resumeFrom time.Time, afterGap bool) {
	e.deliveryMu.Lock()
	if e.boundarySet {
		e.deliveryMu.Unlock()
		return
	}
	e.boundarySet = true
	rf := resumeFrom
	hasRF := !rf.IsZero()
	if following != nil && following.Segment.HasDate {
		rf = following.Segment.Date
		hasRF = true
	}
	res := &ResumeState{
		LiveID:    e.cfg.LiveID,
		Rendition: e.cfg.Rendition,
		From:      rf,
		HasFrom:   hasRF,
		AfterGap:  afterGap,
	}
	var deadlineStr string
	if afterGap {
		dl := e.source.recoveryLimit(time.Time{})
		res.RecoveryDeadline = dl
		res.HasDeadline = true
		deadlineStr = tsPtr(dl, true)
	}
	e.boundaryRes = Result{
		Boundary: true,
		Reason:   reason,
		Resume:   res,
	}
	e.deliveryMu.Unlock()

	e.source.emit(report.Event{
		Kind:             "boundary",
		Reason:           reason,
		ResumeFrom:       tsPtr(rf, hasRF),
		AfterGap:         boolPtr(afterGap),
		RecoveryDeadline: deadlineStr,
	})
	cancel()
}

func (e *Engine) failBoundary(cancel context.CancelFunc, prev, following *LocatedSegment, reason string) {
	var start time.Time
	if prev != nil {
		if end, ok := prev.End(); ok {
			start = end
		}
	}
	if start.IsZero() && following != nil && following.Segment.HasDate {
		start = following.Segment.Date
	}
	if start.IsZero() && e.cfg.Resume != nil && e.cfg.Resume.HasFrom {
		start = e.cfg.Resume.From
	}
	if reason == "broadcast_ended" {
		start = time.Time{}
	}
	allowGap := !start.IsZero() && (reason != "resume_unavailable" || (e.cfg.Resume != nil && e.cfg.Resume.AfterGap))
	e.emitBoundary(cancel, nil, reason, start, allowGap)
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

func minTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}
