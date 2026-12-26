package continuity

import (
	"context"
	"crypto/sha256"
	"errors"
	"net"
	"strings"
	"sync"
	"time"

	"chzzk-recorder/internal/buffer"
	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/hls"
	"chzzk-recorder/internal/report"
)

const (
	HedgeDelay              = 2 * time.Second
	LookbackHedgeDelay      = 6 * time.Second
	lookbackLagThreshold    = 30 * time.Second
	HistoryBudget           = 2 * time.Second
	RecoveryTimeout         = 90 * time.Second
	APIRefreshInterval      = 30 * time.Second
	RecoveryRefreshInterval = 5 * time.Second
	TimeTolerance           = 20 * time.Millisecond
	LookbackWindow          = 3600 * time.Second
	MaxMediaBytes           = buffer.MaxBytes
	DefaultRequestTimeout   = 15 * time.Second
)

var (
	ErrBroadcastEnded   = errors.New("broadcast ended")
	ErrBroadcastChanged = errors.New("broadcast changed")
	ErrStopped          = errors.New("stopped")
)

// FailureError classifies a segment/manifest/API failure without embedding signed URLs or secrets.
type FailureError struct {
	Message  string
	Status   int
	Category string
}

func (e *FailureError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	return e.Category
}

func failErr(msg string, status int, category string) *FailureError {
	return &FailureError{Message: msg, Status: status, Category: category}
}

func classifyErr(err error) string {
	if err == nil {
		return "unavailable"
	}
	var fe *FailureError
	if errors.As(err, &fe) && fe.Category != "" {
		return fe.Category
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return "timeout"
	}
	var dnsErr *net.DNSError
	if errors.As(err, &dnsErr) {
		return "dns"
	}
	lower := strings.ToLower(err.Error())
	switch {
	case strings.Contains(lower, "timeout") || strings.Contains(lower, "deadline exceeded"):
		return "timeout"
	case strings.Contains(lower, "tls") || strings.Contains(lower, "x509") || strings.Contains(lower, "certificate"):
		return "tls"
	case strings.Contains(lower, "unexpected eof") || strings.Contains(lower, "truncated") || strings.Contains(lower, "incomplete"):
		return "truncated"
	case strings.Contains(lower, "connection") || strings.Contains(lower, "connect"):
		return "connect"
	default:
		return "network"
	}
}

// ResumeState preserves continuity across output file boundaries/restarts.
type ResumeState struct {
	LiveID           int64
	Rendition        string
	From             time.Time
	HasFrom          bool
	AfterGap         bool
	RecoveryDeadline time.Time
	HasDeadline      bool
}

// Snapshot is returned by the live-detail refresh provider.
type Snapshot struct {
	LiveID            int64
	Paths             []SourcePath
	TimeMachineActive *bool
}

// SourcePath aliases chzzk.SourcePath fields without coupling continuity to HTTP config.
type SourcePath struct {
	URL     string
	History bool
	Mode    string
	CDN     string
	Probe   bool
}

// Priority orders sources: korean < unknown < akamai, live < history, llhls < hls.
func (p SourcePath) Priority() (int, int, int) {
	cdnRank := 2
	switch p.CDN {
	case "korean":
		cdnRank = 0
	case "unknown":
		cdnRank = 1
	}
	histRank := 0
	if p.History {
		histRank = 1
	}
	modeRank := 0
	if p.Mode != "llhls" {
		modeRank = 1
	}
	return cdnRank, histRank, modeRank
}

// Manifest tracks one resolved or entry playlist endpoint in the manifest pool.
type Manifest struct {
	URL       string
	History   bool
	Mode      string
	CDN       string
	Probe     bool
	Validated bool
	Buffered  bool

	mu       sync.Mutex // serializes network reloads for this manifest
	stateMu  sync.RWMutex
	playlist *hls.MediaPlaylist
	loadedAt time.Time
}

func (m *Manifest) getPlaylist() (*hls.MediaPlaylist, time.Time) {
	m.stateMu.RLock()
	defer m.stateMu.RUnlock()
	return m.playlist, m.loadedAt
}

func (m *Manifest) setPlaylist(pl *hls.MediaPlaylist, at time.Time) {
	m.stateMu.Lock()
	defer m.stateMu.Unlock()
	m.playlist = pl
	m.loadedAt = at
}

// LocatedSegment binds an HLS segment to its manifest, broadcast, and rendition identity.
type LocatedSegment struct {
	Segment   hls.Segment
	Manifest  *Manifest
	LiveID    int64
	Rendition string
	BufferRow *buffer.Row
}

// End returns the segment end timestamp when present.
func (l LocatedSegment) End() (time.Time, bool) {
	return l.Segment.End()
}

// Download holds validated initialization and media bytes ready for ordered delivery.
type Download struct {
	Located   LocatedSegment
	Init      []byte
	Media     []byte
	Mode      string
	BufferRow *buffer.Row
}

// Result reports why Run stopped.
type Result struct {
	Boundary         bool
	Reason           string
	Resume           *ResumeState
	BytesWritten     int64
	SegmentsWritten  int64
	SelectedRendition string
	SelectedCDN      string
	SelectedMode     string
	Ended            bool
	Changed          bool
}

// Config configures one continuity streaming attempt.
type Config struct {
	LiveID            int64
	Rendition         string
	InitialURL        string
	InitialMode       string
	InitialCDN        string
	Paths             []SourcePath
	TimeMachineActive *bool
	Lookback          time.Duration
	Resume            *ResumeState
	Threads           int
	RequestTimeout    time.Duration
	Proxy             chzzk.ProxyConfig
	BufferDir         string
	Provider          func(ctx context.Context) (*Snapshot, error)
	OnEvent           func(ev report.Event)
	OnLog             func(level, msg string)
	OnBytes           func(n int64)
}

func hashBytes(b []byte) [32]byte {
	return sha256.Sum256(b)
}

func matchesSegment(a, b LocatedSegment) bool {
	if a.LiveID != b.LiveID || a.Rendition != b.Rendition {
		return false
	}
	if !a.Segment.HasDate || !b.Segment.HasDate {
		return a.Manifest.URL == b.Manifest.URL && a.Segment.Num == b.Segment.Num
	}
	dt := a.Segment.Date.Sub(b.Segment.Date).Seconds()
	if dt < 0 {
		dt = -dt
	}
	dd := a.Segment.Duration - b.Segment.Duration
	if dd < 0 {
		dd = -dd
	}
	if dt > TimeTolerance.Seconds() || dd > TimeTolerance.Seconds() {
		return false
	}
	if a.Segment.Discontinuity != b.Segment.Discontinuity {
		return false
	}
	if a.Segment.HasDiscID && b.Segment.HasDiscID && a.Segment.DiscontinuityID != b.Segment.DiscontinuityID {
		return false
	}
	return true
}

func inHistoryWindow(m *Manifest, pl *hls.MediaPlaylist, seg hls.Segment) bool {
	if !m.History || pl == nil || len(pl.Segments) == 0 {
		return true
	}
	latest := pl.Segments[len(pl.Segments)-1]
	latestEnd, ok := latest.End()
	if !ok || !seg.HasDate {
		return false
	}
	return latestEnd.Sub(seg.Date) <= LookbackWindow+TimeTolerance
}

func tsPtr(t time.Time, ok bool) string {
	if !ok || t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func boolPtr(v bool) *bool {
	return &v
}

func intPtr(v int) *int {
	return &v
}

func uint64Ptr(v uint64) *uint64 {
	return &v
}

func floatPtr(v float64) *float64 {
	return &v
}
