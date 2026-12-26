package recorder

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

func generateTestFMP4HLS(t *testing.T, outDir string) (initData []byte, segFiles []string) {
	t.Helper()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	cmd := exec.Command(ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=640x360:rate=30:duration=4",
		"-f", "lavfi", "-i", "sine=frequency=440:duration=4",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0",
		"-c:a", "aac", "-b:a", "64k",
		"-f", "hls",
		"-hls_time", "1",
		"-hls_playlist_type", "vod",
		"-hls_segment_type", "fmp4",
		"-hls_fmp4_init_filename", "init.mp4",
		"-hls_segment_filename", "seg_%d.m4s",
		"stream.m3u8",
	)
	cmd.Dir = outDir
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg generate failed: %v\n%s", err, string(out))
	}
	initData, err = os.ReadFile(filepath.Join(outDir, "init.mp4"))
	if err != nil {
		t.Fatalf("read init.mp4: %v", err)
	}
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "seg_") && strings.HasSuffix(e.Name(), ".m4s") {
			segFiles = append(segFiles, e.Name())
		}
	}
	if len(segFiles) < 2 {
		t.Fatalf("expected >=2 fMP4 segments, got %d", len(segFiles))
	}
	return initData, segFiles
}

func TestEndToEndHighestQualityAndFailover(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}

	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, err := os.ReadFile(filepath.Join(hlsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		segBytes[name] = b
	}

	var mu sync.Mutex
	failPrimaryOnce := true
	primaryFailed := false
	backupServed := false

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/testchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
		pb := map[string]any{
			"media": []map[string]any{
				{
					"mediaId":  "HLS",
					"protocol": "HLS",
					"path":     srvURL + "/backup/master.m3u8",
				},
				{
					"mediaId":  "LLHLS",
					"protocol": "HLS",
					"path":     srvURL + "/primary/master.m3u8",
				},
			},
		}
		pbJSON, _ := json.Marshal(pb)
		resp := map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":            "OPEN",
				"liveId":            999,
				"liveTitle":         "Synthetic Test Stream",
				"adult":             false,
				"timeMachineActive": false,
				"channel":           map[string]string{"channelName": "TestChan"},
				"livePlaybackJson":  string(pbJSON),
			},
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(resp)
	})

	masterHandler := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, `#EXTM3U
#EXT-X-VERSION:7
#EXT-X-STREAM-INF:BANDWIDTH=600000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS="avc1.4d401e,mp4a.40.2"
%s/360p/chunklist.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=8192000,RESOLUTION=1920x1080,FRAME-RATE=60.000,CODECS="avc1.64002a,mp4a.40.2"
%s/1080p60/chunklist.m3u8
#EXT-X-STREAM-INF:BANDWIDTH=128000,CODECS="mp4a.40.2"
%s/audioOnly/chunklist.m3u8
`, srvURL+prefix, srvURL+prefix, srvURL+prefix)
		}
	}
	mux.HandleFunc("/primary/master.m3u8", masterHandler("/primary"))
	mux.HandleFunc("/backup/master.m3u8", masterHandler("/backup"))

	playlistHandler := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/1080p60/init.mp4\"\n", srvURL+prefix)
			baseTime := time.Date(2026, 12, 25, 8, 0, 0, 0, time.UTC)
			for i, name := range segFiles {
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/1080p60/%s\n", srvURL+prefix, name)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		}
	}
	mux.HandleFunc("/primary/1080p60/chunklist.m3u8", playlistHandler("/primary"))
	mux.HandleFunc("/backup/1080p60/chunklist.m3u8", playlistHandler("/backup"))
	mux.HandleFunc("/primary/1080p60/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/backup/1080p60/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/primary/1080p60/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		mu.Lock()
		if name == segFiles[1] && failPrimaryOnce {
			failPrimaryOnce = false
			primaryFailed = true
			mu.Unlock()
			http.Error(w, "simulated transient error", http.StatusInternalServerError)
			return
		}
		mu.Unlock()
		_, _ = w.Write(segBytes[name])
	})
	mux.HandleFunc("/backup/1080p60/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		mu.Lock()
		backupServed = true
		mu.Unlock()
		_, _ = w.Write(segBytes[name])
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	reportPath := filepath.Join(outDir, "continuity.jsonl")
	rec, err := New(Options{
		ChannelID:  "testchan",
		OutputDir:  outDir,
		Format:     "ts",
		Quality:    "best",
		Once:       true,
		ReportPath: reportPath,
		APIBaseURL: srv.URL + "/service/v3/channels/%s/live-detail",
		Quiet:      true,
		Out:        os.Stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("Recorder.Run failed: %v", err)
	}

	mu.Lock()
	pf, bs := primaryFailed, backupServed
	mu.Unlock()
	if !pf || !bs {
		t.Fatalf("expected failover to trigger: primaryFailed=%v backupServed=%v", pf, bs)
	}

	// Verify output .ts exists and is valid via ffprobe.
	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var tsFile string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ts") {
			tsFile = filepath.Join(outDir, e.Name())
		}
	}
	if tsFile == "" {
		t.Fatalf("no finalized .ts file found in %s", outDir)
	}
	probe, err := exec.Command("ffprobe", "-v", "error", "-show_entries", "stream=codec_type,width,height", "-of", "csv=p=0", tsFile).Output()
	if err != nil {
		t.Fatalf("ffprobe failed: %v", err)
	}
	outStr := string(probe)
	if !strings.Contains(outStr, "video,640,360") || !strings.Contains(outStr, "audio") {
		t.Fatalf("unexpected ffprobe output: %q", outStr)
	}

	// Verify continuity report was written and contains no URLs.
	repBytes, err := os.ReadFile(reportPath)
	if err != nil || len(repBytes) == 0 {
		t.Fatalf("expected non-empty continuity report: err=%v len=%d", err, len(repBytes))
	}
	if strings.Contains(string(repBytes), "http://") || strings.Contains(string(repBytes), "https://") {
		t.Fatalf("continuity report leaked URLs: %s", string(repBytes))
	}
}

