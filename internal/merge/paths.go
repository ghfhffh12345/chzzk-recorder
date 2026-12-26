package merge

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	maxFilenameBytes = 255
	maxHashLen       = 8
)

var (
	chzzkTimestampPrefix = regexp.MustCompile(`^\[\d{4}-\d{2}-\d{2} \d{2}_\d{2}_\d{2}\] .+`)
	segmentIndexSuffix   = regexp.MustCompile(`^(.+)_(\d{3,})$`)
)

// DiscoverOptions controls how DiscoverGroups inspects explicit files or a directory.
type DiscoverOptions struct {
	IncludePart bool
	Sort        string // "input" or "natural"
}

// Group describes one logical sequence of input files to normalize/merge.
type Group struct {
	BaseName  string
	Files     []string
	LiveID    int64
	Rendition string
	Title     string
	// OutputDir overrides the default output location when Options.OutputDir is empty.
	OutputDir string
	// SourceDir tracks a broadcast folder eligible for empty-directory removal after --delete-source.
	SourceDir string
}

// DiscoverGroups builds merge groups from either a single directory or an explicit list of files.
// Directory mode groups Chzzk-prefixed segment files sharing "[YYYY-MM-DD HH_MM_SS] channel title".
func DiscoverGroups(targets []string, opts DiscoverOptions, onLog func(level, msg string)) ([]Group, error) {
	if len(targets) == 0 {
		return nil, errors.New("at least one file or directory is required")
	}
	sortMode := strings.ToLower(strings.TrimSpace(opts.Sort))
	if sortMode == "" {
		sortMode = "input"
	}
	if sortMode != "input" && sortMode != "natural" {
		return nil, fmt.Errorf("invalid sort mode %q (supported: input, natural)", opts.Sort)
	}

	if len(targets) == 1 {
		info, err := os.Stat(targets[0])
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			return discoverDir(targets[0], opts.IncludePart, onLog)
		}
	}

	files := make([]string, 0, len(targets))
	seen := make(map[string]struct{}, len(targets))
	for _, raw := range targets {
		info, err := os.Stat(raw)
		if err != nil {
			return nil, err
		}
		if info.IsDir() {
			return nil, fmt.Errorf("cannot mix directories and files (pass a single directory or explicit files): %s", filepath.Base(raw))
		}
		ext, isPart, ok := classifyMediaName(filepath.Base(raw))
		if !ok {
			return nil, fmt.Errorf("unsupported media file %q (supported: ts, mkv, webm, mp4)", filepath.Base(raw))
		}
		if isPart && !opts.IncludePart {
			return nil, fmt.Errorf("incomplete .part file %q excluded (pass --include-part to include it)", filepath.Base(raw))
		}
		_ = ext
		if info.Size() == 0 {
			return nil, fmt.Errorf("input file is empty: %s", filepath.Base(raw))
		}
		abs, err := filepath.Abs(raw)
		if err != nil {
			abs = filepath.Clean(raw)
		}
		key := pathKey(abs)
		if _, dup := seen[key]; dup {
			continue
		}
		seen[key] = struct{}{}
		files = append(files, abs)
	}
	if len(files) == 0 {
		return nil, errors.New("no valid input files found")
	}
	if sortMode == "natural" {
		sort.SliceStable(files, func(i, j int) bool {
			return naturalLess(filepath.Base(files[i]), filepath.Base(files[j]))
		})
	}
	return []Group{{
		BaseName: deriveGroupBaseName(files),
		Files:    files,
	}}, nil
}

