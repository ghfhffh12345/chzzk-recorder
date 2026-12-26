package continuity

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"sync"
	"time"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/hls"
	"chzzk-recorder/internal/media"
	"chzzk-recorder/internal/report"
)

type cacheEntry[V any] struct {
	key string
	val V
}

type smallLRU[V any] struct {
	mu    sync.Mutex
	limit int
	items []cacheEntry[V]
}

func newSmallLRU[V any](limit int) *smallLRU[V] {
	return &smallLRU[V]{limit: limit}
}

func (c *smallLRU[V]) get(key string) (V, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, it := range c.items {
		if it.key == key {
			c.items = append(append(c.items[:i], c.items[i+1:]...), it)
			return it.val, true
		}
	}
	var zero V
	return zero, false
}

func (c *smallLRU[V]) put(key string, val V) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i, it := range c.items {
		if it.key == key {
			c.items = append(c.items[:i], c.items[i+1:]...)
			break
		}
	}
	c.items = append(c.items, cacheEntry[V]{key: key, val: val})
	if len(c.items) > c.limit {
		c.items = c.items[len(c.items)-c.limit:]
	}
}

type catalogItem struct {
	key string
	seg LocatedSegment
}

type sourceState struct {
	cfg        Config
	httpClient *http.Client

	mu                sync.RWMutex
	discoveryMu       sync.Mutex
	paths             []SourcePath
	manifests         map[string]*Manifest
	manifestOrder     []string
	primary           *Manifest
	lastRefresh       time.Time
	lastDiscovery     time.Time
	timeMachineActive *bool
	ended             bool
	changed           bool
	recovering        bool
	lastProgress      time.Time
	recoveryDeadline  time.Time
	hasDeadline       bool

	catalog []catalogItem

	diagMu sync.Mutex
	diags  map[string]struct{}
	diagQ  []string

	maps *smallLRU[[]byte]
	keys *smallLRU[[]byte]
}

func newSourceState(cfg Config) *sourceState {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		MaxIdleConns:          32,
		MaxIdleConnsPerHost:   16,
		IdleConnTimeout:       60 * time.Second,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		ForceAttemptHTTP2:     true,
		ResponseHeaderTimeout: 30 * time.Second,
	}
	client := &http.Client{
		Transport: transport,
		// No cookie jar: Naver auth cookies must never touch CDN requests.
	}
	s := &sourceState{
		cfg:               cfg,
		httpClient:        client,
		paths:             append([]SourcePath(nil), cfg.Paths...),
		manifests:         make(map[string]*Manifest),
		lastRefresh:       time.Now(),
		lastProgress:      time.Now(),
		timeMachineActive: cfg.TimeMachineActive,
		diags:             make(map[string]struct{}),
		maps:              newSmallLRU[[]byte](16),
		keys:              newSmallLRU[[]byte](8),
	}
	mode := cfg.InitialMode
	cdn := cfg.InitialCDN
	for _, p := range cfg.Paths {
		if p.URL == cfg.InitialURL {
			mode = p.Mode
			cdn = p.CDN
			break
		}
	}
	if mode == "" {
		mode = chzzk.ModeHLS
	}
	if cdn == "" {
		cdn = chzzk.CDNFromURL(cfg.InitialURL)
	}
	s.primary = s.addManifest(cfg.InitialURL, false, mode, cdn, false)
	if cfg.Resume != nil && cfg.Resume.LiveID == cfg.LiveID && cfg.Resume.Rendition == cfg.Rendition && cfg.Resume.HasDeadline {
		rem := time.Until(cfg.Resume.RecoveryDeadline)
		if rem < 0 {
			rem = 0
		}
		if rem > RecoveryTimeout {
			rem = RecoveryTimeout
		}
		s.recoveryDeadline = time.Now().Add(rem)
		s.hasDeadline = true
	}
	return s
}

func (s *sourceState) emit(ev report.Event) {
	ev.Version = 1
	ev.LiveID = s.cfg.LiveID
	ev.Rendition = s.cfg.Rendition
	if s.cfg.OnEvent != nil {
		s.cfg.OnEvent(ev)
	}
}

func (s *sourceState) logf(level, format string, args ...any) {
	if s.cfg.OnLog != nil {
		s.cfg.OnLog(level, chzzk.Redact(fmt.Sprintf(format, args...)))
	}
}

