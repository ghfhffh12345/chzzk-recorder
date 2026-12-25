package buffer

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sync"
	"time"
)

const (
	MaxBytes   int64   = 256 * 1024 * 1024
	MaxSeconds float64 = 120.0
	MaxCount           = 2048
)

var (
	ownedNamePattern = regexp.MustCompile(`^(?:[0-9a-f]{64}\.(?:json|bin)|[0-9a-f]{32}\.part)$`)
	sha256Pattern    = regexp.MustCompile(`^[0-9a-f]{64}$`)
)

// FullError reports why a segment could not be stored in the bounded buffer.
type FullError struct {
	Reason string
}

func (e *FullError) Error() string {
	return "media buffer full: " + e.Reason
}

// Row holds metadata for one validated, disk-buffered segment.
type Row struct {
	Version         int     `json:"version"`
	LiveID          int64   `json:"live_id"`
	Rendition       string  `json:"rendition"`
	At              string  `json:"at"`
	Duration        float64 `json:"duration"`
	Number          uint64  `json:"number"`
	Discontinuity   bool    `json:"discontinuity"`
	DiscontinuityID *int    `json:"discontinuity_id"`
	CDN             string  `json:"cdn"`
	Mode            string  `json:"mode"`
	InitSize        int     `json:"init_size"`
	Size            int64   `json:"size"`
	SHA256          string  `json:"sha256"`
	Key             string  `json:"key"`
}

// EndTime parses At + Duration.
func (r Row) EndTime() (time.Time, error) {
	t, err := time.Parse(time.RFC3339Nano, r.At)
	if err != nil {
		return time.Time{}, err
	}
	return t.Add(time.Duration(r.Duration * float64(time.Second))), nil
}

// MediaBuffer is a bounded, session-owned disk store for validated segments.
type MediaBuffer struct {
	root        string
	liveID      int64
	rendition   string
	maxBytes    int64
	maxSeconds  float64
	mu          sync.RWMutex
	rows        map[string]Row
	used        int64
	cutoff      time.Time
	hasCutoff   bool
	pendingFrom time.Time
	hasPending  bool
	byteFull    bool
}

// New opens or initializes a buffer directory for one liveId/rendition session.
func New(dir string, liveID int64, rendition string, maxBytes int64, maxSeconds float64) (*MediaBuffer, error) {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("buffer directory unavailable")
	}
	if maxBytes <= 0 {
		maxBytes = MaxBytes
	}
	if maxSeconds <= 0 {
		maxSeconds = MaxSeconds
	}
	b := &MediaBuffer{
		root:       dir,
		liveID:     liveID,
		rendition:  rendition,
		maxBytes:   maxBytes,
		maxSeconds: maxSeconds,
		rows:       make(map[string]Row),
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !ownedNamePattern.MatchString(name) {
			continue
		}
		path := filepath.Join(dir, name)
		fi, err := os.Lstat(path)
		if err != nil || fi.Mode()&os.ModeSymlink != 0 {
			continue
		}
		ext := filepath.Ext(name)
		if ext == ".part" {
			_ = os.Remove(path)
			continue
		}
		if ext == ".json" {
			key := name[:len(name)-len(ext)]
			if fi.Size() > 4096 {
				b.removeLocked(key)
				continue
			}
			raw, err := os.ReadFile(path)
			if err != nil {
				b.removeLocked(key)
				continue
			}
			var row Row
			if err := json.Unmarshal(raw, &row); err != nil || b.validateRow(row, key) != nil {
				b.removeLocked(key)
				continue
			}
			if row.LiveID != liveID || row.Rendition != rendition {
				b.removeLocked(key)
				continue
			}
			pinfo, err := os.Lstat(filepath.Join(dir, key+".bin"))
			if err != nil || pinfo.Mode()&os.ModeSymlink != 0 || pinfo.Size() != row.Size {
				b.removeLocked(key)
				continue
			}
			b.rows[key] = row
		}
	}
	// Remove orphan .bin files.
	entries, err = os.ReadDir(dir)
	if err == nil {
		for _, entry := range entries {
			name := entry.Name()
			if !ownedNamePattern.MatchString(name) {
				continue
			}
			path := filepath.Join(dir, name)
			fi, err := os.Lstat(path)
			if err != nil || fi.Mode()&os.ModeSymlink != 0 {
				continue
			}
			if filepath.Ext(name) == ".bin" {
				key := name[:len(name)-4]
				if _, ok := b.rows[key]; !ok {
					_ = os.Remove(path)
					continue
				}
			}
			b.used += fi.Size()
		}
	}
	for b.used > b.maxBytes && len(b.rows) > 0 {
		var newestKey, newestAt string
		for k, r := range b.rows {
			if newestKey == "" || r.At > newestAt {
				newestKey, newestAt = k, r.At
			}
		}
		b.removeLocked(newestKey)
	}
	return b, nil
}

