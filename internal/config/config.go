package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"chzzk-recorder/internal/chzzk"
)

const (
	// DefaultFile is auto-loaded from the current working directory when --config is omitted.
	DefaultFile = "config.json"

	// MaxSplitMinutes matches recorder's upper bound (7 days = 168h).
	MaxSplitMinutes = 10080
)

// File represents the optional JSON configuration file.
// Unknown keys are ignored so existing Chzzk-Rekoda config.json files stay compatible.
type File struct {
	Output           *string  `json:"output"`
	Format           *string  `json:"format"`
	Quality          *string  `json:"quality"`
	Split            *string  `json:"split"`
	Lookback         *string  `json:"lookback"`
	Wait             *bool    `json:"wait"`
	Once             *bool    `json:"once"`
	PollInterval     *string  `json:"poll_interval"`
	Threads          *int     `json:"threads"`
	Duration         *string  `json:"duration"`
	FFmpeg           *string  `json:"ffmpeg"`
	Proxy            *string  `json:"proxy"`
	ContinuityReport *string  `json:"continuity_report"`
	Verbose          *bool    `json:"verbose"`
	Quiet            *bool    `json:"quiet"`
	Cookies          *Cookies `json:"cookies"`
	Rclone           *Rclone  `json:"rclone"`
	Merge            *Merge   `json:"merge"`

	// BaseDir is the directory containing the loaded config file, used for relative path resolution.
	BaseDir string `json:"-"`
}

// Merge groups post-recording timestamp normalization and concatenation settings.
type Merge struct {
	Enabled      *bool   `json:"enabled"`
	Format       *string `json:"format"`
	DeleteSource *bool   `json:"delete_source"`
	FFprobe      *string `json:"ffprobe"`
}

// Cookies holds optional Naver auth cookies matching Chzzk-Rekoda's config.json layout.
type Cookies struct {
	NIDAut *string `json:"NID_AUT"`
	NIDSes *string `json:"NID_SES"`
}

// Rclone groups rclone offload settings.
type Rclone struct {
	Dest        *string        `json:"dest"`
	Path        *string        `json:"path"`
	Config      *string        `json:"config"`
	Args        *StringOrSlice `json:"args"`
	Concurrency *int           `json:"concurrency"`
	Timeout     *string        `json:"timeout"`
}

// StringOrSlice accepts either a JSON string or a JSON array of strings.
type StringOrSlice struct {
	IsList bool
	Str    string
	List   []string
}

// UnmarshalJSON parses a JSON string, a JSON array of strings, or null.
func (s *StringOrSlice) UnmarshalJSON(data []byte) error {
	trimmed := bytes.TrimSpace(data)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		*s = StringOrSlice{}
		return nil
	}
	switch trimmed[0] {
	case '"':
		var v string
		if err := json.Unmarshal(trimmed, &v); err != nil {
			return errors.New("must be a string or array of strings")
		}
		*s = StringOrSlice{Str: v}
		return nil
	case '[':
		var raw []json.RawMessage
		if err := json.Unmarshal(trimmed, &raw); err != nil {
			return errors.New("must be a string or array of strings")
		}
		list := make([]string, 0, len(raw))
		for i, elem := range raw {
			t := bytes.TrimSpace(elem)
			if len(t) == 0 || t[0] != '"' {
				return fmt.Errorf("element %d must be a string", i)
			}
			var item string
			if err := json.Unmarshal(t, &item); err != nil {
				return fmt.Errorf("element %d must be a string", i)
			}
			list = append(list, item)
		}
		*s = StringOrSlice{IsList: true, List: list}
		return nil
	default:
		return errors.New("must be a string or array of strings")
	}
}