func (s *sourceState) reportFailure(stage, role string, err error, located *LocatedSegment, manifest *Manifest) {
	if err == nil || errors.Is(err, ErrBroadcastEnded) || errors.Is(err, ErrBroadcastChanged) || errors.Is(err, context.Canceled) {
		return
	}
	var fe *FailureError
	status := 0
	category := classifyErr(err)
	if errors.As(err, &fe) {
		status = fe.Status
		if fe.Category != "" {
			category = fe.Category
		}
	}
	var seq *uint64
	at := ""
	if located != nil {
		v := located.Segment.Num
		seq = &v
		at = tsPtr(located.Segment.Date, located.Segment.HasDate)
	}
	cdn, mode, playlist := "", "", ""
	if manifest != nil {
		cdn = manifest.CDN
		mode = manifest.Mode
		if hls.QualityFromURL(manifest.URL) != "" {
			playlist = "variant"
		} else {
			playlist = "entry"
		}
	}
	key := fmt.Sprintf("%s|%s|%s|%d|%v|%s|%s|%s|%s", stage, role, category, status, seq != nil, at, cdn, mode, playlist)
	s.diagMu.Lock()
	if _, dup := s.diags[key]; dup {
		s.diagMu.Unlock()
		return
	}
	s.diags[key] = struct{}{}
	s.diagQ = append(s.diagQ, key)
	if len(s.diagQ) > 128 {
		delete(s.diags, s.diagQ[0])
		s.diagQ = s.diagQ[1:]
	}
	s.diagMu.Unlock()

	s.emit(report.Event{
		Kind:     "diagnostic",
		Stage:    stage,
		Role:     role,
		Category: category,
		Status:   status,
		Sequence: seq,
		At:       at,
		CDN:      cdn,
		Mode:     mode,
		Playlist: playlist,
	})
}

func manifestKey(raw string, history bool, mode string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return fmt.Sprintf("%s|%v|%s", raw, history, mode)
	}
	return fmt.Sprintf("%s|%s|%v|%s", u.Host, u.Path, history, mode)
}

func (s *sourceState) addManifest(raw string, history bool, mode, cdn string, probe bool) *Manifest {
	if cdn == "" {
		cdn = chzzk.CDNFromURL(raw)
	}
	if mode == "" {
		mode = chzzk.ModeHLS
	}
	key := manifestKey(raw, history, mode)
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.manifests[key]
	if !ok || m.URL != raw {
		m = &Manifest{URL: raw, History: history, Mode: mode, CDN: cdn, Probe: probe}
		s.manifests[key] = m
	}
	// Move to end.
	for i, k := range s.manifestOrder {
		if k == key {
			s.manifestOrder = append(s.manifestOrder[:i], s.manifestOrder[i+1:]...)
			break
		}
	}
	s.manifestOrder = append(s.manifestOrder, key)

	// Bound each CDN/role/mode bucket separately while keeping primary.
	var sameRole []string
	for _, k := range s.manifestOrder {
		cand := s.manifests[k]
		if cand != nil && cand != s.primary && cand.CDN == m.CDN && cand.History == history && cand.Mode == mode {
			sameRole = append(sameRole, k)
		}
	}
	for len(sameRole) > 4 {
		evict := sameRole[0]
		sameRole = sameRole[1:]
		delete(s.manifests, evict)
		for i, k := range s.manifestOrder {
			if k == evict {
				s.manifestOrder = append(s.manifestOrder[:i], s.manifestOrder[i+1:]...)
				break
			}
		}
	}
	return m
}

func (s *sourceState) getPrimary() *Manifest {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.primary
}

func (s *sourceState) setPrimary(m *Manifest) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.primary = m
}

func (s *sourceState) getPaths() []SourcePath {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]SourcePath, len(s.paths))
	copy(out, s.paths)
	slices.SortStableFunc(out, compareSourcePath)
	return out
}

func compareSourcePath(a, b SourcePath) int {
	ac, ah, am := a.Priority()
	bc, bh, bm := b.Priority()
	if ac != bc {
		return ac - bc
	}
	if ah != bh {
		return ah - bh
	}
	return am - bm
}

func (s *sourceState) recoveryLimit(candidate time.Time) time.Time {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.hasDeadline {
		if candidate.IsZero() {
			s.recoveryDeadline = time.Now().Add(RecoveryTimeout)
		} else {
			s.recoveryDeadline = candidate
		}
		s.hasDeadline = true
	}
	return s.recoveryDeadline
}

