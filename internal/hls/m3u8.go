package hls

import (
	"fmt"
	"math"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

var (
	attrPattern    = regexp.MustCompile(`([A-Z0-9-]+)=("[^"]*"|[^,]*)`)
	qualityPattern = regexp.MustCompile(`^\d+p(?:\d+)?(?:-hevc)?$`)
	reqQualPattern = regexp.MustCompile(`^(\d+)p(?:(\d+(?:\.\d+)?))?$`)
)

// ByteRange represents an HLS byte range (length@offset).
type ByteRange struct {
	Length int64
	Offset int64
	HasOff bool
}

// Map describes an #EXT-X-MAP initialization segment.
type Map struct {
	URI       string
	ByteRange *ByteRange
	Key       *Key
}

// Key describes an #EXT-X-KEY encryption directive.
type Key struct {
	Method string
	URI    string
	IV     string
}

// Part describes an LL-HLS #EXT-X-PART partial segment.
type Part struct {
	URI       string
	Duration  float64
	ByteRange *ByteRange
	Gap       bool
	Map       *Map
	Key       *Key
}

// Segment describes a complete media playlist segment.
type Segment struct {
	Num             uint64
	URI             string
	Duration        float64
	Date            time.Time
	HasDate         bool
	Discontinuity   bool
	DiscontinuityID int
	HasDiscID       bool
	ByteRange       *ByteRange
	Map             *Map
	Key             *Key
	Parts           []Part
}

// End returns the segment's end timestamp when HasDate is true.
func (s Segment) End() (time.Time, bool) {
	if !s.HasDate {
		return time.Time{}, false
	}
	return s.Date.Add(time.Duration(s.Duration * float64(time.Second))), true
}

// Variant describes an #EXT-X-STREAM-INF entry from a master playlist.
type Variant struct {
	URI       string
	Bandwidth int64
	Width     int
	Height    int
	FrameRate float64
	Codecs    []string
	Name      string
	Rendition string
}

// MasterPlaylist represents a parsed multivariant HLS playlist.
type MasterPlaylist struct {
	URI      string
	Variants []Variant
}

// MediaPlaylist represents a parsed HLS or LL-HLS media playlist.
type MediaPlaylist struct {
	URI                   string
	MediaSequence         uint64
	TargetDuration        float64
	PartTarget            float64
	DiscontinuitySequence int
	HasDiscSequence       bool
	CanBlockReload        bool
	IsEndlist             bool
	IFramesOnly           bool
	Segments              []Segment
	TrailingParts         []Part
}

// Playlist holds either a master or media playlist result.
type Playlist struct {
	IsMaster bool
	Master   *MasterPlaylist
	Media    *MediaPlaylist
}

// Parse parses an HLS/LL-HLS master or media playlist against baseURI.
func Parse(data, baseURI string) (*Playlist, error) {
	base, err := url.Parse(baseURI)
	if err != nil {
		return nil, fmt.Errorf("invalid base URI: %w", err)
	}
	resolve := func(ref string) (string, error) {
		u, err := url.Parse(strings.TrimSpace(ref))
		if err != nil {
			return "", err
		}
		return base.ResolveReference(u).String(), nil
	}

	lines := strings.Split(strings.ReplaceAll(data, "\r\n", "\n"), "\n")
	isMaster := false
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			isMaster = true
			break
		}
	}
	if isMaster {
		master, err := parseMaster(lines, baseURI, resolve)
		if err != nil {
			return nil, err
		}
		return &Playlist{IsMaster: true, Master: master}, nil
	}
	media, err := parseMedia(lines, baseURI, resolve)
	if err != nil {
		return nil, err
	}
	return &Playlist{IsMaster: false, Media: media}, nil
}

func parseMaster(lines []string, baseURI string, resolve func(string) (string, error)) (*MasterPlaylist, error) {
	master := &MasterPlaylist{URI: baseURI}
	var pending *Variant
	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-STREAM-INF:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-STREAM-INF:"))
			v := &Variant{Name: attrs["NAME"]}
			if bw, err := strconv.ParseInt(attrs["BANDWIDTH"], 10, 64); err == nil {
				v.Bandwidth = bw
			}
			if res, ok := attrs["RESOLUTION"]; ok {
				if wStr, hStr, found := strings.Cut(strings.ToLower(res), "x"); found {
					v.Width, _ = strconv.Atoi(wStr)
					v.Height, _ = strconv.Atoi(hStr)
				}
			}
			if fr, err := strconv.ParseFloat(attrs["FRAME-RATE"], 64); err == nil && isFinite(fr) {
				v.FrameRate = fr
			}
			if codecs, ok := attrs["CODECS"]; ok {
				for _, c := range strings.Split(codecs, ",") {
					c = strings.TrimSpace(c)
					if c != "" {
						v.Codecs = append(v.Codecs, c)
					}
				}
			}
			pending = v
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if pending != nil {
			uri, err := resolve(line)
			if err != nil {
				return nil, err
			}
			pending.URI = uri
			pending.Rendition = QualityFromURL(uri)
			master.Variants = append(master.Variants, *pending)
			pending = nil
		}
	}
	return master, nil
}

