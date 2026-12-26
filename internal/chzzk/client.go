package chzzk

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"
)

const (
	// LiveDetailURL is the official CHZZK v3 live-detail endpoint.
	LiveDetailURL = "https://api.chzzk.naver.com/service/v3/channels/%s/live-detail"

	StatusOpen  = "OPEN"
	StatusClose = "CLOSE"
	StatusBlock = "BLOCK"

	MembershipMemberOnly = "MEMBER_ONLY"

	CDNKorean  = "korean"
	CDNAkamai  = "akamai"
	CDNUnknown = "unknown"

	ModeHLS   = "hls"
	ModeLLHLS = "llhls"

	maxAPIResponseBytes = 8 * 1024 * 1024
)

var (
	liveURLPattern   = regexp.MustCompile(`^https?://chzzk\.naver\.com/live/([A-Za-z0-9_-]{1,128})(?:$|[/?#])`)
	channelIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)
	urlRedactPattern = regexp.MustCompile(`(?i)(?:https?|socks5h?)://[^\s"']+`)
	cookieRedactPat  = regexp.MustCompile(`(?i)\b(NID_AUT|NID_SES)\b["']?\s*[:=][^\s;"',]*`)

	knownKoreanOrigins = map[string]struct{}{
		"nvelop-livecloud.pstatic.net":   {},
		"livecloud.pstatic.net":          {},
		"ex-nlive-streaming.navercdn.com": {},
	}
)

var (
	ErrInvalidTarget    = errors.New("invalid CHZZK live URL or channel ID")
	ErrAPIUnavailable   = errors.New("CHZZK API unavailable")
	ErrRedirectRejected = errors.New("unexpected redirect from CHZZK API")
)

// AuthCookies holds optional Naver login cookies used strictly on api.chzzk.naver.com/service/.
type AuthCookies struct {
	NIDAut string
	NIDSes string
}

// Sanitize removes whitespace/control chars and rejects values containing semicolons.
func (c AuthCookies) Sanitized() AuthCookies {
	return AuthCookies{
		NIDAut: SanitizeCookie(c.NIDAut),
		NIDSes: SanitizeCookie(c.NIDSes),
	}
}

// Complete reports whether both NID_AUT and NID_SES are present.
func (c AuthCookies) Complete() bool {
	s := c.Sanitized()
	return s.NIDAut != "" && s.NIDSes != ""
}

// Header returns the Cookie header value when both cookies are present.
func (c AuthCookies) Header() string {
	s := c.Sanitized()
	if s.NIDAut == "" || s.NIDSes == "" {
		return ""
	}
	return "NID_AUT=" + s.NIDAut + "; NID_SES=" + s.NIDSes
}

// SanitizeCookie strips CR/LF/NUL/semicolon-tainted cookie values.
func SanitizeCookie(v string) string {
	v = strings.TrimSpace(v)
	if v == "" {
		return ""
	}
	for _, r := range v {
		if r <= 0x1f || r == 0x7f || r == ';' {
			return ""
		}
	}
	return v
}