func (s *sourceState) currentDeadline() (time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recoveryDeadline, s.hasDeadline
}

func (s *sourceState) progressed() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lastProgress = time.Now()
	s.hasDeadline = false
	s.recoveryDeadline = time.Time{}
}

func (s *sourceState) getLastProgress() time.Time {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.lastProgress
}

func (s *sourceState) isEnded() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.ended
}

func (s *sourceState) isChanged() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.changed
}

func (s *sourceState) isRecovering() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.recovering
}

func (s *sourceState) setRecovering(v bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recovering = v
}

func (s *sourceState) hasAkamai() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, p := range s.paths {
		if p.CDN == chzzk.CDNAkamai {
			return true
		}
	}
	return false
}

func (s *sourceState) shouldRefresh(interval time.Duration) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return time.Since(s.lastRefresh) >= interval
}

func (s *sourceState) refreshAPI(ctx context.Context, force bool) error {
	if s.cfg.Provider == nil {
		return nil
	}
	if !force && !s.shouldRefresh(APIRefreshInterval) {
		return nil
	}
	s.discoveryMu.Lock()
	defer s.discoveryMu.Unlock()
	if ctx.Err() != nil {
		return ErrStopped
	}
	if !force && !s.shouldRefresh(APIRefreshInterval) {
		return nil
	}
	s.mu.Lock()
	s.lastRefresh = time.Now()
	s.mu.Unlock()

	snap, err := s.cfg.Provider(ctx)
	if err != nil {
		s.reportFailure("api", "current", err, nil, nil)
		return err
	}
	if snap == nil {
		s.mu.Lock()
		s.ended = true
		s.mu.Unlock()
		return ErrBroadcastEnded
	}
	if snap.LiveID != s.cfg.LiveID {
		s.mu.Lock()
		s.changed = true
		s.mu.Unlock()
		return ErrBroadcastChanged
	}
	s.mu.Lock()
	s.paths = append([]SourcePath(nil), snap.Paths...)
	s.timeMachineActive = snap.TimeMachineActive
	s.mu.Unlock()
	return nil
}

func manifestReadTimeout(m *Manifest, block bool, prev *hls.MediaPlaylist, reqTimeout time.Duration) time.Duration {
	readTimeout := 5 * time.Second
	if block && prev != nil {
		target := prev.TargetDuration
		if target <= 0 {
			target = 2
		}
		readTimeout = time.Duration(3 * target * float64(time.Second))
		if readTimeout < 5*time.Second {
			readTimeout = 5 * time.Second
		}
		if readTimeout > 30*time.Second {
			readTimeout = 30 * time.Second
		}
		return readTimeout
	}
	if m != nil && m.History && reqTimeout > readTimeout {
		return reqTimeout
	}
	return readTimeout
}

func (s *sourceState) loadPlaylist(ctx context.Context, m *Manifest, force, blocking, refreshAuth bool) (*hls.MediaPlaylist, *Manifest, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	prev, loadedAt := m.getPlaylist()
	if !force && prev != nil && time.Since(loadedAt) < 2*time.Second {
		return prev, m, nil
	}
	if ctx.Err() != nil {
		return nil, nil, ErrStopped
	}

	reqURL := m.URL
	block := blocking && prev != nil && m.Mode == chzzk.ModeLLHLS && prev.CanBlockReload && !prev.IsEndlist
	readTimeout := manifestReadTimeout(m, block, prev, s.cfg.RequestTimeout)
	if block {
		u, err := url.Parse(reqURL)
		if err == nil {
			q := u.Query()
			q.Set("_HLS_msn", strconv.FormatUint(prev.MediaSequence+uint64(len(prev.Segments)), 10))
			q.Set("_HLS_part", strconv.Itoa(len(prev.TrailingParts)))
			u.RawQuery = q.Encode()
			reqURL = u.String()
		}
	}

	raw, err := s.httpGetText(ctx, reqURL, readTimeout)
	if err != nil {
		var fe *FailureError
		status := 0
		if errors.As(err, &fe) {
			status = fe.Status
		}
		s.reportFailure("manifest", roleOf(m), err, nil, m)
		if refreshAuth && (status == http.StatusUnauthorized || status == http.StatusForbidden) {
			_ = s.refreshAPI(ctx, true)
			s.mu.Lock()
			s.lastDiscovery = time.Time{}
			s.mu.Unlock()
		}
		return nil, nil, err
	}

	pl, err := hls.Parse(raw, m.URL)
	if err != nil {
		fe := failErr("manifest parse failed", 0, "parse")
		s.reportFailure("manifest", roleOf(m), fe, nil, m)
		return nil, nil, fe
	}
	if pl.IsMaster {
		var matched *hls.Variant
		for i := range pl.Master.Variants {
			v := &pl.Master.Variants[i]
			if hls.MatchesVariant(*v, s.cfg.Rendition) {
				matched = v
				break
			}
		}
		if matched == nil {
			fe := failErr("rendition unavailable", 0, "unavailable")
			s.reportFailure("manifest", roleOf(m), fe, nil, m)
			return nil, nil, fe
		}
		child := s.addManifest(matched.URI, m.History, m.Mode, m.CDN, m.Probe)
		return s.loadPlaylist(ctx, child, force, false, refreshAuth)
	}
	if pl.Media.IFramesOnly || len(pl.Media.Segments) == 0 {
		fe := failErr("no complete segments", 0, "unavailable")
		s.reportFailure("manifest", roleOf(m), fe, nil, m)
		return nil, nil, fe
	}
	if r := hls.QualityFromURL(m.URL); r != "" && r != s.cfg.Rendition {
		fe := failErr("rendition mismatch", 0, "unavailable")
		s.reportFailure("manifest", roleOf(m), fe, nil, m)
		return nil, nil, fe
	}
	m.setPlaylist(pl.Media, time.Now())
	s.remember(m, pl.Media)
	return pl.Media, m, nil
}