func parseMedia(lines []string, baseURI string, resolve func(string) (string, error)) (*MediaPlaylist, error) {
	pl := &MediaPlaylist{URI: baseURI}
	var (
		curMap        *Map
		curKey        *Key
		curDate       time.Time
		hasCurDate    bool
		curDisc       bool
		curDuration   float64
		hasDuration   bool
		curByteRange  *ByteRange
		lastRangeEnd  = make(map[string]int64)
		pendingParts  []Part
		discCount     int
		nextSeq       uint64
		seqInitialized bool
	)

	applyByteRange := func(uri string, br *ByteRange) *ByteRange {
		if br == nil {
			return nil
		}
		out := *br
		if !out.HasOff {
			out.Offset = lastRangeEnd[uri]
			out.HasOff = true
		}
		lastRangeEnd[uri] = out.Offset + out.Length
		return &out
	}

	for _, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MEDIA-SEQUENCE:") {
			val := strings.TrimPrefix(line, "#EXT-X-MEDIA-SEQUENCE:")
			n, err := strconv.ParseUint(strings.TrimSpace(val), 10, 64)
			if err != nil {
				return nil, fmt.Errorf("invalid media sequence: %w", err)
			}
			pl.MediaSequence = n
			nextSeq = n
			seqInitialized = true
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-TARGETDURATION:") {
			val := strings.TrimPrefix(line, "#EXT-X-TARGETDURATION:")
			if f, err := strconv.ParseFloat(strings.TrimSpace(val), 64); err == nil && isFinite(f) && f > 0 {
				pl.TargetDuration = f
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:") {
			val := strings.TrimPrefix(line, "#EXT-X-DISCONTINUITY-SEQUENCE:")
			if n, err := strconv.Atoi(strings.TrimSpace(val)); err == nil && n >= 0 {
				pl.DiscontinuitySequence = n
				pl.HasDiscSequence = true
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-PART-INF:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-PART-INF:"))
			if pt, err := strconv.ParseFloat(attrs["PART-TARGET"], 64); err == nil && isFinite(pt) && pt > 0 {
				pl.PartTarget = pt
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-SERVER-CONTROL:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-SERVER-CONTROL:"))
			pl.CanBlockReload = attrs["CAN-BLOCK-RELOAD"] == "YES"
			continue
		}
		if line == "#EXT-X-ENDLIST" {
			pl.IsEndlist = true
			continue
		}
		if line == "#EXT-X-I-FRAMES-ONLY" {
			pl.IFramesOnly = true
			continue
		}
		if line == "#EXT-X-DISCONTINUITY" {
			curDisc = true
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-MAP:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-MAP:"))
			uri, err := resolve(attrs["URI"])
			if err != nil {
				return nil, fmt.Errorf("invalid EXT-X-MAP URI: %w", err)
			}
			br, err := parseByteRange(attrs["BYTERANGE"])
			if err != nil {
				return nil, err
			}
			m := &Map{URI: uri, ByteRange: br, Key: curKey}
			if m.ByteRange != nil && !m.ByteRange.HasOff {
				m.ByteRange.Offset = 0
				m.ByteRange.HasOff = true
			}
			curMap = m
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-KEY:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-KEY:"))
			method := attrs["METHOD"]
			if method == "" || method == "NONE" {
				curKey = nil
				continue
			}
			uri := ""
			if u := attrs["URI"]; u != "" {
				var err error
				uri, err = resolve(u)
				if err != nil {
					return nil, fmt.Errorf("invalid EXT-X-KEY URI: %w", err)
				}
			}
			curKey = &Key{Method: method, URI: uri, IV: attrs["IV"]}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:") {
			val := strings.TrimSpace(strings.TrimPrefix(line, "#EXT-X-PROGRAM-DATE-TIME:"))
			if t, err := parseISOTime(val); err == nil {
				curDate = t
				hasCurDate = true
			}
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-BYTERANGE:") {
			br, err := parseByteRange(strings.TrimPrefix(line, "#EXT-X-BYTERANGE:"))
			if err != nil {
				return nil, err
			}
			curByteRange = br
			continue
		}
		if strings.HasPrefix(line, "#EXT-X-PART:") {
			attrs := parseAttributes(strings.TrimPrefix(line, "#EXT-X-PART:"))
			dur, err := strconv.ParseFloat(attrs["DURATION"], 64)
			if err != nil || !isFinite(dur) || dur <= 0 {
				return nil, fmt.Errorf("invalid partial segment duration")
			}
			rawURI := attrs["URI"]
			if rawURI == "" {
				return nil, fmt.Errorf("missing partial segment URI")
			}
			uri, err := resolve(rawURI)
			if err != nil {
				return nil, err
			}
			br, err := parseByteRange(attrs["BYTERANGE"])
			if err != nil {
				return nil, err
			}
			br = applyByteRange(uri, br)
			pendingParts = append(pendingParts, Part{
				URI:       uri,
				Duration:  dur,
				ByteRange: br,
				Gap:       attrs["GAP"] == "YES",
				Map:       curMap,
				Key:       curKey,
			})
			continue
		}
		if strings.HasPrefix(line, "#EXTINF:") {
			val := strings.TrimPrefix(line, "#EXTINF:")
			durStr, _, _ := strings.Cut(val, ",")
			dur, err := strconv.ParseFloat(strings.TrimSpace(durStr), 64)
			if err != nil || !isFinite(dur) || dur < 0 {
				return nil, fmt.Errorf("invalid EXTINF duration %q", durStr)
			}
			curDuration = dur
			hasDuration = true
			continue
		}
		if strings.HasPrefix(line, "#") {
			continue
		}
		if !hasDuration {
			continue
		}
		if !seqInitialized {
			seqInitialized = true
			nextSeq = 0
		}
		uri, err := resolve(line)
		if err != nil {
			return nil, err
		}
		br := applyByteRange(uri, curByteRange)
		seg := Segment{
			Num:           nextSeq,
			URI:           uri,
			Duration:      curDuration,
			Discontinuity: curDisc,
			ByteRange:     br,
			Map:           curMap,
			Key:           curKey,
			Parts:         pendingParts,
		}
		if hasCurDate {
			seg.Date = curDate
			seg.HasDate = true
		} else if len(pl.Segments) > 0 && !curDisc {
			prev := pl.Segments[len(pl.Segments)-1]
			if prev.HasDate {
				seg.Date = prev.Date.Add(time.Duration(prev.Duration * float64(time.Second)))
				seg.HasDate = true
			}
		}
		if curDisc {
			discCount++
		}
		if pl.HasDiscSequence {
			seg.DiscontinuityID = pl.DiscontinuitySequence + discCount
			seg.HasDiscID = true
		}

		pl.Segments = append(pl.Segments, seg)
		nextSeq++
		curDuration = 0
		hasDuration = false
		curDate = time.Time{}
		hasCurDate = false
		curDisc = false
		curByteRange = nil
		pendingParts = nil
	}

	pl.TrailingParts = pendingParts
	return pl, nil
}

func isFinite(v float64) bool {
	return !math.IsNaN(v) && !math.IsInf(v, 0)
}

func parseAttributes(s string) map[string]string {
	attrs := make(map[string]string)
	for _, m := range attrPattern.FindAllStringSubmatch(s, -1) {
		val := m[2]
		if len(val) >= 2 && val[0] == '"' && val[len(val)-1] == '"' {
			val = val[1 : len(val)-1]
		}
		attrs[m[1]] = val
	}
	return attrs
}

func parseByteRange(raw string) (*ByteRange, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, nil
	}
	lenStr, offStr, hasOff := strings.Cut(raw, "@")
	length, err := strconv.ParseInt(lenStr, 10, 64)
	if err != nil || length <= 0 {
		return nil, fmt.Errorf("invalid BYTERANGE %q", raw)
	}
	br := &ByteRange{Length: length}
	if hasOff {
		off, err := strconv.ParseInt(offStr, 10, 64)
		if err != nil || off < 0 {
			return nil, fmt.Errorf("invalid BYTERANGE offset %q", raw)
		}
		br.Offset = off
		br.HasOff = true
	}
	return br, nil
}