func TestEndToEndAES128TS(t *testing.T) {
	hlsDir := t.TempDir()
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("ffmpeg not available")
	}
	cmd := exec.Command(ffmpeg,
		"-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=size=320x240:rate=15:duration=2",
		"-c:v", "libx264", "-preset", "ultrafast", "-g", "15",
		"-f", "mpegts", filepath.Join(hlsDir, "seg0.ts"),
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("ffmpeg ts gen failed: %v\n%s", err, string(out))
	}
	rawTS, err := os.ReadFile(filepath.Join(hlsDir, "seg0.ts"))
	if err != nil {
		t.Fatal(err)
	}
	key := []byte("0123456789abcdef")
	pad := aes.BlockSize - (len(rawTS) % aes.BlockSize)
	padded := append(append([]byte(nil), rawTS...), make([]byte, pad)...)
	for i := len(rawTS); i < len(padded); i++ {
		padded[i] = byte(pad)
	}
	var iv [16]byte
	binary.BigEndian.PutUint64(iv[8:], 5)
	blk, _ := aes.NewCipher(key)
	enc := make([]byte, len(padded))
	cipher.NewCBCEncrypter(blk, iv[:]).CryptBlocks(enc, padded)

	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/service/v3/channels/aeschan/live-detail":
			pb := fmt.Sprintf(`{"media":[{"mediaId":"HLS","protocol":"HLS","path":"%s/master.m3u8"}]}`, srvURL)
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"content": map[string]any{
					"status":           "OPEN",
					"liveId":           123,
					"liveTitle":        "AES Test",
					"channel":          map[string]string{"channelName": "AESChan"},
					"livePlaybackJson": pb,
				},
			})
		case "/master.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=320x240,FRAME-RATE=15\n%s/240p/list.m3u8\n", srvURL)
		case "/240p/list.m3u8":
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:5\n#EXT-X-KEY:METHOD=AES-128,URI=\"%s/key.bin\"\n#EXTINF:2.0,\n%s/seg0.ts\n#EXT-X-ENDLIST\n", srvURL, srvURL)
		case "/key.bin":
			_, _ = w.Write(key)
		case "/seg0.ts":
			_, _ = w.Write(enc)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	rec, err := New(Options{
		ChannelID:  "aeschan",
		OutputDir:  outDir,
		Format:     "mkv",
		Quality:    "best",
		Once:       true,
		APIBaseURL: srv.URL + "/service/v3/channels/%s/live-detail",
		Quiet:      true,
		Out:        os.Stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("AES recording failed: %v", err)
	}
	entries, _ := os.ReadDir(outDir)
	found := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".mkv") {
			if st, _ := os.Stat(filepath.Join(outDir, e.Name())); st.Size() > 0 {
				found = true
			}
		}
	}
	if !found {
		t.Fatalf("expected non-empty .mkv output")
	}
}

func TestEndToEndLLHLSPartFallbackAndDiscontinuitySplit(t *testing.T) {
	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, err := os.ReadFile(filepath.Join(hlsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		segBytes[name] = b
	}

	var mu sync.Mutex
	partFailed := false
	wholeFallback := false

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/llchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
		pb := fmt.Sprintf(`{"media":[{"mediaId":"LLHLS","protocol":"HLS","path":"%s/master.m3u8"}]}`, srvURL)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":           "OPEN",
				"liveId":           777,
				"liveTitle":        "LLHLS Test",
				"channel":          map[string]string{"channelName": "LLChan"},
				"livePlaybackJson": pb,
			},
		})
	})
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=640x360,FRAME-RATE=30,CODECS=\"avc1.4d401f,mp4a.40.2\"\n%s/360p/list.m3u8\n", srvURL)
	})
	mux.HandleFunc("/360p/list.m3u8", func(w http.ResponseWriter, r *http.Request) {
		baseTime := time.Date(2026, 12, 25, 9, 0, 0, 0, time.UTC)
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:9\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n#EXT-X-PART-INF:PART-TARGET=0.5\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/360p/init.mp4\"\n", srvURL)
		for i, name := range segFiles {
			if i == 2 {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
			if i == 0 {
				// Advertise partial segments whose part returns 500 -> must fall back cleanly to whole segment.
				fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"%s/360p/part0_0.m4s\"\n", srvURL)
				fmt.Fprintf(&b, "#EXT-X-PART:DURATION=0.5,URI=\"%s/360p/part0_1.m4s\"\n", srvURL)
			}
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/360p/%s\n", srvURL, name)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/360p/part0_0.m4s", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		partFailed = true
		mu.Unlock()
		http.Error(w, "bad part", http.StatusInternalServerError)
	})
	mux.HandleFunc("/360p/part0_1.m4s", func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "bad part", http.StatusInternalServerError)
	})
	mux.HandleFunc("/360p/", func(w http.ResponseWriter, r *http.Request) {
		name := filepath.Base(r.URL.Path)
		if name == segFiles[0] {
			mu.Lock()
			wholeFallback = true
			mu.Unlock()
		}
		_, _ = w.Write(segBytes[name])
	})

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	rec, err := New(Options{
		ChannelID:  "llchan",
		OutputDir:  outDir,
		Format:     "ts",
		Quality:    "best",
		Once:       true,
		Duration:   4 * time.Second,
		APIBaseURL: srv.URL + "/service/v3/channels/%s/live-detail",
		Quiet:      true,
		Out:        os.Stderr,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("LL-HLS test failed: %v", err)
	}
	mu.Lock()
	pf, wf := partFailed, wholeFallback
	mu.Unlock()
	if !pf || !wf {
		t.Fatalf("expected LL-HLS part failure + whole fallback: partFailed=%v wholeFallback=%v", pf, wf)
	}
	entries, _ := os.ReadDir(outDir)
	tsCount := 0
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ts") {
			if st, _ := os.Stat(filepath.Join(outDir, e.Name())); st.Size() > 0 {
				tsCount++
			}
		}
	}
	if tsCount < 2 {
		t.Fatalf("expected >=2 split .ts files across discontinuity boundary, got %d", tsCount)
	}
}