func (s *sourceState) resolvePath(ctx context.Context, p SourcePath, force, refreshAuth bool) (*Manifest, *hls.MediaPlaylist, error) {
	m := s.addManifest(p.URL, p.History, p.Mode, p.CDN, p.Probe)
	pl, actual, err := s.loadPlaylist(ctx, m, force, false, refreshAuth)
	if err != nil {
		return nil, nil, err
	}
	return actual, pl, nil
}

func (s *sourceState) discover(ctx context.Context, force bool) error {
	if err := s.refreshAPI(ctx, force); err != nil {
		return err
	}
	s.mu.RLock()
	sinceDisc := time.Since(s.lastDiscovery)
	s.mu.RUnlock()
	if !force && sinceDisc < APIRefreshInterval {
		return nil
	}
	s.mu.Lock()
	s.lastDiscovery = time.Now()
	s.mu.Unlock()

	pending := s.getPaths()
	tried := make(map[string]struct{})
	for len(pending) > 0 && len(tried) < 32 {
		p := pending[0]
		pending = pending[1:]
		if p.History {
			continue
		}
		if _, ok := tried[p.URL]; ok {
			continue
		}
		tried[p.URL] = struct{}{}
		m, _, err := s.resolvePath(ctx, p, false, true)
		if err != nil {
			var fe *FailureError
			if errors.As(err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) {
				var refreshed []SourcePath
				for _, cand := range s.getPaths() {
					if _, seen := tried[cand.URL]; !seen {
						refreshed = append(refreshed, cand)
					}
				}
				pending = refreshed
			}
			continue
		}
		s.setPrimary(m)
		return nil
	}
	return nil
}

func (s *sourceState) remember(m *Manifest, pl *hls.MediaPlaylist) {
	if pl == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, seg := range pl.Segments {
		loc := LocatedSegment{
			Segment:   seg,
			Manifest:  m,
			LiveID:    s.cfg.LiveID,
			Rendition: s.cfg.Rendition,
		}
		key := fmt.Sprintf("%s|%d|%s|%v|%d", m.URL, seg.Num, tsPtr(seg.Date, seg.HasDate), seg.HasDiscID, seg.DiscontinuityID)
		found := false
		for i, it := range s.catalog {
			if it.key == key {
				s.catalog = append(append(s.catalog[:i], s.catalog[i+1:]...), catalogItem{key: key, seg: loc})
				found = true
				break
			}
		}
		if !found {
			s.catalog = append(s.catalog, catalogItem{key: key, seg: loc})
		}
	}
	var maxEnd time.Time
	for _, it := range s.catalog {
		if end, ok := it.seg.End(); ok && end.After(maxEnd) {
			maxEnd = end
		}
	}
	if !maxEnd.IsZero() {
		cutoff := maxEnd.Add(-120 * time.Second)
		kept := s.catalog[:0]
		for _, it := range s.catalog {
			if end, ok := it.seg.End(); ok && end.Before(cutoff) {
				continue
			}
			kept = append(kept, it)
		}
		s.catalog = kept
	}
	if len(s.catalog) > 2048 {
		s.catalog = s.catalog[len(s.catalog)-2048:]
	}
}

