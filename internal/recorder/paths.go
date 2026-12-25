package recorder

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	maxFilenameBytes = 255
	maxHashLen       = 8
)

var (
	specialCharsPattern = regexp.MustCompile(`[\\/:*?"<>|]`)
	controlCharsPattern = regexp.MustCompile(`[\x00-\x1f\x7f]`)
	whitespacePattern   = regexp.MustCompile(`\s+`)

	windowsReserved = map[string]struct{}{
		"CON": {}, "PRN": {}, "AUX": {}, "NUL": {},
		"COM1": {}, "COM2": {}, "COM3": {}, "COM4": {}, "COM5": {},
		"COM6": {}, "COM7": {}, "COM8": {}, "COM9": {},
		"LPT1": {}, "LPT2": {}, "LPT3": {}, "LPT4": {}, "LPT5": {},
		"LPT6": {}, "LPT7": {}, "LPT8": {}, "LPT9": {},
	}
)

// SanitizeFilenameComponent strips forbidden characters, collapses spaces,
// and guards Windows reserved device names.
func SanitizeFilenameComponent(raw, fallback string) string {
	text := strings.TrimSpace(raw)
	text = specialCharsPattern.ReplaceAllString(text, "")
	text = controlCharsPattern.ReplaceAllString(text, "")
	text = whitespacePattern.ReplaceAllString(text, " ")
	text = strings.Trim(text, " .")
	if text == "" {
		text = fallback
	}
	stem, _, _ := strings.Cut(strings.ToUpper(text), ".")
	if _, reserved := windowsReserved[stem]; reserved {
		text = "_" + text
	}
	return text
}

// ShortenFilename truncates filenames exceeding 255 UTF-8 bytes while preserving
// compound extensions (e.g. .ts.part) and appending an 8-char SHA-256 hash.
func ShortenFilename(filename string) (string, bool) {
	if len(filename) <= maxFilenameBytes {
		return filename, false
	}
	var base, compoundExt string
	if strings.HasSuffix(filename, ".part") {
		withoutPart := strings.TrimSuffix(filename, ".part")
		ext := filepath.Ext(withoutPart)
		base = strings.TrimSuffix(withoutPart, ext)
		compoundExt = ext + ".part"
	} else {
		compoundExt = filepath.Ext(filename)
		base = strings.TrimSuffix(filename, compoundExt)
	}
	sum := sha256.Sum256([]byte(filename))
	hash := hex.EncodeToString(sum[:])[:maxHashLen]
	maxBase := maxFilenameBytes - (len(compoundExt) + maxHashLen + 1)
	if maxBase < 1 {
		maxBase = 1
	}
	trimmed := truncateUTF8(base, maxBase)
	return fmt.Sprintf("%s_%s%s", trimmed, hash, compoundExt), true
}

// ShortenSegmentTemplate truncates a segment template ending in _%03d.<ext>.
func ShortenSegmentTemplate(baseName, ext string) (string, bool) {
	suffix := fmt.Sprintf("_%%03d.%s", ext)
	full := baseName + suffix
	if len(full) <= maxFilenameBytes {
		return full, false
	}
	sum := sha256.Sum256([]byte(full))
	hash := hex.EncodeToString(sum[:])[:maxHashLen]
	maxBase := maxFilenameBytes - (len(suffix) + maxHashLen + 1)
	if maxBase < 1 {
		maxBase = 1
	}
	trimmed := strings.Trim(truncateUTF8(baseName, maxBase), " .")
	if trimmed == "" {
		trimmed = "recording"
	}
	return fmt.Sprintf("%s_%s%s", trimmed, hash, suffix), true
}

// FormatRemoteFolder builds a safe, <=255-UTF-8-byte remote folder name:
// "[YYYY-MM-DD HH_MM_SS] <channel> <title> (<liveID>)".
// When truncated, an 8-char SHA-256 hash is inserted before " (<liveID>)".
func FormatRemoteFolder(ts time.Time, liveID int64, channelName, channelFallback, liveTitle string) string {
	safeTime := ts.Format("2006-01-02 15_04_05")
	ch := SanitizeFilenameComponent(channelName, channelFallback)
	title := SanitizeFilenameComponent(liveTitle, "untitled")
	prefix := fmt.Sprintf("[%s] %s %s", safeTime, ch, title)
	suffix := ""
	if liveID > 0 {
		suffix = fmt.Sprintf(" (%d)", liveID)
	}
	full := prefix + suffix
	if len(full) <= maxFilenameBytes {
		return strings.Trim(full, " .")
	}
	sum := sha256.Sum256([]byte(full))
	hash := hex.EncodeToString(sum[:])[:maxHashLen]
	maxPrefix := maxFilenameBytes - (len(suffix) + maxHashLen + 1)
	if maxPrefix < 1 {
		maxPrefix = 1
	}
	trimmed := strings.Trim(truncateUTF8(prefix, maxPrefix), " .")
	if trimmed == "" {
		trimmed = "live"
	}
	return fmt.Sprintf("%s_%s%s", trimmed, hash, suffix)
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

// ReserveRecordingPaths atomically creates an empty .part file and returns (tempPath, finalPath, shortened).
func ReserveRecordingPaths(dir, baseName, ext string) (tempPath, finalPath string, shortened bool, err error) {
	for i := 0; i < 1000; i++ {
		cand := baseName
		if i > 0 {
			cand = fmt.Sprintf("%s_%d", baseName, i)
		}
		tempName, wasShort := ShortenFilename(fmt.Sprintf("%s.%s.part", cand, ext))
		finalName := strings.TrimSuffix(tempName, ".part")
		tp := filepath.Join(dir, tempName)
		fp := filepath.Join(dir, finalName)
		f, oerr := os.OpenFile(tp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				continue
			}
			return "", "", false, oerr
		}
		_ = f.Close()
		if _, statErr := os.Stat(fp); statErr == nil {
			_ = os.Remove(tp)
			continue
		}
		return tp, fp, wasShort, nil
	}
	return "", "", false, fmt.Errorf("could not reserve unique filename for %s", baseName)
}