func (b *MediaBuffer) validateRow(row Row, key string) error {
	if row.Version != 1 || row.Key != key || !sha256Pattern.MatchString(row.SHA256) {
		return errors.New("invalid identity")
	}
	if len(row.Rendition) > 32 {
		return errors.New("invalid rendition")
	}
	if row.CDN != "korean" && row.CDN != "akamai" && row.CDN != "unknown" {
		return errors.New("invalid cdn")
	}
	if row.Mode != "hls" && row.Mode != "llhls" {
		return errors.New("invalid mode")
	}
	if row.DiscontinuityID != nil && *row.DiscontinuityID < 0 {
		return errors.New("invalid discontinuity")
	}
	if math.IsNaN(row.Duration) || math.IsInf(row.Duration, 0) || row.Duration <= 0 || row.Duration > b.maxSeconds {
		return errors.New("invalid duration")
	}
	if row.Size <= 0 || row.Size > b.maxBytes || row.InitSize < 0 || int64(row.InitSize) >= row.Size {
		return errors.New("invalid size")
	}
	if len(row.At) > 40 {
		return errors.New("invalid timestamp")
	}
	if _, err := time.Parse(time.RFC3339Nano, row.At); err != nil {
		return errors.New("invalid timestamp")
	}
	return nil
}

// Used returns the approximate disk bytes occupied by buffered entries.
func (b *MediaBuffer) Used() int64 {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.used
}

// Entries returns all rows sorted chronologically by segment start time.
func (b *MediaBuffer) Entries() []Row {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]Row, 0, len(b.rows))
	for _, r := range b.rows {
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b Row) int {
		at, errA := time.Parse(time.RFC3339Nano, a.At)
		bt, errB := time.Parse(time.RFC3339Nano, b.At)
		if errA != nil || errB != nil {
			return 0
		}
		return at.Compare(bt)
	})
	return out
}

// CanStore reports whether a segment at time at with duration can be buffered.
func (b *MediaBuffer) CanStore(at time.Time, duration float64) bool {
	return b.RejectionReason(at, duration) == ""
}

// RejectionReason returns "" if storable or a bounded reason string otherwise.
func (b *MediaBuffer) RejectionReason(at time.Time, duration float64) string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return b.rejectionReasonLocked(at, duration)
}

func (b *MediaBuffer) rejectionReasonLocked(at time.Time, duration float64) string {
	if at.IsZero() {
		return "already_output"
	}
	end := at.Add(time.Duration(duration * float64(time.Second)))
	if b.hasCutoff && !end.After(b.cutoff) {
		return "already_output"
	}
	first := at
	for _, row := range b.rows {
		if t, err := time.Parse(time.RFC3339Nano, row.At); err == nil && t.Before(first) {
			first = t
		}
	}
	if b.hasPending && b.pendingFrom.Before(first) {
		first = b.pendingFrom
	}
	if end.Sub(first).Seconds() > b.maxSeconds {
		return "time_limit"
	}
	if b.used >= b.maxBytes || b.byteFull {
		return "byte_limit"
	}
	if len(b.rows) >= MaxCount {
		return "count_limit"
	}
	return ""
}