type manifestPlaylist struct {
	manifest *Manifest
	playlist *hls.MediaPlaylist
	segments []LocatedSegment
}

func (s *sourceState) retainedCandidates(group string, buffered []LocatedSegment) []manifestPlaylist {
	s.mu.RLock()
	items := make([]LocatedSegment, 0, len(buffered)+len(s.catalog))
	items = append(items, buffered...)
	for _, it := range s.catalog {
		items = append(items, it.seg)
	}
	s.mu.RUnlock()

	grouped := make(map[*Manifest][]LocatedSegment)
	var order []*Manifest
	for _, item := range items {
		if group == "korean" && item.Manifest.CDN == chzzk.CDNAkamai {
			continue
		}
		if group == "akamai" && item.Manifest.CDN != chzzk.CDNAkamai {
			continue
		}
		if _, ok := grouped[item.Manifest]; !ok {
			order = append(order, item.Manifest)
		}
		grouped[item.Manifest] = append(grouped[item.Manifest], item)
	}
	out := make([]manifestPlaylist, 0, len(order))
	for _, m := range order {
		segs := grouped[m]
		slices.SortFunc(segs, func(a, b LocatedSegment) int {
			if a.Segment.HasDate && b.Segment.HasDate {
				if c := a.Segment.Date.Compare(b.Segment.Date); c != 0 {
					return c
				}
			}
			if a.Segment.Num < b.Segment.Num {
				return -1
			}
			if a.Segment.Num > b.Segment.Num {
				return 1
			}
			return 0
		})
		out = append(out, manifestPlaylist{manifest: m, segments: segs})
	}
	return out
}

func (s *sourceState) candidates(ctx context.Context, refresh bool, group string, buffered []LocatedSegment) ([]manifestPlaylist, error) {
	out, _, _, err := s.collectCandidates(ctx, refresh, group, buffered, false)
	return out, err
}

func (s *sourceState) lookbackCandidates(ctx context.Context, buffered []LocatedSegment) ([]manifestPlaylist, int, []string, error) {
	return s.collectCandidates(ctx, false, "", buffered, true)
}

func (s *sourceState) collectCandidates(ctx context.Context, refresh bool, group string, buffered []LocatedSegment, skipUnvalidatedProbes bool) ([]manifestPlaylist, int, []string, error) {
	if refresh && s.shouldRefresh(RecoveryRefreshInterval) {
		if err := s.refreshAPI(ctx, true); errors.Is(err, ErrBroadcastChanged) {
			return nil, 0, nil, err
		}
	}
	var (
		out         []manifestPlaylist
		histCount   int
		histErrs    []string
		histErrSeen = make(map[string]struct{})
		seen        = make(map[*Manifest]struct{})
		tried       = make(map[string]struct{})
		pending     = s.getPaths()
		refreshed   = false
	)
	for _, p := range pending {
		if p.History && (group != "korean" || p.CDN != chzzk.CDNAkamai) && (group != "akamai" || p.CDN == chzzk.CDNAkamai) && !(skipUnvalidatedProbes && p.Probe) {
			histCount++
		}
	}
	recordHistErr := func(err error) {
		label := formatLookbackErr(err)
		if label == "" {
			return
		}
		if _, dup := histErrSeen[label]; dup || len(histErrs) >= 8 {
			return
		}
		histErrSeen[label] = struct{}{}
		histErrs = append(histErrs, label)
	}
	for len(pending) > 0 && len(tried) < 32 {
		p := pending[0]
		pending = pending[1:]
		if group == "korean" && p.CDN == chzzk.CDNAkamai {
			continue
		}
		if group == "akamai" && p.CDN != chzzk.CDNAkamai {
			continue
		}
		if skipUnvalidatedProbes && p.Probe {
			continue
		}
		key := p.URL + "|" + strconv.FormatBool(p.History) + "|" + p.Mode
		if _, ok := tried[key]; ok {
			continue
		}
		tried[key] = struct{}{}
		m, pl, err := s.resolvePath(ctx, p, refresh, true)
		if err != nil {
			if p.History {
				recordHistErr(err)
			}
			if s.isChanged() {
				return nil, histCount, histErrs, ErrBroadcastChanged
			}
			var fe *FailureError
			if !refreshed && errors.As(err, &fe) && (fe.Status == http.StatusUnauthorized || fe.Status == http.StatusForbidden) && !s.isEnded() && !s.isChanged() {
				refreshed = true
				for _, cand := range s.getPaths() {
					ck := cand.URL + "|" + strconv.FormatBool(cand.History) + "|" + cand.Mode
					if _, ok := tried[ck]; !ok {
						pending = append(pending, cand)
					}
				}
			}
			continue
		}
		if _, dup := seen[m]; dup {
			continue
		}
		seen[m] = struct{}{}
		segs := make([]LocatedSegment, len(pl.Segments))
		for i, seg := range pl.Segments {
			segs[i] = LocatedSegment{
				Segment:   seg,
				Manifest:  m,
				LiveID:    s.cfg.LiveID,
				Rendition: s.cfg.Rendition,
			}
		}
		out = append(out, manifestPlaylist{manifest: m, playlist: pl, segments: segs})
	}
	out = append(out, s.retainedCandidates(group, buffered)...)
	return out, histCount, histErrs, nil
}