func discoverDir(dir string, includePart bool, onLog func(level, msg string)) ([]Group, error) {
	absDir, err := filepath.Abs(dir)
	if err != nil {
		absDir = filepath.Clean(dir)
	}
	if chzzkTimestampPrefix.MatchString(filepath.Base(absDir)) {
		groups, err := discoverBroadcastSubdir(absDir, includePart, "", onLog)
		if err != nil {
			return nil, err
		}
		if len(groups) == 0 {
			return nil, errors.New("no supported media files found in directory")
		}
		return groups, nil
	}

	entries, err := os.ReadDir(absDir)
	if err != nil {
		return nil, err
	}
	type segKey struct {
		prefix string
		ext    string
	}
	type segItem struct {
		path string
		idx  int
	}
	segGroups := make(map[segKey][]segItem)
	var segOrder []segKey
	var singles []Group
	var subdirGroups []Group

	for _, e := range entries {
		name := e.Name()
		full := filepath.Join(absDir, name)
		if e.IsDir() {
			if !chzzkTimestampPrefix.MatchString(name) {
				continue
			}
			sg, serr := discoverBroadcastSubdir(full, includePart, absDir, onLog)
			if serr != nil {
				if onLog != nil {
					onLog("warn", fmt.Sprintf("skipping subfolder %s: %s", name, serr.Error()))
				}
				continue
			}
			subdirGroups = append(subdirGroups, sg...)
			continue
		}
		ext, isPart, ok := classifyMediaName(name)
		if !ok {
			continue
		}
		if isPart && !includePart {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if info.Size() == 0 {
			if onLog != nil {
				onLog("warn", fmt.Sprintf("skipping empty file: %s", name))
			}
			continue
		}
		abs, aerr := filepath.Abs(full)
		if aerr != nil {
			abs = filepath.Clean(full)
		}
		stem := stripPartAndExt(name)
		if chzzkTimestampPrefix.MatchString(stem) {
			if m := segmentIndexSuffix.FindStringSubmatch(stem); len(m) == 3 {
				prefix := m[1]
				idx, _ := strconv.Atoi(m[2])
				key := segKey{prefix: prefix, ext: ext}
				if _, exists := segGroups[key]; !exists {
					segOrder = append(segOrder, key)
				}
				segGroups[key] = append(segGroups[key], segItem{path: abs, idx: idx})
				continue
			}
		}
		singles = append(singles, Group{
			BaseName: stem,
			Files:    []string{abs},
		})
	}

	groups := make([]Group, 0, len(segOrder)+len(singles)+len(subdirGroups))
	for _, key := range segOrder {
		items := segGroups[key]
		sort.SliceStable(items, func(i, j int) bool {
			if items[i].idx != items[j].idx {
				return items[i].idx < items[j].idx
			}
			return naturalLess(filepath.Base(items[i].path), filepath.Base(items[j].path))
		})
		files := make([]string, len(items))
		for i, it := range items {
			files[i] = it.path
		}
		groups = append(groups, Group{
			BaseName: key.prefix,
			Files:    files,
		})
	}
	groups = append(groups, singles...)
	groups = append(groups, subdirGroups...)

	sort.SliceStable(groups, func(i, j int) bool {
		return naturalLess(filepath.Base(groups[i].Files[0]), filepath.Base(groups[j].Files[0]))
	})
	if len(groups) == 0 {
		return nil, errors.New("no supported media files found in directory")
	}
	return groups, nil
}

// discoverBroadcastSubdir groups all non-empty supported chunks in a Chzzk broadcast
// folder chronologically per container extension, even across reconnect prefixes.
func discoverBroadcastSubdir(dir string, includePart bool, outputDir string, onLog func(level, msg string)) ([]Group, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byExt := make(map[string][]string)
	var extOrder []string
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		ext, isPart, ok := classifyMediaName(name)
		if !ok {
			continue
		}
		if isPart && !includePart {
			continue
		}
		info, ierr := e.Info()
		if ierr != nil {
			continue
		}
		if info.Size() == 0 {
			if onLog != nil {
				onLog("warn", fmt.Sprintf("skipping empty file: %s", name))
			}
			continue
		}
		full := filepath.Join(dir, name)
		abs, aerr := filepath.Abs(full)
		if aerr != nil {
			abs = filepath.Clean(full)
		}
		if _, exists := byExt[ext]; !exists {
			extOrder = append(extOrder, ext)
		}
		byExt[ext] = append(byExt[ext], abs)
	}
	groups := make([]Group, 0, len(extOrder))
	for _, ext := range extOrder {
		files := byExt[ext]
		sort.SliceStable(files, func(i, j int) bool {
			return naturalLess(filepath.Base(files[i]), filepath.Base(files[j]))
		})
		groups = append(groups, Group{
			BaseName:  deriveGroupBaseName(files),
			Files:     files,
			OutputDir: outputDir,
			SourceDir: dir,
		})
	}
	sort.SliceStable(groups, func(i, j int) bool {
		return naturalLess(filepath.Base(groups[i].Files[0]), filepath.Base(groups[j].Files[0]))
	})
	return groups, nil
}

// deriveGroupBaseName strips a trailing _NNN segment index when all inputs share the same prefix.
func deriveGroupBaseName(files []string) string {
	if len(files) == 0 {
		return "recording"
	}
	firstStem := stripPartAndExt(filepath.Base(files[0]))
	if m := segmentIndexSuffix.FindStringSubmatch(firstStem); len(m) == 3 {
		prefix := m[1]
		allMatch := true
		for _, f := range files[1:] {
			st := stripPartAndExt(filepath.Base(f))
			sm := segmentIndexSuffix.FindStringSubmatch(st)
			if len(sm) != 3 || sm[1] != prefix {
				allMatch = false
				break
			}
		}
		if allMatch {
			return prefix
		}
		if len(files) > 1 {
			return prefix
		}
	}
	return firstStem
}