// Discover chooses which config file to load.
// When explicitSet is true and explicitPath is empty, auto-loading is disabled.
// When explicitSet is true and explicitPath is non-empty, that file must exist and not be a directory.
// When explicitSet is false, DefaultFile is returned if it exists in the current working directory.
func Discover(explicitPath string, explicitSet bool) (string, bool, error) {
	if explicitSet {
		if explicitPath == "" {
			return "", false, nil
		}
		info, err := os.Stat(explicitPath)
		if err != nil {
			return "", false, fmt.Errorf("config %s: %s", chzzk.Redact(explicitPath), chzzk.Redact(err.Error()))
		}
		if info.IsDir() {
			return "", false, fmt.Errorf("config %s: path is a directory", chzzk.Redact(explicitPath))
		}
		return explicitPath, true, nil
	}

	info, err := os.Stat(DefaultFile)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", false, nil
		}
		return "", false, fmt.Errorf("config %s: %s", DefaultFile, chzzk.Redact(err.Error()))
	}
	if info.IsDir() {
		return "", false, fmt.Errorf("config %s: path is a directory", DefaultFile)
	}
	return DefaultFile, true, nil
}

// Load reads, decodes, and validates a config.json file without leaking raw contents or secrets in errors.
func Load(path string) (*File, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %s", chzzk.Redact(path), chzzk.Redact(err.Error()))
	}
	if info.IsDir() {
		return nil, fmt.Errorf("config %s: path is a directory", chzzk.Redact(path))
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("config %s: %s", chzzk.Redact(path), chzzk.Redact(err.Error()))
	}
	var cfg File
	if err := json.Unmarshal(data, &cfg); err != nil {
		return nil, formatDecodeError(path, err)
	}
	cfg.BaseDir = filepath.Dir(path)
	if err := cfg.Validate(); err != nil {
		return nil, fmt.Errorf("config %s: %s", chzzk.Redact(path), chzzk.Redact(err.Error()))
	}
	return &cfg, nil
}

func formatDecodeError(path string, err error) error {
	safePath := chzzk.Redact(path)
	var typeErr *json.UnmarshalTypeError
	if errors.As(err, &typeErr) {
		if typeErr.Field != "" {
			return fmt.Errorf("config %s: field %q expects %s, got %s", safePath, typeErr.Field, typeErr.Type, typeErr.Value)
		}
		return fmt.Errorf("config %s: expects JSON %s, got %s", safePath, typeErr.Type, typeErr.Value)
	}
	var syntaxErr *json.SyntaxError
	if errors.As(err, &syntaxErr) {
		return fmt.Errorf("config %s: invalid JSON syntax at byte %d", safePath, syntaxErr.Offset)
	}
	return fmt.Errorf("config %s: %s", safePath, chzzk.Redact(err.Error()))
}

// Validate checks individual field constraints present in the config file.
// Cross-field rules (such as rclone.dest requiring split >= 1m) are validated after merging CLI flags.
func (f *File) Validate() error {
	if f == nil {
		return nil
	}
	if f.Format != nil {
		if trimmed := strings.TrimSpace(*f.Format); trimmed != "" {
			if _, err := NormalizeFormat(trimmed); err != nil {
				return err
			}
		}
	}
	if f.Split != nil {
		if trimmed := strings.TrimSpace(*f.Split); trimmed != "" {
			d, err := ParseDuration("split", trimmed)
			if err != nil {
				return err
			}
			if _, err := ParseSplitDuration(d); err != nil {
				return err
			}
		}
	}
	if f.Lookback != nil {
		if trimmed := strings.TrimSpace(*f.Lookback); trimmed != "" {
			if _, err := ParseDuration("lookback", trimmed); err != nil {
				return err
			}
		}
	}
	if f.PollInterval != nil {
		if trimmed := strings.TrimSpace(*f.PollInterval); trimmed != "" {
			d, err := ParseDuration("poll_interval", trimmed)
			if err != nil {
				return err
			}
			if d <= 0 {
				return errors.New("poll_interval must be greater than 0")
			}
		}
	}
	if f.Duration != nil {
		if trimmed := strings.TrimSpace(*f.Duration); trimmed != "" {
			if _, err := ParseDuration("duration", trimmed); err != nil {
				return err
			}
		}
	}
	if f.Proxy != nil {
		if trimmed := strings.TrimSpace(*f.Proxy); trimmed != "" {
			if _, err := chzzk.ParseProxyURL(trimmed); err != nil {
				return fmt.Errorf("proxy: %w", err)
			}
		}
	}
	if f.Threads != nil {
		if *f.Threads < 1 || *f.Threads > 10 {
			return fmt.Errorf("threads must be between 1 and 10 (got %d)", *f.Threads)
		}
	}
	if f.Rclone != nil {
		if f.Rclone.Concurrency != nil && *f.Rclone.Concurrency < 1 {
			return fmt.Errorf("rclone.concurrency must be at least 1 (got %d)", *f.Rclone.Concurrency)
		}
		if f.Rclone.Timeout != nil {
			if trimmed := strings.TrimSpace(*f.Rclone.Timeout); trimmed != "" {
				if _, err := ParseDuration("rclone.timeout", trimmed); err != nil {
					return err
				}
			}
		}
	}
	if f.Merge != nil && f.Merge.Format != nil {
		if trimmed := strings.TrimSpace(*f.Merge.Format); trimmed != "" {
			if _, err := NormalizeMergeFormat(trimmed); err != nil {
				return err
			}
		}
	}
	return nil
}