// NotePending updates the earliest pending segment timestamp for window bounding.
func (b *MediaBuffer) NotePending(at time.Time) {
	if at.IsZero() {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.hasCutoff && at.Before(b.cutoff) {
		return
	}
	if !b.hasPending || at.Before(b.pendingFrom) {
		b.pendingFrom = at
		b.hasPending = true
	}
}

// Store atomically writes validated init and media bytes into the buffer.
func (b *MediaBuffer) Store(at time.Time, duration float64, num uint64, disc bool, discID *int, cdn, mode string, initData, mediaData []byte) (Row, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	if reason := b.rejectionReasonLocked(at, duration); reason != "" {
		return Row{}, &FullError{Reason: reason}
	}
	digest := mediaDigest(initData, mediaData)
	atStr := at.UTC().Format(time.RFC3339Nano)
	keyInput, _ := json.Marshal([]any{b.liveID, b.rendition, atStr, duration, discID, digest})
	keySum := sha256.Sum256(keyInput)
	key := hex.EncodeToString(keySum[:])
	if existing, ok := b.rows[key]; ok {
		return existing, nil
	}
	row := Row{
		Version:         1,
		LiveID:          b.liveID,
		Rendition:       b.rendition,
		At:              atStr,
		Duration:        duration,
		Number:          num,
		Discontinuity:   disc,
		DiscontinuityID: discID,
		CDN:             cdn,
		Mode:            mode,
		InitSize:        len(initData),
		Size:            int64(len(initData) + len(mediaData)),
		SHA256:          digest,
		Key:             key,
	}
	if err := b.validateRow(row, key); err != nil {
		return Row{}, err
	}
	encoded, err := json.Marshal(row)
	if err != nil {
		return Row{}, err
	}
	reservation := row.Size + int64(len(encoded))
	if b.used+reservation > b.maxBytes {
		b.byteFull = true
		return Row{}, &FullError{Reason: "byte_limit"}
	}
	b.used += reservation

	partBin := filepath.Join(b.root, randomHex16()+".part")
	partMeta := filepath.Join(b.root, randomHex16()+".part")
	finalBin := filepath.Join(b.root, key+".bin")
	finalMeta := filepath.Join(b.root, key+".json")
	cleanup := func() {
		b.used -= reservation
		_ = os.Remove(partBin)
		_ = os.Remove(partMeta)
		_ = os.Remove(finalBin)
		_ = os.Remove(finalMeta)
	}

	if err := writeTwo(partBin, initData, mediaData); err != nil {
		cleanup()
		return Row{}, err
	}
	if err := os.WriteFile(partMeta, encoded, 0o600); err != nil {
		cleanup()
		return Row{}, err
	}
	if err := os.Rename(partBin, finalBin); err != nil {
		cleanup()
		return Row{}, err
	}
	if err := os.Rename(partMeta, finalMeta); err != nil {
		cleanup()
		return Row{}, err
	}
	b.rows[key] = row
	return row, nil
}

// Load reads and integrity-checks a buffered segment payload.
func (b *MediaBuffer) Load(row Row) (initData, mediaData []byte, err error) {
	b.mu.RLock()
	defer b.mu.RUnlock()
	if err := b.validateRow(row, row.Key); err != nil {
		return nil, nil, err
	}
	path := filepath.Join(b.root, row.Key+".bin")
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSymlink != 0 || fi.Size() != row.Size {
		return nil, nil, errors.New("incomplete buffered media")
	}
	payload, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	if int64(len(payload)) != row.Size {
		return nil, nil, errors.New("incomplete buffered media")
	}
	initData = payload[:row.InitSize]
	mediaData = payload[row.InitSize:]
	if mediaDigest(initData, mediaData) != row.SHA256 {
		return nil, nil, errors.New("corrupt buffered media")
	}
	return initData, mediaData, nil
}

// Remove deletes one buffered entry and reclaims its disk accounting.
func (b *MediaBuffer) Remove(key string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.removeLocked(key)
}

func (b *MediaBuffer) removeLocked(key string) {
	delete(b.rows, key)
	for _, ext := range []string{".json", ".bin"} {
		p := filepath.Join(b.root, key+ext)
		if fi, err := os.Lstat(p); err == nil {
			_ = os.Remove(p)
			b.used -= fi.Size()
			if b.used < 0 {
				b.used = 0
			}
			b.byteFull = false
		}
	}
}

// DiscardBefore advances the output cutoff and deletes buffered segments ending at or before end.
func (b *MediaBuffer) DiscardBefore(end time.Time) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.hasCutoff || end.After(b.cutoff) {
		b.cutoff = end
		b.hasCutoff = true
	}
	b.pendingFrom = b.cutoff
	b.hasPending = true
	b.byteFull = false
	for k, row := range b.rows {
		rowEnd, err := row.EndTime()
		if err != nil || !rowEnd.After(b.cutoff) {
			b.removeLocked(k)
		}
	}
}

func mediaDigest(initData, mediaData []byte) string {
	h := sha256.New()
	h.Write(initData)
	h.Write(mediaData)
	return hex.EncodeToString(h.Sum(nil))
}

func randomHex16() string {
	var buf [16]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}

func writeTwo(path string, a, b []byte) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(a); err != nil {
		_ = f.Close()
		return err
	}
	if _, err := f.Write(b); err != nil {
		_ = f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return nil
}

// String implements fmt.Stringer without leaking paths.
func (b *MediaBuffer) String() string {
	b.mu.RLock()
	defer b.mu.RUnlock()
	return fmt.Sprintf("MediaBuffer{rows=%d, used=%d}", len(b.rows), b.used)
}