func TestReadSegmentListFiles(t *testing.T) {
	dir := t.TempDir()
	csvPath := filepath.Join(dir, "seglist.csv")
	content := "\"chunk,1.ts\",0.0,1.0\nchunk2.ts,1.0,2.0\npartial_unterminated.ts,2.0"
	if err := os.WriteFile(csvPath, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	got := readSegmentListFiles(csvPath, dir)
	want := []string{
		filepath.Join(dir, "chunk,1.ts"),
		filepath.Join(dir, "chunk2.ts"),
	}
	if len(got) != len(want) || got[0] != want[0] || got[1] != want[1] {
		t.Fatalf("got %#v want %#v", got, want)
	}
}

func TestParseSegmentListFilesReportsErrors(t *testing.T) {
	dir := t.TempDir()

	if _, err := parseSegmentListFiles(filepath.Join(dir, "missing.csv"), dir); err == nil {
		t.Fatalf("expected error for missing segment list file")
	}

	emptyPath := filepath.Join(dir, "empty.csv")
	if err := os.WriteFile(emptyPath, nil, 0o644); err != nil {
		t.Fatal(err)
	}
	if paths, err := parseSegmentListFiles(emptyPath, dir); err != nil || len(paths) != 0 {
		t.Fatalf("empty file: got paths=%v err=%v, want nil, nil", paths, err)
	}

	partialPath := filepath.Join(dir, "partial.csv")
	if err := os.WriteFile(partialPath, []byte("chunk1.ts,0.0"), 0o644); err != nil {
		t.Fatal(err)
	}
	if paths, err := parseSegmentListFiles(partialPath, dir); err != nil || len(paths) != 0 {
		t.Fatalf("unterminated line: got paths=%v err=%v, want nil, nil", paths, err)
	}

	badCSVPath := filepath.Join(dir, "bad.csv")
	if err := os.WriteFile(badCSVPath, []byte("\"unclosed.ts,0.0,1.0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := parseSegmentListFiles(badCSVPath, dir); err == nil {
		t.Fatalf("expected CSV parse error for malformed segment list")
	}
}

func TestRcloneAllowsSplitZero(t *testing.T) {
	rcloneBin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not available")
	}
	cfgPath := filepath.Join(t.TempDir(), "rclone.conf")
	cfgContent := fmt.Sprintf("[testremote]\ntype = alias\nremote = %s\n", t.TempDir())
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := New(Options{
		ChannelID:    "chan",
		OutputDir:    t.TempDir(),
		Format:       "ts",
		RcloneDest:   "testremote:chzzk",
		RclonePath:   rcloneBin,
		RcloneConfig: cfgPath,
		SplitMinutes: 0,
	})
	if err != nil {
		t.Fatalf("expected --rclone-dest with --split 0 to succeed, got %v", err)
	}
	_ = rec.Close()
}

func TestDeleteSourceRequiresMerge(t *testing.T) {
	_, err := New(Options{
		ChannelID:         "chan",
		OutputDir:         t.TempDir(),
		Format:            "ts",
		MergeEnabled:      false,
		MergeDeleteSource: true,
	})
	if err == nil || !strings.Contains(err.Error(), "--delete-source requires --merge") {
		t.Fatalf("expected --delete-source requires --merge error, got %v", err)
	}
}

func TestEndToEndRcloneSingleFileUploadAndDelete(t *testing.T) {
	rcloneBin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not available")
	}

	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, rerr := os.ReadFile(filepath.Join(hlsDir, name))
		if rerr != nil {
			t.Fatal(rerr)
		}
		segBytes[name] = b
	}

	longTitle := strings.Repeat("단일업로드_", 20)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/rcsingle/live-detail", func(w http.ResponseWriter, r *http.Request) {
		pb := fmt.Sprintf(`{"media":[{"mediaId":"HLS","protocol":"HLS","path":"%s/master.m3u8"}]}`, srvURL)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":            "OPEN",
				"liveId":            888,
				"openDate":          "2026-12-25 19:00:00",
				"liveTitle":         longTitle,
				"channel":           map[string]any{"channelName": "테스터"},
				"livePlaybackJson":  pb,
			},
		})
	})
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS=\"avc1.64001f,mp4a.40.2\"\n%s/360p/index.m3u8\n", srvURL)
	})
	mux.HandleFunc("/360p/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/360p/init.mp4\"\n", srvURL)
		for _, name := range segFiles {
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/360p/%s\n", srvURL, name)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/360p/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(segBytes[filepath.Base(r.URL.Path)])
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	remoteRoot := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "rclone.conf")
	cfgContent := fmt.Sprintf("[testremote]\ntype = alias\nremote = %s\n", remoteRoot)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	rec, err := New(Options{
		ChannelID:     "rcsingle",
		OutputDir:     outDir,
		Format:        "ts",
		Quality:       "best",
		SplitMinutes:  0,
		Once:          true,
		APIBaseURL:    srv.URL + "/service/v3/channels/%s/live-detail",
		Quiet:         true,
		Out:           os.Stderr,
		RcloneDest:    "testremote:chzzk",
		RclonePath:    rcloneBin,
		RcloneConfig:  cfgPath,
		RcloneTimeout: 30 * time.Second,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if abandoned := rec.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned, got %d", abandoned)
	}
	_ = rec.Close()

	// Local directory must have no leftover .ts or .txt files.
	localEntries, _ := os.ReadDir(outDir)
	for _, e := range localEntries {
		if strings.HasSuffix(e.Name(), ".ts") || strings.HasSuffix(e.Name(), ".txt") {
			t.Fatalf("expected uploaded single file removed locally, found %s", e.Name())
		}
	}
	chzzkDir := filepath.Join(remoteRoot, "chzzk")
	remoteDirs, err := os.ReadDir(chzzkDir)
	if err != nil || len(remoteDirs) != 1 {
		t.Fatalf("expected 1 remote folder, err=%v dirs=%v", err, remoteDirs)
	}
	uploaded, _ := os.ReadDir(filepath.Join(chzzkDir, remoteDirs[0].Name()))
	tsCount, txtCount := 0, 0
	for _, e := range uploaded {
		if strings.HasSuffix(e.Name(), ".ts") {
			tsCount++
		}
		if strings.HasSuffix(e.Name(), ".txt") {
			txtCount++
		}
	}
	if tsCount != 1 || txtCount != 1 {
		t.Fatalf("expected 1 .ts and 1 .txt uploaded, got ts=%d txt=%d", tsCount, txtCount)
	}
}