// NormalizeFormat validates and normalizes an output format string.
func NormalizeFormat(raw string) (string, error) {
	v := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	switch v {
	case "ts", "mkv", "webm":
		return v, nil
	default:
		return "", fmt.Errorf("unsupported format %q (supported: ts, mkv, webm)", v)
	}
}

// NormalizeMergeFormat validates and normalizes a merge output container format.
// Empty string means keep the input container format.
func NormalizeMergeFormat(raw string) (string, error) {
	v := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(raw), "."))
	switch v {
	case "":
		return "", nil
	case "ts", "mkv", "mp4", "webm":
		return v, nil
	default:
		return "", fmt.Errorf("unsupported merge format %q (supported: ts, mkv, mp4, webm)", v)
	}
}

// ParseDuration parses a non-negative Go duration string (unit required except for 0).
func ParseDuration(field, raw string) (time.Duration, error) {
	d, err := time.ParseDuration(strings.TrimSpace(raw))
	if err != nil {
		return 0, fmt.Errorf("invalid %s %q: use Go duration format (e.g. 0s, 30s, 10m, 1h)", field, raw)
	}
	if d < 0 {
		return 0, fmt.Errorf("%s must not be negative (got %s)", field, d)
	}
	return d, nil
}

// ParseSplitDuration converts a split duration to whole minutes (0 disables splitting).
// Sub-minute positive values, non-whole-minute values, and values above MaxSplitMinutes are rejected.
func ParseSplitDuration(d time.Duration) (int, error) {
	if d < 0 {
		return 0, fmt.Errorf("split must not be negative (got %s)", d)
	}
	if d == 0 {
		return 0, nil
	}
	if d < time.Minute {
		return 0, fmt.Errorf("split must be 0 or at least 1m (got %s)", d)
	}
	if d%time.Minute != 0 {
		return 0, fmt.Errorf("split must be a whole number of minutes (got %s)", d)
	}
	mins := int(d / time.Minute)
	if mins > MaxSplitMinutes {
		return 0, fmt.Errorf("split must be at most %dm (got %s)", MaxSplitMinutes, d)
	}
	return mins, nil
}

// ResolvePath resolves a non-empty relative path against baseDir.
// Absolute paths, Windows volume-qualified paths, and rooted paths are returned unchanged.
func ResolvePath(baseDir, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || baseDir == "" || baseDir == "." {
		return trimmed
	}
	if isRootedOrAbsolute(trimmed) {
		return trimmed
	}
	return filepath.Join(baseDir, trimmed)
}

// ResolveExecutable resolves a relative executable path against baseDir only when it
// contains a path separator (or is "."/".."). Bare names stay untouched for PATH lookup.
func ResolveExecutable(baseDir, raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || baseDir == "" || baseDir == "." {
		return trimmed
	}
	if isRootedOrAbsolute(trimmed) {
		return trimmed
	}
	if filepath.Base(trimmed) == trimmed && !strings.ContainsAny(trimmed, `/\`) {
		return trimmed
	}
	return filepath.Join(baseDir, trimmed)
}

func isRootedOrAbsolute(p string) bool {
	return filepath.IsAbs(p) ||
		filepath.VolumeName(p) != "" ||
		strings.HasPrefix(p, "/") ||
		strings.HasPrefix(p, `\`)
}