func classifyMediaName(name string) (ext string, isPart bool, ok bool) {
	lower := strings.ToLower(name)
	if strings.HasSuffix(lower, ".part") {
		isPart = true
		lower = strings.TrimSuffix(lower, ".part")
	}
	switch filepath.Ext(lower) {
	case ".ts":
		return "ts", isPart, true
	case ".mkv":
		return "mkv", isPart, true
	case ".webm":
		return "webm", isPart, true
	case ".mp4":
		return "mp4", isPart, true
	default:
		return "", false, false
	}
}

func stripPartAndExt(name string) string {
	trimmed := name
	if strings.HasSuffix(strings.ToLower(trimmed), ".part") {
		trimmed = trimmed[:len(trimmed)-len(".part")]
	}
	ext := filepath.Ext(trimmed)
	return strings.TrimSuffix(trimmed, ext)
}

func mediaExtFromPath(path string) string {
	ext, _, ok := classifyMediaName(filepath.Base(path))
	if !ok {
		return "ts"
	}
	return ext
}

func naturalLess(a, b string) bool {
	ia, ib := 0, 0
	for ia < len(a) && ib < len(b) {
		ca, cb := a[ia], b[ib]
		if isDigit(ca) && isDigit(cb) {
			ea := ia
			for ea < len(a) && isDigit(a[ea]) {
				ea++
			}
			eb := ib
			for eb < len(b) && isDigit(b[eb]) {
				eb++
			}
			na := strings.TrimLeft(a[ia:ea], "0")
			nb := strings.TrimLeft(b[ib:eb], "0")
			if len(na) != len(nb) {
				return len(na) < len(nb)
			}
			if na != nb {
				return na < nb
			}
			if ea-ia != eb-ib {
				return ea-ia < eb-ib
			}
			ia, ib = ea, eb
			continue
		}
		if ca != cb {
			la := lowerASCII(ca)
			lb := lowerASCII(cb)
			if la != lb {
				return la < lb
			}
			return ca < cb
		}
		ia++
		ib++
	}
	return len(a) < len(b)
}

func isDigit(b byte) bool {
	return b >= '0' && b <= '9'
}

func lowerASCII(b byte) byte {
	if b >= 'A' && b <= 'Z' {
		return b + ('a' - 'A')
	}
	return b
}

func pathKey(p string) string {
	clean := filepath.Clean(p)
	if runtime.GOOS == "windows" {
		return strings.ToLower(clean)
	}
	return clean
}

func samePath(a, b string) bool {
	absA, errA := filepath.Abs(a)
	if errA != nil {
		absA = a
	}
	absB, errB := filepath.Abs(b)
	if errB != nil {
		absB = b
	}
	return pathKey(absA) == pathKey(absB)
}

func shortenFilename(filename string) (string, bool) {
	if len(filename) <= maxFilenameBytes {
		return filename, false
	}
	var base, compoundExt string
	if strings.HasSuffix(strings.ToLower(filename), ".part") {
		withoutPart := filename[:len(filename)-len(".part")]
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

func uniquePath(path string) (string, error) {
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
	return "", fmt.Errorf("could not find unique path for %s", filepath.Base(path))
}

func reserveTempPart(dir, finalName string) (string, error) {
	ext := filepath.Ext(finalName)
	stem := strings.TrimSuffix(finalName, ext)
	for i := 0; i < 1000; i++ {
		candStem := stem
		if i > 0 {
			candStem = fmt.Sprintf("%s_merge_%d", stem, i)
		}
		name, _ := shortenFilename(candStem + ext + ".part")
		full := filepath.Join(dir, name)
		f, err := os.OpenFile(full, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
		if err != nil {
			if errors.Is(err, os.ErrExist) {
				continue
			}
			return "", err
		}
		_ = f.Close()
		return full, nil
	}
	return "", fmt.Errorf("could not reserve temp file for %s", finalName)
}

// findInputSidecar returns an existing UTF-8 title sidecar matching mediaPath if present.
func findInputSidecar(mediaPath string) string {
	dir := filepath.Dir(mediaPath)
	stem := stripPartAndExt(filepath.Base(mediaPath))
	candidates := []string{stem + ".txt", stem + "_title.txt"}
	for _, c := range candidates {
		name, _ := shortenFilename(c)
		p := filepath.Join(dir, name)
		if st, err := os.Stat(p); err == nil && !st.IsDir() {
			return p
		}
	}
	return ""
}

func saveOriginalTitlePath(mediaPath, title string) (string, error) {
	dir := filepath.Dir(mediaPath)
	stem := stripPartAndExt(filepath.Base(mediaPath))
	for i := 0; i < 1000; i++ {
		suffix := ""
		if i == 1 {
			suffix = "_title"
		} else if i > 1 {
			suffix = fmt.Sprintf("_title_%d", i)
		}
		sidecarName, _ := shortenFilename(stem + suffix + ".txt")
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

func escapeConcatPath(absPath string) string {
	slashed := filepath.ToSlash(absPath)
	return strings.ReplaceAll(slashed, "'", `'\''`)
}