// LoadCookiesFromConfig reads optional NID_AUT/NID_SES cookies from a Chzzk-Rekoda config.json.
func LoadCookiesFromConfig(path string) (AuthCookies, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return AuthCookies{}, err
	}
	var cfg struct {
		Cookies map[string]string `json:"cookies"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil {
		return AuthCookies{}, err
	}
	return AuthCookies{
		NIDAut: cfg.Cookies["NID_AUT"],
		NIDSes: cfg.Cookies["NID_SES"],
	}.Sanitized(), nil
}

// ParseChannelID extracts a CHZZK channel ID from a live URL or raw channel ID.
func ParseChannelID(input string) (string, error) {
	trimmed := strings.TrimSpace(input)
	if m := liveURLPattern.FindStringSubmatch(trimmed); len(m) == 2 {
		return m[1], nil
	}
	if channelIDPattern.MatchString(trimmed) {
		return trimmed, nil
	}
	return "", fmt.Errorf("%w: %q", ErrInvalidTarget, trimmed)
}

// CommonHeaders returns the non-credential HTTP headers expected by CHZZK.
func CommonHeaders() http.Header {
	h := make(http.Header)
	h.Set("User-Agent", "Mozilla/5.0 (X11; Unix x86_64)")
	h.Set("Origin", "https://chzzk.naver.com")
	h.Set("Referer", "https://chzzk.naver.com/")
	h.Set("DNT", "1")
	h.Set("Sec-GPC", "1")
	return h
}

// Redact removes credentials and full signed URLs from log/error strings.
func Redact(s string) string {
	s = cookieRedactPat.ReplaceAllString(s, "$1=***")
	s = urlRedactPattern.ReplaceAllStringFunc(s, func(raw string) string {
		u, err := url.Parse(raw)
		if err != nil || u.Hostname() == "" {
			return "[URL]"
		}
		return "[URL " + u.Hostname() + "]"
	})
	return s
}

// CDNFromURL classifies a media URL host as korean, akamai, or unknown.
func CDNFromURL(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return CDNUnknown
	}
	host := strings.ToLower(u.Hostname())
	if host == "akamaized.net" || strings.HasSuffix(host, ".akamaized.net") {
		return CDNAkamai
	}
	for _, domain := range []string{"pstatic.net", "navercdn.com"} {
		if host == domain || strings.HasSuffix(host, "."+domain) {
			return CDNKorean
		}
	}
	return CDNUnknown
}

// SourcePath describes a candidate HLS/LL-HLS manifest endpoint.
type SourcePath struct {
	URL     string
	History bool
	Mode    string // "hls" or "llhls"
	CDN     string // "korean", "akamai", or "unknown"
	Probe   bool
}

// Priority orders sources: korean < unknown < akamai, live < history, llhls < hls.
func (p SourcePath) Priority() (cdnRank int, histRank int, modeRank int) {
	switch p.CDN {
	case CDNKorean:
		cdnRank = 0
	case CDNUnknown:
		cdnRank = 1
	default:
		cdnRank = 2
	}
	if p.History {
		histRank = 1
	}
	if p.Mode != ModeLLHLS {
		modeRank = 1
	}
	return cdnRank, histRank, modeRank
}

// PlaybackMedia models one entry from livePlaybackJson.media.
type PlaybackMedia struct {
	MediaID       string          `json:"mediaId"`
	Protocol      string          `json:"protocol"`
	Path          string          `json:"path"`
	EncodingTrack []EncodingTrack `json:"encodingTrack"`
}

// EncodingTrack models one entry from PlaybackMedia.encodingTrack.
type EncodingTrack struct {
	EncodingTrackID string `json:"encodingTrackId"`
	P2PPath         string `json:"p2pPath"`
}

// LiveDetail holds the normalized metadata returned by the live-detail API.
type LiveDetail struct {
	Status                string
	LiveID                int64
	ChannelName           string
	LiveTitle             string
	LiveCategory          string
	OpenDate              string
	OpenTime              time.Time
	Adult                 bool
	TimeMachineActive     *bool
	MembershipBenefitType string
	Media                 []PlaybackMedia
	SourcePaths           []SourcePath
}

// BuildSourcePaths extracts advertised HLS/LL-HLS manifests, base64 history
// manifests from p2pPath, and known Akamai origin probes (preserving signed path/query).
func BuildSourcePaths(media []PlaybackMedia) []SourcePath {
	seen := make(map[SourcePath]struct{})
	var paths []SourcePath
	add := func(p SourcePath) {
		if _, ok := seen[p]; ok {
			return
		}
		seen[p] = struct{}{}
		paths = append(paths, p)
	}

	for _, item := range media {
		if (item.MediaID != "HLS" && item.MediaID != "LLHLS") || item.Protocol != "HLS" {
			continue
		}
		if item.Path == "" {
			continue
		}
		mode := ModeHLS
		if item.MediaID == "LLHLS" {
			mode = ModeLLHLS
		}
		add(SourcePath{
			URL:     item.Path,
			History: false,
			Mode:    mode,
			CDN:     CDNFromURL(item.Path),
		})
		for _, track := range item.EncodingTrack {
			if track.P2PPath == "" {
				continue
			}
			parsed, err := url.Parse(track.P2PPath)
			if err != nil {
				continue
			}
			for _, encoded := range parsed.Query()["cdn_url"] {
				// CHZZK leaves base64 '+' unescaped; Query() decodes it to space.
				encoded = strings.ReplaceAll(encoded, " ", "+")
				decoded, err := decodeBase64Flexible(encoded)
				if err != nil {
					continue
				}
				u, err := url.Parse(string(decoded))
				if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
					continue
				}
				add(SourcePath{
					URL:     u.String(),
					History: true,
					Mode:    ModeHLS,
					CDN:     CDNFromURL(u.String()),
				})
			}
		}
	}

	// Derive Akamai standby probes for known Korean live origins.
	// Probes must be verified (rendition/init/media/non-korean segment URI) before use.
	existingAkamai := make(map[string]struct{})
	for _, p := range paths {
		if p.CDN == CDNAkamai {
			existingAkamai[p.Mode+"|"+p.URL] = struct{}{}
		}
	}
	basePaths := append([]SourcePath(nil), paths...)
	for _, p := range basePaths {
		if p.History || p.CDN != CDNKorean {
			continue
		}
		u, err := url.Parse(p.URL)
		if err != nil || u.Scheme != "https" || u.User != nil {
			continue
		}
		port := u.Port()
		if port != "" && port != "443" {
			continue
		}
		if _, ok := knownKoreanOrigins[strings.ToLower(u.Hostname())]; !ok {
			continue
		}
		probeURL := *u
		probeURL.Host = "livecloud.akamaized.net"
		raw := probeURL.String()
		key := p.Mode + "|" + raw
		if _, exists := existingAkamai[key]; exists {
			continue
		}
		existingAkamai[key] = struct{}{}
		add(SourcePath{
			URL:     raw,
			History: false,
			Mode:    p.Mode,
			CDN:     CDNAkamai,
			Probe:   true,
		})
	}

	slices.SortStableFunc(paths, func(a, b SourcePath) int {
		ac, ah, am := a.Priority()
		bc, bh, bm := b.Priority()
		if ac != bc {
			return ac - bc
		}
		if ah != bh {
			return ah - bh
		}
		return am - bm
	})
	return paths
}

func decodeBase64Flexible(s string) ([]byte, error) {
	if rem := len(s) % 4; rem != 0 {
		s += strings.Repeat("=", 4-rem)
	}
	return base64.StdEncoding.DecodeString(s)
}

// Client queries the CHZZK live-detail API with strict credential scoping.
type Client struct {
	httpClient *http.Client
	cookies    AuthCookies
	baseURL    string
}

// NewClient constructs a CHZZK API client that never follows redirects.
func NewClient(cookies AuthCookies) *Client {
	return &Client{
		httpClient: &http.Client{
			Timeout:   10 * time.Second,
			Transport: NewDefaultTransport(ProxyConfig{}),
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		cookies: cookies.Sanitized(),
		baseURL: LiveDetailURL,
	}
}

// SetProxy configures proxy routing for CHZZK API requests.
func (c *Client) SetProxy(proxy ProxyConfig) {
	c.httpClient.Transport = NewDefaultTransport(proxy)
}

// SetBaseURL overrides the live-detail URL format (for tests).
func (c *Client) SetBaseURL(format string) {
	c.baseURL = format
}

// HasAuthCookies reports whether complete Naver auth cookies are configured.
func (c *Client) HasAuthCookies() bool {
	return c.cookies.Complete()
}

// APIError represents an HTTP or protocol error returned by CHZZK without leaking secrets.
type APIError struct {
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Status > 0 {
		return fmt.Sprintf("CHZZK API HTTP %d: %s", e.Status, e.Message)
	}
	return "CHZZK API error: " + e.Message
}

// GetLiveDetail fetches and parses channel live details.
func (c *Client) GetLiveDetail(ctx context.Context, channelID string) (*LiveDetail, error) {
	if !channelIDPattern.MatchString(channelID) {
		return nil, ErrInvalidTarget
	}
	reqCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()

	endpoint := fmt.Sprintf(c.baseURL, url.PathEscape(channelID))
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, ErrAPIUnavailable
	}
	req.Header = CommonHeaders()
	// Attach auth cookies strictly to api.chzzk.naver.com/service/ over HTTPS.
	if req.URL.Scheme == "https" &&
		strings.EqualFold(req.URL.Hostname(), "api.chzzk.naver.com") &&
		strings.HasPrefix(req.URL.Path, "/service/") {
		if hdr := c.cookies.Header(); hdr != "" {
			req.Header.Set("Cookie", hdr)
		}
	}

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%w: %s", ErrAPIUnavailable, Redact(err.Error()))
	}
	defer resp.Body.Close()

	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		return nil, fmt.Errorf("%w: HTTP %d", ErrRedirectRejected, resp.StatusCode)
	}
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusNotFound {
		return nil, &APIError{Status: resp.StatusCode, Message: http.StatusText(resp.StatusCode)}
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxAPIResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("%w: read failed", ErrAPIUnavailable)
	}
	if len(body) > maxAPIResponseBytes {
		return nil, &APIError{Message: "response too large"}
	}

	var envelope struct {
		Code    int             `json:"code"`
		Message string          `json:"message"`
		Content json.RawMessage `json:"content"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return nil, &APIError{Message: "invalid JSON response"}
	}
	if envelope.Code != 200 {
		return nil, &APIError{Status: resp.StatusCode, Message: Redact(envelope.Message)}
	}
	if len(envelope.Content) == 0 || string(envelope.Content) == "null" {
		return nil, nil
	}

	var raw struct {
		Status                string  `json:"status"`
		LiveID                int64   `json:"liveId"`
		LiveTitle             *string `json:"liveTitle"`
		LiveCategory          *string `json:"liveCategory"`
		OpenDate              *string `json:"openDate"`
		Adult                 bool    `json:"adult"`
		TimeMachineActive     *bool   `json:"timeMachineActive"`
		MembershipBenefitType *string `json:"membershipBenefitType"`
		Channel               struct {
			ChannelName string `json:"channelName"`
		} `json:"channel"`
		LivePlaybackJSON *string `json:"livePlaybackJson"`
	}
	if err := json.Unmarshal(envelope.Content, &raw); err != nil {
		return nil, &APIError{Message: "invalid live-detail content"}
	}

	detail := &LiveDetail{
		Status:            raw.Status,
		LiveID:            raw.LiveID,
		ChannelName:       raw.Channel.ChannelName,
		Adult:             raw.Adult,
		TimeMachineActive: raw.TimeMachineActive,
	}
	if raw.LiveTitle != nil {
		detail.LiveTitle = *raw.LiveTitle
	}
	if raw.LiveCategory != nil {
		detail.LiveCategory = *raw.LiveCategory
	}
	if raw.OpenDate != nil {
		detail.OpenDate = strings.TrimSpace(*raw.OpenDate)
		detail.OpenTime = ParseOpenDate(detail.OpenDate)
	}
	if raw.MembershipBenefitType != nil {
		detail.MembershipBenefitType = *raw.MembershipBenefitType
	}
	if raw.LivePlaybackJSON != nil && *raw.LivePlaybackJSON != "" {
		var pb struct {
			Media []PlaybackMedia `json:"media"`
		}
		if err := json.Unmarshal([]byte(*raw.LivePlaybackJSON), &pb); err != nil {
			return nil, &APIError{Message: "invalid livePlaybackJson"}
		}
		detail.Media = pb.Media
		detail.SourcePaths = BuildSourcePaths(pb.Media)
	}
	return detail, nil
}

var kstZone = time.FixedZone("KST", 9*3600)

// ParseOpenDate parses CHZZK's openDate field into a timestamp in KST (or its explicit zone).
// Returns the zero time if the value is empty or unrecognized.
func ParseOpenDate(raw string) time.Time {
	s := strings.TrimSpace(raw)
	if s == "" {
		return time.Time{}
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	for _, layout := range []string{"2006-01-02 15:04:05", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, kstZone); err == nil {
			return t
		}
	}
	return time.Time{}
}