func TestEndToEndAutoMergeDiscontinuityWithRclone(t *testing.T) {
	rcloneBin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not available")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}

	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, rerr := os.ReadFile(filepath.Join(hlsDir, name))
		if rerr != nil {
			t.Fatal(rerr)
		}
		segBytes[name] = b
	}

	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/rcmerge/live-detail", func(w http.ResponseWriter, r *http.Request) {
		pb := fmt.Sprintf(`{"media":[{"mediaId":"LLHLS","protocol":"HLS","path":"%s/master.m3u8"}]}`, srvURL)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":           "OPEN",
				"liveId":           909,
				"openDate":         "2026-12-25 21:00:00",
				"liveTitle":        "Merge Rclone Test",
				"channel":          map[string]string{"channelName": "MergeChan"},
				"livePlaybackJson": pb,
			},
		})
	})
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-STREAM-INF:BANDWIDTH=4000000,RESOLUTION=640x360,FRAME-RATE=30,CODECS=\"avc1.4d401f,mp4a.40.2\"\n%s/360p/list.m3u8\n", srvURL)
	})
	mux.HandleFunc("/360p/list.m3u8", func(w http.ResponseWriter, r *http.Request) {
		baseTime := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/360p/init.mp4\"\n", srvURL)
		for i, name := range segFiles {
			if i == 2 {
				b.WriteString("#EXT-X-DISCONTINUITY\n")
			}
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/360p/%s\n", srvURL, name)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/360p/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(segBytes[filepath.Base(r.URL.Path)])
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	remoteRoot := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "rclone.conf")
	cfgContent := fmt.Sprintf("[testremote]\ntype = alias\nremote = %s\n", remoteRoot)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(t.TempDir(), "report.jsonl")

	rec, err := New(Options{
		ChannelID:         "rcmerge",
		OutputDir:         outDir,
		Format:            "ts",
		Quality:           "best",
		Once:              true,
		Duration:          6 * time.Second,
		APIBaseURL:        srv.URL + "/service/v3/channels/%s/live-detail",
		ReportPath:        reportPath,
		Quiet:             true,
		Out:               os.Stderr,
		RcloneDest:        "testremote:chzzk",
		RclonePath:        rcloneBin,
		RcloneConfig:      cfgPath,
		RcloneTimeout:     30 * time.Second,
		MergeEnabled:      true,
		MergeDeleteSource: false,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if abandoned := rec.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned, got %d", abandoned)
	}
	_ = rec.Close()

	// Original split files must stay locally (MergeDeleteSource=false).
	localEntries, _ := os.ReadDir(outDir)
	localTS := 0
	for _, e := range localEntries {
		if strings.HasSuffix(e.Name(), ".ts") {
			localTS++
		}
	}
	if localTS < 2 {
		t.Fatalf("expected >=2 original local .ts files kept, got %d", localTS)
	}

	// Remote must contain ONLY the single merged .ts file.
	chzzkDir := filepath.Join(remoteRoot, "chzzk")
	remoteDirs, err := os.ReadDir(chzzkDir)
	if err != nil || len(remoteDirs) != 1 {
		t.Fatalf("expected 1 remote folder, err=%v dirs=%v", err, remoteDirs)
	}
	uploaded, _ := os.ReadDir(filepath.Join(chzzkDir, remoteDirs[0].Name()))
	remoteTS := 0
	for _, e := range uploaded {
		if strings.HasSuffix(e.Name(), ".ts") {
			remoteTS++
		}
	}
	if remoteTS != 1 {
		t.Fatalf("expected exactly 1 merged .ts uploaded to remote, got %d (%v)", remoteTS, uploaded)
	}

	repBytes, _ := os.ReadFile(reportPath)
	repText := string(repBytes)
	if !strings.Contains(repText, `"kind":"merge"`) || !strings.Contains(repText, `"kind":"rclone_upload"`) {
		t.Fatalf("expected merge and rclone_upload events in report: %s", repText)
	}
	if strings.Contains(repText, "testremote:chzzk") || strings.Contains(repText, remoteRoot) || strings.Contains(repText, "http://") {
		t.Fatalf("report leaked remote path or URL: %s", repText)
	}
}

func TestEndToEndRcloneSegmentUploadAndDelete(t *testing.T) {
	rcloneBin, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone not available")
	}

	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, rerr := os.ReadFile(filepath.Join(hlsDir, name))
		if rerr != nil {
			t.Fatal(rerr)
		}
		segBytes[name] = b
	}

	longTitle := strings.Repeat("장문제목테스트_", 20)
	var srvURL string
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/rcchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
		pb := map[string]any{
			"media": []map[string]any{
				{"mediaId": "HLS", "protocol": "HLS", "path": srvURL + "/master.m3u8"},
			},
		}
		pbBytes, _ := json.Marshal(pb)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":            "OPEN",
				"liveId":            777,
				"openDate":          "2026-12-25 18:05:06",
				"liveTitle":         longTitle,
				"adult":             false,
				"timeMachineActive": false,
				"channel":           map[string]any{"channelName": "테스터"},
				"livePlaybackJson":  string(pbBytes),
			},
		})
	})
	mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS=\"avc1.64001f,mp4a.40.2\"\n%s/360p/index.m3u8\n", srvURL)
	})
	mux.HandleFunc("/360p/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/360p/init.mp4\"\n", srvURL)
		for _, name := range segFiles {
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/360p/%s\n", srvURL, name)
		}
		b.WriteString("#EXT-X-ENDLIST\n")
		_, _ = w.Write([]byte(b.String()))
	})
	mux.HandleFunc("/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
	mux.HandleFunc("/360p/", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(segBytes[filepath.Base(r.URL.Path)])
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	remoteRoot := t.TempDir()
	cfgPath := filepath.Join(t.TempDir(), "rclone.conf")
	cfgContent := fmt.Sprintf("[testremote]\ntype = alias\nremote = %s\n", remoteRoot)
	if err := os.WriteFile(cfgPath, []byte(cfgContent), 0o600); err != nil {
		t.Fatal(err)
	}
	reportPath := filepath.Join(t.TempDir(), "report.jsonl")

	rec, err := New(Options{
		ChannelID:         "rcchan",
		OutputDir:         outDir,
		Format:            "ts",
		Quality:           "best",
		SplitMinutes:      1,
		Once:              true,
		Duration:          6 * time.Second,
		APIBaseURL:        srv.URL + "/service/v3/channels/%s/live-detail",
		ReportPath:        reportPath,
		Quiet:             true,
		Out:               os.Stderr,
		RcloneDest:        "testremote:chzzk",
		RclonePath:        rcloneBin,
		RcloneConfig:      cfgPath,
		RcloneConcurrency: 2,
		RcloneTimeout:     30 * time.Second,
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	rec.splitSecondsOverride = 1

	if err := rec.Run(context.Background()); err != nil {
		t.Fatalf("Run failed: %v", err)
	}
	if abandoned := rec.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned uploads, got %d", abandoned)
	}
	_ = rec.Close()

	// Local output directory must have no leftover .ts, .txt, or empty broadcast folder.
	localEntries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, e := range localEntries {
		if strings.HasSuffix(e.Name(), ".ts") || strings.HasSuffix(e.Name(), ".txt") || e.IsDir() {
			t.Fatalf("expected uploaded local files and empty broadcast folder deleted, still found: %s", e.Name())
		}
	}

	// Remote folder must use openDate timestamp + (liveID) and contain >=2 .ts and matching .txt sidecars.
	chzzkDir := filepath.Join(remoteRoot, "chzzk")
	remoteDirs, err := os.ReadDir(chzzkDir)
	if err != nil {
		t.Fatalf("read remote chzzk dir: %v", err)
	}
	if len(remoteDirs) != 1 || !remoteDirs[0].IsDir() {
		t.Fatalf("expected exactly 1 broadcast subfolder, got %v", remoteDirs)
	}
	folderName := remoteDirs[0].Name()
	if !strings.HasPrefix(folderName, "[2026-12-25 18_05_06] 테스터 ") || !strings.HasSuffix(folderName, " (777)") {
		t.Fatalf("unexpected remote folder name: %q", folderName)
	}
	uploadedEntries, err := os.ReadDir(filepath.Join(chzzkDir, folderName))
	if err != nil {
		t.Fatal(err)
	}
	tsCount, txtCount := 0, 0
	for _, e := range uploadedEntries {
		if strings.HasSuffix(e.Name(), ".ts") {
			if st, serr := os.Stat(filepath.Join(chzzkDir, folderName, e.Name())); serr == nil && st.Size() > 0 {
				tsCount++
			}
		}
		if strings.HasSuffix(e.Name(), ".txt") {
			data, rerr := os.ReadFile(filepath.Join(chzzkDir, folderName, e.Name()))
			if rerr == nil && string(data) == longTitle {
				txtCount++
			}
		}
	}
	if tsCount < 2 || txtCount != tsCount {
		t.Fatalf("expected >=2 uploaded .ts and matching .txt sidecars, got ts=%d txt=%d", tsCount, txtCount)
	}

	repBytes, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatalf("read report: %v", err)
	}
	repText := string(repBytes)
	if !strings.Contains(repText, `"kind":"rclone_upload"`) || !strings.Contains(repText, `"state":"succeeded"`) {
		t.Fatalf("expected rclone_upload succeeded events in report: %s", repText)
	}
	if strings.Contains(repText, "testremote:chzzk") || strings.Contains(repText, remoteRoot) || strings.Contains(repText, "http://") {
		t.Fatalf("report leaked remote path or URL: %s", repText)
	}
}

type syncBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func TestEndToEndEndlistDoesNotRerecordWhenAPILagsOpen(t *testing.T) {
	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, err := os.ReadFile(filepath.Join(hlsDir, name))
		if err != nil {
			t.Fatal(err)
		}
		segBytes[name] = b
	}

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	var (
		mu             sync.Mutex
		playlistHits   int
		endlistServed  bool
		postEndlistHit int
		srvURL         string
	)
	mux := http.NewServeMux()
	mux.HandleFunc("/service/v3/channels/endchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		status := "OPEN"
		liveID := int64(500)
		title := "First Live"
		prefix := "/live500"
		if endlistServed {
			postEndlistHit++
			switch {
			case postEndlistHit <= 3:
				// Stale OPEN response after #EXT-X-ENDLIST.
				status, liveID = "OPEN", 500
			case postEndlistHit == 4:
				// Brief CLOSE transition.
				status, liveID = "CLOSE", 500
			case postEndlistHit <= 6:
				// Stale cache flapping back to OPEN for the ended broadcast.
				status, liveID = "OPEN", 500
			case postEndlistHit == 7:
				// Brand-new broadcast ID.
				status, liveID, title, prefix = "OPEN", 501, "Second Live", "/live501"
			default:
				status, liveID = "CLOSE", 501
				cancel()
			}
		}
		mu.Unlock()

		pb := fmt.Sprintf(`{"media":[{"mediaId":"HLS","protocol":"HLS","path":"%s%s/master.m3u8"}]}`, srvURL, prefix)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"code": 200,
			"content": map[string]any{
				"status":           status,
				"liveId":           liveID,
				"liveTitle":        title,
				"channel":          map[string]string{"channelName": "EndChan"},
				"livePlaybackJson": pb,
			},
		})
	})

	masterHandler := func(prefix string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS=\"avc1.64001f,mp4a.40.2\"\n%s%s/360p/index.m3u8\n", srvURL, prefix)
		}
	}
	mux.HandleFunc("/live500/master.m3u8", masterHandler("/live500"))
	mux.HandleFunc("/live501/master.m3u8", masterHandler("/live501"))

	writePlaylist := func(w http.ResponseWriter, prefix string, segs []string, endlist bool, baseTime time.Time) {
		var b strings.Builder
		b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:1\n#EXT-X-MEDIA-SEQUENCE:0\n")
		fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s%s/360p/init.mp4\"\n", srvURL, prefix)
		for i, name := range segs {
			fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
			fmt.Fprintf(&b, "#EXTINF:1.000,\n%s%s/360p/%s\n", srvURL, prefix, name)
		}
		if endlist {
			b.WriteString("#EXT-X-ENDLIST\n")
		}
		_, _ = w.Write([]byte(b.String()))
	}

	base500 := time.Date(2026, 12, 25, 10, 0, 0, 0, time.UTC)
	mux.HandleFunc("/live500/360p/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		playlistHits++
		hit := playlistHits
		if hit >= 2 {
			endlistServed = true
		}
		mu.Unlock()
		if hit == 1 {
			writePlaylist(w, "/live500", segFiles[:2], false, base500)
			return
		}
		writePlaylist(w, "/live500", segFiles, true, base500)
	})
	base501 := time.Date(2026, 12, 25, 11, 0, 0, 0, time.UTC)
	mux.HandleFunc("/live501/360p/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
		writePlaylist(w, "/live501", segFiles, true, base501)
	})
	for _, prefix := range []string{"/live500", "/live501"} {
		p := prefix
		mux.HandleFunc(p+"/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
		mux.HandleFunc(p+"/360p/", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(segBytes[filepath.Base(r.URL.Path)])
		})
	}

	srv := httptest.NewServer(mux)
	defer srv.Close()
	srvURL = srv.URL

	outDir := t.TempDir()
	reportPath := filepath.Join(outDir, "continuity.jsonl")
	var logs syncBuffer
	rec, err := New(Options{
		ChannelID:    "endchan",
		OutputDir:    outDir,
		Format:       "ts",
		Quality:      "best",
		Wait:         true,
		Once:         false,
		PollInterval: 25 * time.Millisecond,
		ReportPath:   reportPath,
		APIBaseURL:   srv.URL + "/service/v3/channels/%s/live-detail",
		Out:          &logs,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rec.Close() }()

	if err := rec.Run(ctx); err != nil {
		t.Fatalf("Run failed: %v", err)
	}

	entries, err := os.ReadDir(outDir)
	if err != nil {
		t.Fatal(err)
	}
	var tsFiles []string
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".ts") {
			st, serr := os.Stat(filepath.Join(outDir, e.Name()))
			if serr == nil && st.Size() > 0 {
				tsFiles = append(tsFiles, e.Name())
			}
		}
	}
	if len(tsFiles) != 2 {
		t.Fatalf("expected exactly 2 .ts files (one per liveId), got %d: %v\nlogs:\n%s", len(tsFiles), tsFiles, logs.String())
	}

	logStr := logs.String()
	if strings.Contains(logStr, "reconnecting to") {
		t.Fatalf("unexpected reconnect after #EXT-X-ENDLIST:\n%s", logStr)
	}
	if !strings.Contains(logStr, "broadcast ended for EndChan") || !strings.Contains(logStr, "broadcast 500 for EndChan already ended") {
		t.Fatalf("expected ended/already-ended log messages:\n%s", logStr)
	}

	repBytes, err := os.ReadFile(reportPath)
	if err != nil {
		t.Fatal(err)
	}
	repStr := string(repBytes)
	if !strings.Contains(repStr, `"live_id":500`) || !strings.Contains(repStr, `"live_id":501`) || strings.Count(repStr, `"reason":"broadcast_ended"`) != 2 {
		t.Fatalf("expected broadcast_ended boundary events for both 500 and 501:\n%s", repStr)
	}
}

