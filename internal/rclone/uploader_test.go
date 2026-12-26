package rclone

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"chzzk-recorder/internal/report"
)

func TestParseDest(t *testing.T) {
	tests := []struct {
		in       string
		wantName string
		wantBase string
		wantErr  bool
	}{
		{"gdrive:chzzk/rec", "gdrive", "chzzk/rec", false},
		{"gdrive:", "gdrive", "", false},
		{"my-sftp_1:/srv/rec/", "my-sftp_1", "/srv/rec/", false},
		{"", "", "", true},
		{"just/a/path", "", "", true},
		{`C:\recordings`, "", "", true},
		{"D:/recordings", "", "", true},
		{"-bad:path", "", "", true},
		{"bad/name:path", "", "", true},
	}
	for _, tc := range tests {
		name, base, err := ParseDest(tc.in)
		if (err != nil) != tc.wantErr {
			t.Errorf("ParseDest(%q) err=%v wantErr=%v", tc.in, err, tc.wantErr)
			continue
		}
		if name != tc.wantName || base != tc.wantBase {
			t.Errorf("ParseDest(%q) = (%q,%q), want (%q,%q)", tc.in, name, base, tc.wantName, tc.wantBase)
		}
	}
}

func TestParseArgs(t *testing.T) {
	args, err := ParseArgs(`--bwlimit 10M --header "X-Test: a\"b" --dir "C:\foo\bar" 'single quoted'`)
	if err != nil {
		t.Fatalf("ParseArgs failed: %v", err)
	}
	want := []string{"--bwlimit", "10M", "--header", `X-Test: a"b`, "--dir", `C:\foo\bar`, "single quoted"}
	if !slices.Equal(args, want) {
		t.Fatalf("got %#v want %#v", args, want)
	}
	if _, err := ParseArgs(`--bwlimit "10M`); err == nil {
		t.Fatalf("expected error for unclosed quote")
	}
}

func TestJoinRemote(t *testing.T) {
	cases := []struct {
		dest   string
		folder string
		file   string
		want   string
	}{
		{"gdrive:", "live (1)", "a.ts", "gdrive:live (1)/a.ts"},
		{"gdrive:chzzk/", "live (1)", "a.ts", "gdrive:chzzk/live (1)/a.ts"},
		{"box:/srv/rec", "live (1)", "a.ts", "box:/srv/rec/live (1)/a.ts"},
		{"box:/", "live (1)", "a.ts", "box:/live (1)/a.ts"},
	}
	for _, tc := range cases {
		name, base, err := ParseDest(tc.dest)
		if err != nil {
			t.Fatal(err)
		}
		u := &Uploader{remotePrefix: name + ":", remoteBase: base}
		if got := u.JoinRemote(tc.folder, tc.file); got != tc.want {
			t.Errorf("JoinRemote(%q,%q,%q)=%q want %q", tc.dest, tc.folder, tc.file, got, tc.want)
		}
	}
}