func (s *sourceState) alternatives(ctx context.Context, target LocatedSegment, refresh bool, group string, buffered []LocatedSegment) ([]LocatedSegment, error) {
	cands, err := s.candidates(ctx, refresh, group, buffered)
	if err != nil {
		return nil, err
	}
	var alts []LocatedSegment
	for _, mp := range cands {
		for _, loc := range mp.segments {
			if (loc.Segment.URI == target.Segment.URI && loc.Manifest.Mode == target.Manifest.Mode) ||
				!inHistoryWindow(mp.manifest, mp.playlist, loc.Segment) ||
				!matchesSegment(target, loc) {
				continue
			}
			dup := false
			for _, existing := range alts {
				if existing.Segment.URI == loc.Segment.URI && existing.Manifest.Mode == loc.Manifest.Mode {
					dup = true
					break
				}
			}
			if !dup {
				alts = append(alts, loc)
			}
		}
	}
	return alts, nil
}

func (s *sourceState) between(prev, following LocatedSegment, cands []manifestPlaylist) ([]LocatedSegment, error) {
	prevEnd, prevOK := prev.End()
	if !prevOK || !following.Segment.HasDate {
		var segs []LocatedSegment
		for _, mp := range cands {
			if mp.manifest.URL != prev.Manifest.URL || mp.manifest.URL != following.Manifest.URL {
				continue
			}
			for _, loc := range mp.segments {
				if loc.Segment.Num > prev.Segment.Num && loc.Segment.Num < following.Segment.Num {
					segs = append(segs, loc)
				}
			}
		}
		slices.SortFunc(segs, func(a, b LocatedSegment) int {
			if a.Segment.Num < b.Segment.Num {
				return -1
			}
			if a.Segment.Num > b.Segment.Num {
				return 1
			}
			return 0
		})
		var chain []LocatedSegment
		expected := prev.Segment.Num + 1
		for _, seg := range segs {
			if seg.Segment.Num < expected {
				continue
			}
			if seg.Segment.Num != expected {
				return nil, failErr("sequence no longer available", 0, "unavailable")
			}
			chain = append(chain, seg)
			expected++
		}
		if expected != following.Segment.Num {
			return nil, failErr("sequence no longer available", 0, "unavailable")
		}
		return chain, nil
	}

	var chain []LocatedSegment
	pos := prevEnd
	for following.Segment.Date.Sub(pos) > TimeTolerance {
		var found *LocatedSegment
		for _, mp := range cands {
			for i := range mp.segments {
				loc := mp.segments[i]
				if !loc.Segment.HasDate || loc.Segment.Duration <= 0 {
					continue
				}
				diff := loc.Segment.Date.Sub(pos)
				if diff < 0 {
					diff = -diff
				}
				if diff <= TimeTolerance && inHistoryWindow(mp.manifest, mp.playlist, loc.Segment) {
					cand := loc
					found = &cand
					break
				}
			}
			if found != nil {
				break
			}
		}
		if found == nil {
			return nil, failErr("required interval no longer available", 0, "unavailable")
		}
		end, ok := found.End()
		if !ok || end.After(following.Segment.Date.Add(TimeTolerance)) {
			return nil, failErr("required interval no longer available", 0, "unavailable")
		}
		chain = append(chain, *found)
		pos = end
	}
	return chain, nil
}