func parseISOTime(raw string) (time.Time, error) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02T15:04:05.999999999-0700", "2006-01-02T15:04:05-0700"} {
		if t, err := time.Parse(layout, raw); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("invalid timestamp %q", raw)
}

// QualityFromURL extracts the CHZZK rendition label (e.g. 1080p60, 1080p60-hevc) from URL path segments.
func QualityFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(u.Path, "/") {
		if qualityPattern.MatchString(part) {
			return part
		}
	}
	return ""
}

// MatchesVariant verifies that a master variant matches the expected rendition and codec family.
// CHZZK can share display names between AVC and HEVC, so conflicting codec metadata is rejected.
func MatchesVariant(v Variant, rendition string) bool {
	if rendition == "" {
		return false
	}
	if v.Rendition != "" {
		if v.Rendition != rendition {
			return false
		}
	} else if VariantLabel(v) != rendition {
		return false
	}
	for _, codec := range v.Codecs {
		family, _, _ := strings.Cut(strings.ToLower(strings.TrimSpace(codec)), ".")
		switch family {
		case "hvc1", "hev1":
			return strings.HasSuffix(rendition, "-hevc")
		case "avc1", "avc3":
			return !strings.HasSuffix(rendition, "-hevc")
		}
	}
	return true
}

// VariantLabel returns a human-readable quality label for a variant.
func VariantLabel(v Variant) string {
	if v.Rendition != "" {
		return v.Rendition
	}
	if v.Height > 0 {
		if v.FrameRate > 30.5 {
			return fmt.Sprintf("%dp%d", v.Height, int(math.Round(v.FrameRate)))
		}
		return fmt.Sprintf("%dp", v.Height)
	}
	if v.Name != "" {
		return v.Name
	}
	return "unknown"
}