func TestVerifyRemoteConfigured(t *testing.T) {
	var seenArgs []string
	runner := func(_ context.Context, _ string, args []string) ([]byte, error) {
		seenArgs = append([]string(nil), args...)
		return []byte("other:\ngdrive:\n"), nil
	}
	if err := verifyRemoteConfigured(runner, "rclone", `C:\cfg\rclone.conf`, "gdrive"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	want := []string{"listremotes", "--config", `C:\cfg\rclone.conf`}
	if !slices.Equal(seenArgs, want) {
		t.Fatalf("args=%v want=%v", seenArgs, want)
	}
	if err := verifyRemoteConfigured(runner, "rclone", "", "missing"); err == nil {
		t.Fatalf("expected error for missing remote")
	}
}

func TestUploaderRetryConcurrencyAndRedaction(t *testing.T) {
	dir := t.TempDir()
	f1 := filepath.Join(dir, "seg_001.ts")
	f2 := filepath.Join(dir, "seg_002.ts")
	if err := os.WriteFile(f1, []byte("chunk1"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(f2, []byte("chunk2"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu       sync.Mutex
		attempts = make(map[string]int)
		events   []report.Event
		logs     []string
		active   atomic.Int32
		maxAct   atomic.Int32
	)

	runner := func(_ context.Context, _ string, args []string) ([]byte, error) {
		if len(args) > 0 && args[0] == "listremotes" {
			return []byte("remote:\n"), nil
		}
		cur := active.Add(1)
		defer active.Add(-1)
		for {
			prev := maxAct.Load()
			if cur <= prev || maxAct.CompareAndSwap(prev, cur) {
				break
			}
		}
		// Keep both workers briefly overlapping to verify concurrency == 2.
		time.Sleep(40 * time.Millisecond)

		src := args[len(args)-2]
		mu.Lock()
		attempts[src]++
		n := attempts[src]
		mu.Unlock()

		if src == f1 && n < 3 {
			return []byte("upload error https://secret.example/token?a=1 NID_AUT=secret"), &exec.ExitError{}
		}
		_ = os.Remove(src)
		return nil, nil
	}

	u, err := New(Config{
		Dest:        "remote:chzzk",
		RclonePath:  "go", // exists on PATH during go test
		ExtraArgs:   "--bwlimit 10M",
		Concurrency: 2,
		RetryBase:   15 * time.Millisecond,
		RetryMax:    50 * time.Millisecond,
		Runner:      runner,
		OnEvent: func(ev report.Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
		OnLog: func(level, msg string) {
			mu.Lock()
			logs = append(logs, level+":"+msg)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}

	if !u.Enqueue(Task{LocalPath: f1, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 6}) {
		t.Fatalf("expected enqueue f1")
	}
	if u.Enqueue(Task{LocalPath: f1, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 6}) {
		t.Fatalf("expected duplicate f1 rejected")
	}
	if !u.Enqueue(Task{LocalPath: f2, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 6}) {
		t.Fatalf("expected enqueue f2")
	}

	if abandoned := u.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned, got %d", abandoned)
	}
	if maxAct.Load() < 2 {
		t.Fatalf("expected concurrency >= 2, got max active=%d", maxAct.Load())
	}
	if _, err := os.Stat(f1); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected f1 removed after retry success, err=%v", err)
	}
	if _, err := os.Stat(f2); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("expected f2 removed, err=%v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if attempts[f1] != 3 || attempts[f2] != 1 {
		t.Fatalf("unexpected attempts: %+v", attempts)
	}
	for _, l := range logs {
		if strings.Contains(l, "token?a=1") || strings.Contains(l, "NID_AUT=secret") {
			t.Fatalf("log leaked secret: %s", l)
		}
	}
	for _, ev := range events {
		if strings.Contains(ev.Reason, "http") || strings.Contains(ev.FileName, string(os.PathSeparator)) || strings.Contains(ev.Reason, "remote:chzzk") {
			t.Fatalf("report event leaked path/url/remote: %+v", ev)
		}
	}
}

func TestUploaderDrainTimeoutAndCancel(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "stuck.ts")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu     sync.Mutex
		events []report.Event
	)
	u, err := New(Config{
		Dest:         "remote:chzzk",
		RclonePath:   "go",
		SkipProbe:    true,
		Concurrency:  1,
		DrainTimeout: 80 * time.Millisecond,
		RetryBase:    10 * time.Second,
		RetryMax:     10 * time.Second,
		Runner: func(ctx context.Context, _ string, _ []string) ([]byte, error) {
			<-ctx.Done()
			return nil, ctx.Err()
		},
		OnEvent: func(ev report.Event) {
			mu.Lock()
			events = append(events, ev)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	u.Enqueue(Task{LocalPath: f, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 4})
	abandoned := u.Drain(context.Background())
	if abandoned != 1 {
		t.Fatalf("expected 1 abandoned, got %d", abandoned)
	}
	if _, err := os.Stat(f); err != nil {
		t.Fatalf("expected local file preserved on timeout: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	foundAbandoned := false
	for _, ev := range events {
		if ev.State == "abandoned" && ev.Category == "timeout" {
			foundAbandoned = true
		}
	}
	if !foundAbandoned {
		t.Fatalf("expected abandoned timeout event, got %+v", events)
	}
}

func TestExtraArgsListPassedVerbatim(t *testing.T) {
	dir := t.TempDir()
	f := filepath.Join(dir, "chunk.ts")
	if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
		t.Fatal(err)
	}
	var gotArgs []string
	u, err := New(Config{
		Dest:          "remote:chzzk",
		RclonePath:    "go",
		SkipProbe:     true,
		ExtraArgs:     "--ignored-when-list-set",
		ExtraArgsList: []string{"--header", "X-Test: a b"},
		Concurrency:   1,
		Runner: func(_ context.Context, _ string, args []string) ([]byte, error) {
			gotArgs = append([]string(nil), args...)
			_ = os.Remove(f)
			return nil, nil
		},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	u.Enqueue(Task{LocalPath: f, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 4})
	if abandoned := u.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned, got %d", abandoned)
	}
	found := false
	for i := 0; i+1 < len(gotArgs); i++ {
		if gotArgs[i] == "--header" && gotArgs[i+1] == "X-Test: a b" {
			found = true
			break
		}
	}
	if !found {
		t.Fatalf("expected verbatim ExtraArgsList in %v", gotArgs)
	}
}

func TestUploaderDrainWakesAllIdleWorkers(t *testing.T) {
	t.Run("no_pending_tasks", func(t *testing.T) {
		u, err := New(Config{
			Dest:         "remote:chzzk",
			RclonePath:   "go",
			SkipProbe:    true,
			Concurrency:  4,
			DrainTimeout: 2 * time.Second,
			Runner: func(_ context.Context, _ string, _ []string) ([]byte, error) {
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		time.Sleep(50 * time.Millisecond)

		start := time.Now()
		abandoned := u.Drain(context.Background())
		elapsed := time.Since(start)
		if abandoned != 0 {
			t.Fatalf("expected 0 abandoned, got %d", abandoned)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Drain hung waiting on idle workers: elapsed=%s", elapsed)
		}
	})

	t.Run("single_task_with_idle_siblings", func(t *testing.T) {
		dir := t.TempDir()
		f := filepath.Join(dir, "only.ts")
		if err := os.WriteFile(f, []byte("data"), 0o644); err != nil {
			t.Fatal(err)
		}
		u, err := New(Config{
			Dest:         "remote:chzzk",
			RclonePath:   "go",
			SkipProbe:    true,
			Concurrency:  4,
			DrainTimeout: 2 * time.Second,
			Runner: func(_ context.Context, _ string, _ []string) ([]byte, error) {
				time.Sleep(25 * time.Millisecond)
				_ = os.Remove(f)
				return nil, nil
			},
		})
		if err != nil {
			t.Fatalf("New failed: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
		u.Enqueue(Task{LocalPath: f, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 4})

		start := time.Now()
		abandoned := u.Drain(context.Background())
		elapsed := time.Since(start)
		if abandoned != 0 {
			t.Fatalf("expected 0 abandoned, got %d", abandoned)
		}
		if elapsed > 500*time.Millisecond {
			t.Fatalf("Drain hung waiting on idle sibling workers: elapsed=%s", elapsed)
		}
	})
}

func TestUploaderOnUploadedCallback(t *testing.T) {
	dir := t.TempDir()
	good := filepath.Join(dir, "good.ts")
	empty := filepath.Join(dir, "empty.ts")
	if err := os.WriteFile(good, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(empty, nil, 0o644); err != nil {
		t.Fatal(err)
	}

	var (
		mu   sync.Mutex
		done []string
	)
	u, err := New(Config{
		Dest:        "remote:chzzk",
		RclonePath:  "go",
		SkipProbe:   true,
		Concurrency: 1,
		Runner: func(_ context.Context, _ string, args []string) ([]byte, error) {
			_ = os.Remove(args[len(args)-2])
			return nil, nil
		},
		OnUploaded: func(localPath string) {
			mu.Lock()
			done = append(done, localPath)
			mu.Unlock()
		},
	})
	if err != nil {
		t.Fatalf("New failed: %v", err)
	}
	u.Enqueue(Task{LocalPath: good, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 2})
	u.Enqueue(Task{LocalPath: empty, RemoteFolder: "live (1)", LiveID: 1, Rendition: "1080p", Bytes: 0})
	if abandoned := u.Drain(context.Background()); abandoned != 0 {
		t.Fatalf("expected 0 abandoned, got %d", abandoned)
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Contains(done, good) || !slices.Contains(done, empty) {
		t.Fatalf("expected OnUploaded for both files, got %v", done)
	}
}