func (s *sourceState) httpGetText(ctx context.Context, rawURL string, timeout time.Duration) (string, error) {
	data, err := s.httpBytes(ctx, rawURL, nil, timeout)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

func (s *sourceState) httpBytes(ctx context.Context, rawURL string, br *hls.ByteRange, timeout time.Duration) ([]byte, error) {
	if ctx.Err() != nil {
		return nil, ErrStopped
	}
	if timeout <= 0 {
		timeout = s.cfg.RequestTimeout
	}
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, failErr("invalid media URL", 0, "parse")
	}
	req.Header = chzzk.CommonHeaders()
	if br != nil {
		if !br.HasOff {
			return nil, failErr("implicit byte range unsupported", 0, "unavailable")
		}
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-%d", br.Offset, br.Offset+br.Length-1))
	}

	resp, err := s.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ErrStopped
		}
		return nil, failErr("media request failed", 0, classifyErr(err))
	}
	defer resp.Body.Close()

	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		cat := "http"
		msg := "http"
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			msg = "token"
		}
		return nil, failErr(msg, resp.StatusCode, cat)
	}
	if br != nil && resp.StatusCode != http.StatusPartialContent {
		return nil, failErr("byte range not honored", resp.StatusCode, "truncated")
	}

	buf := make([]byte, 0, 64*1024)
	tmp := make([]byte, 64*1024)
	for {
		n, rerr := resp.Body.Read(tmp)
		if n > 0 {
			if int64(len(buf)+n) > MaxMediaBytes {
				return nil, failErr("oversized media response", 0, "invalid_media")
			}
			buf = append(buf, tmp[:n]...)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			if ctx.Err() != nil {
				return nil, ErrStopped
			}
			return nil, failErr("incomplete HTTP response", 0, classifyErr(rerr))
		}
	}
	if cl := resp.ContentLength; cl >= 0 && resp.Header.Get("Content-Encoding") == "" && int64(len(buf)) != cl {
		return nil, failErr("incomplete HTTP response", 0, "truncated")
	}
	if br != nil && int64(len(buf)) != br.Length {
		return nil, failErr("incomplete byte range", 0, "truncated")
	}
	return buf, nil
}

func (s *sourceState) decrypt(ctx context.Context, data []byte, key *hls.Key, num uint64) ([]byte, error) {
	if key == nil || key.Method == "" || key.Method == "NONE" {
		return data, nil
	}
	if key.Method != "AES-128" || key.URI == "" {
		return nil, failErr("unsupported encryption", 0, "unavailable")
	}
	keyData, ok := s.keys.get(key.URI)
	if !ok {
		var err error
		keyData, err = s.httpBytes(ctx, key.URI, nil, s.cfg.RequestTimeout)
		if err != nil {
			return nil, err
		}
		s.keys.put(key.URI, keyData)
	}
	var iv []byte
	if key.IV != "" {
		var err error
		iv, err = media.ParseHexIV(key.IV)
		if err != nil {
			return nil, failErr("invalid encryption IV", 0, "invalid_media")
		}
	}
	plain, err := media.DecryptAES128(data, keyData, iv, num)
	if err != nil {
		return nil, failErr(err.Error(), 0, "invalid_media")
	}
	return plain, nil
}

func (s *sourceState) loadMap(ctx context.Context, loc LocatedSegment) ([]byte, error) {
	m := loc.Segment.Map
	if m == nil {
		return nil, nil
	}
	brKey := ""
	if m.ByteRange != nil {
		brKey = fmt.Sprintf("%d@%d", m.ByteRange.Length, m.ByteRange.Offset)
	}
	cacheKey := m.URI + "|" + brKey
	if cached, ok := s.maps.get(cacheKey); ok {
		return cached, nil
	}
	raw, err := s.httpBytes(ctx, m.URI, m.ByteRange, s.cfg.RequestTimeout)
	if err != nil {
		return nil, err
	}
	dec, err := s.decrypt(ctx, raw, m.Key, loc.Segment.Num)
	if err != nil {
		return nil, err
	}
	if err := media.Validate(dec, true); err != nil {
		return nil, failErr(err.Error(), 0, "invalid_media")
	}
	s.maps.put(cacheKey, dec)
	return dec, nil
}

func roleOf(m *Manifest) string {
	if m != nil && m.History {
		return "history"
	}
	return "current"
}