// SelectVariant picks the highest-quality video variant (when quality is "" or "best")
// or the closest matching requested quality (e.g. "1080p60", "720p60", "720p", "480p", "360p", "144p").
func SelectVariant(variants []Variant, quality string) (Variant, bool) {
	// Filter to video variants when any exist; ignore audio-only tracks when selecting video.
	video := make([]Variant, 0, len(variants))
	for _, v := range variants {
		if v.Height > 0 || v.Width > 0 || qualityPattern.MatchString(v.Rendition) {
			video = append(video, v)
		}
	}
	if len(video) == 0 {
		return Variant{}, false
	}

	q := strings.ToLower(strings.TrimSpace(quality))
	if q == "" || q == "best" {
		best := slices.MaxFunc(video, compareVariantQuality)
		return best, true
	}

	// Exact rendition label match first (e.g. "1080p60-hevc").
	for _, v := range video {
		if strings.EqualFold(v.Rendition, q) {
			return v, true
		}
	}

	m := reqQualPattern.FindStringSubmatch(q)
	if len(m) == 0 {
		best := slices.MaxFunc(video, compareVariantQuality)
		return best, true
	}
	targetH, _ := strconv.Atoi(m[1])
	var targetFPS float64
	if m[2] != "" {
		targetFPS, _ = strconv.ParseFloat(m[2], 64)
	}

	effectiveFPS := func(v Variant) float64 {
		if v.FrameRate > 0 {
			return v.FrameRate
		}
		if sm := reqQualPattern.FindStringSubmatch(strings.TrimSuffix(v.Rendition, "-hevc")); len(sm) >= 3 && sm[2] != "" {
			if f, err := strconv.ParseFloat(sm[2], 64); err == nil {
				return f
			}
		}
		return 30
	}

	var sameH, larger []Variant
	for _, v := range video {
		h := v.Height
		if h == 0 {
			if sm := reqQualPattern.FindStringSubmatch(strings.TrimSuffix(v.Rendition, "-hevc")); len(sm) >= 2 {
				h, _ = strconv.Atoi(sm[1])
			}
		}
		if h == targetH {
			sameH = append(sameH, v)
		} else if h > targetH {
			larger = append(larger, v)
		}
	}
	if len(sameH) > 0 {
		return slices.MinFunc(sameH, func(a, b Variant) int {
			af, bf := effectiveFPS(a), effectiveFPS(b)
			if targetFPS > 0 {
				ad, bd := math.Abs(af-targetFPS), math.Abs(bf-targetFPS)
				if ad != bd {
					if ad < bd {
						return -1
					}
					return 1
				}
			} else if af != bf {
				if af > bf {
					return -1
				}
				return 1
			}
			// Prefer higher bandwidth on tie.
			if a.Bandwidth != b.Bandwidth {
				if a.Bandwidth > b.Bandwidth {
					return -1
				}
				return 1
			}
			return 0
		}), true
	}
	if len(larger) > 0 {
		return slices.MinFunc(larger, func(a, b Variant) int {
			if a.Height != b.Height {
				return a.Height - b.Height
			}
			af, bf := effectiveFPS(a), effectiveFPS(b)
			if af != bf {
				if af > bf {
					return -1
				}
				return 1
			}
			if a.Bandwidth > b.Bandwidth {
				return -1
			}
			if a.Bandwidth < b.Bandwidth {
				return 1
			}
			return 0
		}), true
	}
	return slices.MaxFunc(video, compareVariantQuality), true
}

func compareVariantQuality(a, b Variant) int {
	aa := a.Width * a.Height
	ba := b.Width * b.Height
	if aa != ba {
		return aa - ba
	}
	if a.Height != b.Height {
		return a.Height - b.Height
	}
	if a.FrameRate != b.FrameRate {
		if a.FrameRate < b.FrameRate {
			return -1
		}
		return 1
	}
	if a.Bandwidth != b.Bandwidth {
		if a.Bandwidth < b.Bandwidth {
			return -1
		}
		return 1
	}
	return 0
}