func TestEndToEndLocalSplitFolderAndAutoMerge(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not available")
	}

	hlsDir := t.TempDir()
	initData, segFiles := generateTestFMP4HLS(t, hlsDir)
	segBytes := make(map[string][]byte)
	for _, name := range segFiles {
		b, rerr := os.ReadFile(filepath.Join(hlsDir, name))
		if rerr != nil {
			t.Fatal(rerr)
		}
		segBytes[name] = b
	}

	setupServer := func(liveID int64, title string, discontinuity bool) *httptest.Server {
		var srvURL string
		mux := http.NewServeMux()
		mux.HandleFunc("/service/v3/channels/splitchan/live-detail", func(w http.ResponseWriter, r *http.Request) {
			pb := fmt.Sprintf(`{"media":[{"mediaId":"HLS","protocol":"HLS","path":"%s/master.m3u8"}]}`, srvURL)
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"code": 200,
				"content": map[string]any{
					"status":           "OPEN",
					"liveId":           liveID,
					"openDate":         "2026-12-25 18:05:06",
					"liveTitle":        title,
					"channel":          map[string]string{"channelName": "테스터"},
					"livePlaybackJson": pb,
				},
			})
		})
		mux.HandleFunc("/master.m3u8", func(w http.ResponseWriter, r *http.Request) {
			fmt.Fprintf(w, "#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-STREAM-INF:BANDWIDTH=1000000,RESOLUTION=640x360,FRAME-RATE=30.000,CODECS=\"avc1.64001f,mp4a.40.2\"\n%s/360p/index.m3u8\n", srvURL)
		})
		mux.HandleFunc("/360p/index.m3u8", func(w http.ResponseWriter, r *http.Request) {
			baseTime := time.Date(2026, 12, 25, 9, 5, 6, 0, time.UTC)
			var b strings.Builder
			b.WriteString("#EXTM3U\n#EXT-X-VERSION:7\n#EXT-X-TARGETDURATION:2\n#EXT-X-MEDIA-SEQUENCE:0\n")
			fmt.Fprintf(&b, "#EXT-X-MAP:URI=\"%s/360p/init.mp4\"\n", srvURL)
			for i, name := range segFiles {
				if discontinuity && i == 2 {
					b.WriteString("#EXT-X-DISCONTINUITY\n")
				}
				fmt.Fprintf(&b, "#EXT-X-PROGRAM-DATE-TIME:%s\n", baseTime.Add(time.Duration(i)*time.Second).Format(time.RFC3339Nano))
				fmt.Fprintf(&b, "#EXTINF:1.000,\n%s/360p/%s\n", srvURL, name)
			}
			b.WriteString("#EXT-X-ENDLIST\n")
			_, _ = w.Write([]byte(b.String()))
		})
		mux.HandleFunc("/360p/init.mp4", func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(initData) })
		mux.HandleFunc("/360p/", func(w http.ResponseWriter, r *http.Request) {
			_, _ = w.Write(segBytes[filepath.Base(r.URL.Path)])
		})
		srv := httptest.NewServer(mux)
		srvURL = srv.URL
		return srv
	}

	t.Run("without_rclone_or_merge_uses_shared_broadcast_folder", func(t *testing.T) {
		longTitle := strings.Repeat("로컬폴더테스트_", 20)
		srv := setupServer(555, longTitle, true)
		defer srv.Close()

		outDir := t.TempDir()
		rec, err := New(Options{
			ChannelID:    "splitchan",
			OutputDir:    outDir,
			Format:       "ts",
			Quality:      "best",
			SplitMinutes: 1,
			Once:         true,
			Duration:     6 * time.Second,
			APIBaseURL:   srv.URL + "/service/v3/channels/%s/live-detail",
			Quiet:        true,
			Out:          os.Stderr,
		})
		if err != nil {
			t.Fatal(err)
		}
		rec.splitSecondsOverride = 1
		if err := rec.Run(context.Background()); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		_ = rec.Close()

		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		var dirs []os.DirEntry
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".ts") || strings.HasSuffix(e.Name(), ".txt") {
				t.Fatalf("unexpected chunk/sidecar in output root: %s", e.Name())
			}
			if e.IsDir() {
				dirs = append(dirs, e)
			}
		}
		if len(dirs) != 1 {
			t.Fatalf("expected exactly 1 broadcast folder in output root, got %d (%v)", len(dirs), entries)
		}
		folderName := dirs[0].Name()
		wantFolder := FormatRemoteFolder(
			time.Date(2026, 12, 25, 18, 5, 6, 0, time.FixedZone("KST", 9*3600)),
			555, "테스터", "splitchan", longTitle,
		)
		if folderName != wantFolder {
			t.Fatalf("folder=%q want %q", folderName, wantFolder)
		}
		subEntries, err := os.ReadDir(filepath.Join(outDir, folderName))
		if err != nil {
			t.Fatal(err)
		}
		tsCount, txtCount := 0, 0
		for _, e := range subEntries {
			if strings.HasSuffix(e.Name(), ".ts") {
				tsCount++
			}
			if strings.HasSuffix(e.Name(), ".txt") {
				data, rerr := os.ReadFile(filepath.Join(outDir, folderName, e.Name()))
				if rerr == nil && string(data) == longTitle {
					txtCount++
				}
			}
		}
		if tsCount < 2 || txtCount != tsCount {
			t.Fatalf("expected >=2 .ts chunks and matching .txt sidecars in broadcast folder, got ts=%d txt=%d", tsCount, txtCount)
		}
	})

	t.Run("auto_merge_keep_source_writes_root_and_keeps_chunks_in_folder", func(t *testing.T) {
		srv := setupServer(556, "Auto Merge Keep", false)
		defer srv.Close()

		outDir := t.TempDir()
		rec, err := New(Options{
			ChannelID:         "splitchan",
			OutputDir:         outDir,
			Format:            "ts",
			Quality:           "best",
			SplitMinutes:      1,
			Once:              true,
			Duration:          6 * time.Second,
			APIBaseURL:        srv.URL + "/service/v3/channels/%s/live-detail",
			Quiet:             true,
			Out:               os.Stderr,
			MergeEnabled:      true,
			MergeDeleteSource: false,
		})
		if err != nil {
			t.Fatal(err)
		}
		rec.splitSecondsOverride = 1
		if err := rec.Run(context.Background()); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		_ = rec.Close()

		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		rootTS := 0
		var subDirs []string
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".ts") {
				rootTS++
			}
			if e.IsDir() {
				subDirs = append(subDirs, e.Name())
			}
		}
		if rootTS != 1 {
			t.Fatalf("expected 1 merged .ts in output root, got %d (%v)", rootTS, entries)
		}
		if len(subDirs) != 1 {
			t.Fatalf("expected 1 broadcast folder kept, got %v", subDirs)
		}
		subEntries, _ := os.ReadDir(filepath.Join(outDir, subDirs[0]))
		chunkTS := 0
		for _, e := range subEntries {
			if strings.HasSuffix(e.Name(), ".ts") {
				chunkTS++
			}
		}
		if chunkTS < 2 {
			t.Fatalf("expected >=2 source chunks kept inside broadcast folder, got %d", chunkTS)
		}
	})

	t.Run("auto_merge_delete_source_writes_root_and_removes_empty_folder", func(t *testing.T) {
		srv := setupServer(557, "Auto Merge Clean", false)
		defer srv.Close()

		outDir := t.TempDir()
		rec, err := New(Options{
			ChannelID:         "splitchan",
			OutputDir:         outDir,
			Format:            "ts",
			Quality:           "best",
			SplitMinutes:      1,
			Once:              true,
			Duration:          6 * time.Second,
			APIBaseURL:        srv.URL + "/service/v3/channels/%s/live-detail",
			Quiet:             true,
			Out:               os.Stderr,
			MergeEnabled:      true,
			MergeDeleteSource: true,
		})
		if err != nil {
			t.Fatal(err)
		}
		rec.splitSecondsOverride = 1
		if err := rec.Run(context.Background()); err != nil {
			t.Fatalf("Run failed: %v", err)
		}
		_ = rec.Close()

		entries, err := os.ReadDir(outDir)
		if err != nil {
			t.Fatal(err)
		}
		rootTS := 0
		for _, e := range entries {
			if strings.HasSuffix(e.Name(), ".ts") {
				rootTS++
			}
			if e.IsDir() {
				t.Fatalf("expected empty broadcast folder removed after --delete-source, still found: %s", e.Name())
			}
		}
		if rootTS != 1 {
			t.Fatalf("expected 1 merged .ts in output root, got %d (%v)", rootTS, entries)
		}
	})
}