// ReserveSegmentTemplate reserves the first segment file (_001.<ext>) and returns (templatePath, templateName, shortened).
func ReserveSegmentTemplate(dir, baseName, ext string) (templatePath, templateName string, shortened bool, err error) {
	for i := 0; i < 1000; i++ {
		cand := baseName
		if i > 0 {
			cand = fmt.Sprintf("%s_%d", baseName, i)
		}
		tmpl, wasShort := ShortenSegmentTemplate(cand, ext)
		first := filepath.Join(dir, segmentFilename(tmpl, 1))
		f, oerr := os.OpenFile(first, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if oerr != nil {
			if errors.Is(oerr, os.ErrExist) {
				continue
			}
			return "", "", false, oerr
		}
		_ = f.Close()
		existing := listSegmentFiles(dir, tmpl)
		if len(existing) != 1 || existing[0] != first {
			_ = os.Remove(first)
			continue
		}
		return filepath.Join(dir, tmpl), tmpl, wasShort, nil
	}
	return "", "", false, fmt.Errorf("could not reserve unique segment template for %s", baseName)
}

// UniquePath returns path if unused, otherwise appends _1, _2, ... before extension.
func UniquePath(path string) (string, error) {
	if _, err := os.Stat(path); errors.Is(err, os.ErrNotExist) {
		return path, nil
	}
	ext := filepath.Ext(path)
	stem := strings.TrimSuffix(path, ext)
	for i := 1; i < 1000; i++ {
		cand := fmt.Sprintf("%s_%d%s", stem, i, ext)
		if _, err := os.Stat(cand); errors.Is(err, os.ErrNotExist) {
			return cand, nil
		}
	}
	return "", fmt.Errorf("could not find unique path for %s", path)
}

func segmentFilename(tmpl string, idx int) string {
	idxPos := strings.LastIndex(tmpl, "%03d")
	if idxPos < 0 {
		return tmpl
	}
	return fmt.Sprintf("%s%03d%s", tmpl[:idxPos], idx, tmpl[idxPos+4:])
}

func segmentRegex(tmpl string) *regexp.Regexp {
	idxPos := strings.LastIndex(tmpl, "%03d")
	if idxPos < 0 {
		return regexp.MustCompile("^" + regexp.QuoteMeta(tmpl) + "$")
	}
	prefix := regexp.QuoteMeta(tmpl[:idxPos])
	suffix := regexp.QuoteMeta(tmpl[idxPos+4:])
	return regexp.MustCompile("^" + prefix + `(?P<index>\d+)` + suffix + "$")
}

func listSegmentFiles(dir, tmpl string) []string {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	pat := segmentRegex(tmpl)
	type matched struct {
		path string
		idx  int
	}
	var out []matched
	for _, e := range entries {
		m := pat.FindStringSubmatch(e.Name())
		if len(m) == 0 {
			continue
		}
		idx := 0
		if len(m) > 1 {
			idx, _ = strconv.Atoi(m[1])
		}
		out = append(out, matched{path: filepath.Join(dir, e.Name()), idx: idx})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].idx < out[j].idx })
	paths := make([]string, len(out))
	for i, m := range out {
		paths[i] = m.path
	}
	return paths
}

// EscapeFFmpegSegmentPath doubles literal '%' characters outside the final %03d placeholder.
func EscapeFFmpegSegmentPath(full string) string {
	pos := strings.LastIndex(full, "%03d")
	if pos < 0 {
		return strings.ReplaceAll(full, "%", "%%")
	}
	prefix := strings.ReplaceAll(full[:pos], "%", "%%")
	suffix := strings.ReplaceAll(full[pos+4:], "%", "%%")
	return prefix + "%03d" + suffix
}

// SaveOriginalTitle writes a UTF-8 .txt sidecar when the output filename had to be shortened.
func SaveOriginalTitle(mediaPath, title string) error {
	_, err := SaveOriginalTitlePath(mediaPath, title)
	return err
}

// SaveOriginalTitlePath writes a UTF-8 .txt sidecar (or reuses an identical one)
// and returns the sidecar path.
func SaveOriginalTitlePath(mediaPath, title string) (string, error) {
	dir := filepath.Dir(mediaPath)
	name := strings.TrimSuffix(filepath.Base(mediaPath), ".part")
	stem := strings.TrimSuffix(name, filepath.Ext(name))
	for i := 0; i < 1000; i++ {
		suffix := ""
		if i == 1 {
			suffix = "_title"
		} else if i > 1 {
			suffix = fmt.Sprintf("_title_%d", i)
		}
		sidecarName, _ := ShortenFilename(stem + suffix + ".txt")
		sidecarPath := filepath.Join(dir, sidecarName)
		f, err := os.OpenFile(sidecarPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				if existing, rerr := os.ReadFile(sidecarPath); rerr == nil && string(existing) == title {
					return sidecarPath, nil
				}
				continue
			}
			return "", err
		}
		_, werr := f.WriteString(title)
		cerr := f.Close()
		if werr != nil {
			return "", werr
		}
		if cerr != nil {
			return "", cerr
		}
		return sidecarPath, nil
	}
	return "", fmt.Errorf("could not create title sidecar for %s", stem)
}
