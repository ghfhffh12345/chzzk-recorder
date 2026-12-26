package config

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestLoadFullConfigAndUnknownKeys(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	raw := `{
		"unknown_rekoda_key": {"nested": [1, 2, 3]},
		"output": "recordings",
		"format": "mkv",
		"quality": "1080p60",
		"split": "30m",
		"lookback": "1h",
		"wait": false,
		"once": true,
		"poll_interval": "45s",
		"threads": 4,
		"duration": "2h",
		"ffmpeg": "bin/ffmpeg.exe",
		"proxy": "socks5://user:pass@127.0.0.1:1080",
		"continuity_report": "logs/report.jsonl",
		"verbose": true,
		"quiet": false,
		"cookies": {
			"NID_AUT": "aut_val",
			"NID_SES": "ses_val",
			"extra_cookie": "ignored"
		},
		"rclone": {
			"dest": "gdrive:chzzk",
			"path": "rclone",
			"config": "rclone.conf",
			"args": ["--bwlimit", "10M"],
			"concurrency": 3,
			"timeout": "0s"
		},
		"merge": {
			"enabled": true,
			"format": "mp4",
			"delete_source": true,
			"ffprobe": "bin/ffprobe.exe"
		}
	}`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.BaseDir != dir {
		t.Fatalf("BaseDir=%q want %q", cfg.BaseDir, dir)
	}
	if *cfg.Format != "mkv" || *cfg.Split != "30m" || *cfg.Lookback != "1h" {
		t.Fatalf("unexpected core values: %+v", cfg)
	}
	if cfg.Proxy == nil || *cfg.Proxy != "socks5://user:pass@127.0.0.1:1080" {
		t.Fatalf("unexpected proxy: %v", cfg.Proxy)
	}
	if *cfg.Wait != false || *cfg.Once != true || *cfg.Threads != 4 {
		t.Fatalf("unexpected bool/int values: %+v", cfg)
	}
	if *cfg.Cookies.NIDAut != "aut_val" || *cfg.Cookies.NIDSes != "ses_val" {
		t.Fatalf("unexpected cookies")
	}
	if cfg.Rclone.Args == nil || !cfg.Rclone.Args.IsList {
		t.Fatalf("expected slice rclone.args, got %+v", cfg.Rclone.Args)
	}
	wantArgs := []string{"--bwlimit", "10M"}
	if !reflect.DeepEqual(cfg.Rclone.Args.List, wantArgs) {
		t.Fatalf("rclone.args=%v want %v", cfg.Rclone.Args.List, wantArgs)
	}
	if cfg.Merge == nil || !*cfg.Merge.Enabled || *cfg.Merge.Format != "mp4" || !*cfg.Merge.DeleteSource || *cfg.Merge.FFprobe != "bin/ffprobe.exe" {
		t.Fatalf("unexpected merge config: %+v", cfg.Merge)
	}
}

func TestLoadRcloneArgsStringAndNull(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "config.json")
	if err := os.WriteFile(path, []byte(`{"rclone":{"args":"--bwlimit 10M --tpslimit 4"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load failed: %v", err)
	}
	if cfg.Rclone.Args == nil || cfg.Rclone.Args.IsList || cfg.Rclone.Args.Str != "--bwlimit 10M --tpslimit 4" {
		t.Fatalf("unexpected args: %+v", cfg.Rclone.Args)
	}

	if err := os.WriteFile(path, []byte(`{"format":null,"rclone":{"args":null},"cookies":null}`), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(path)
	if err != nil {
		t.Fatalf("Load null fields failed: %v", err)
	}
	if cfg.Format != nil || cfg.Cookies != nil || cfg.Rclone.Args != nil {
		t.Fatalf("expected nil fields, got %+v", cfg)
	}
}

func TestLoadErrorsDoNotLeakSecrets(t *testing.T) {
	dir := t.TempDir()
	cases := []struct {
		name string
		body string
		want string
	}{
		{"syntax", `{"cookies":{"NID_AUT":"supersecret"}} broken`, "invalid JSON syntax"},
		{"type", `{"threads":"bad"}`, `field "threads"`},
		{"bad_args_type", `{"rclone":{"args":123}}`, "must be a string or array of strings"},
		{"bad_args_elem", `{"rclone":{"args":["--ok", 42]}}`, "element 1 must be a string"},
		{"bad_format", `{"format":"mp4"}`, "unsupported format"},
		{"split_sub_minute", `{"split":"30s"}`, "at least 1m"},
		{"split_non_whole", `{"split":"90s"}`, "whole number of minutes"},
		{"split_negative", `{"split":"-10m"}`, "must not be negative"},
		{"split_bare_int", `{"split":"10"}`, "Go duration format"},
		{"split_too_large", `{"split":"169h"}`, "at most 10080m"},
		{"poll_zero", `{"poll_interval":"0s"}`, "greater than 0"},
		{"lookback_negative", `{"lookback":"-5m"}`, "must not be negative"},
		{"duration_negative", `{"duration":"-1s"}`, "must not be negative"},
		{"threads_range", `{"threads":11}`, "between 1 and 10"},
		{"concurrency_zero", `{"rclone":{"concurrency":0}}`, "at least 1"},
		{"timeout_negative", `{"rclone":{"timeout":"-1m"}}`, "must not be negative"},
		{"bad_merge_format", `{"merge":{"format":"avi"}}`, "unsupported merge format"},
		{"bad_proxy_scheme", `{"proxy":"socks4://user:supersecret@host:1080"}`, "unsupported proxy scheme"},
		{"bad_proxy_no_scheme", `{"proxy":"127.0.0.1:8080"}`, "must include scheme"},
		{"bad_proxy_type", `{"proxy":123}`, `field "proxy"`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(dir, tc.name+".json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(path)
			if err == nil {
				t.Fatalf("expected error containing %q, got nil", tc.want)
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("error %q missing %q", err.Error(), tc.want)
			}
			if strings.Contains(err.Error(), "supersecret") {
				t.Fatalf("error leaked secret: %q", err.Error())
			}
		})
	}
}

func TestDiscover(t *testing.T) {
	dir := t.TempDir()
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	// Missing default config is silently skipped.
	p, found, err := Discover("", false)
	if err != nil || found || p != "" {
		t.Fatalf("got (%q,%v,%v) want (\"\",false,nil)", p, found, err)
	}

	// Explicit empty disables auto-load even when config.json exists.
	if err := os.WriteFile(DefaultFile, []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	p, found, err = Discover("", true)
	if err != nil || found || p != "" {
		t.Fatalf("explicit empty got (%q,%v,%v)", p, found, err)
	}

	// Default config found automatically.
	p, found, err = Discover("", false)
	if err != nil || !found || p != DefaultFile {
		t.Fatalf("auto got (%q,%v,%v)", p, found, err)
	}

	// Explicit missing file fails.
	if _, _, err := Discover("missing.json", true); err == nil {
		t.Fatal("expected error for missing explicit config")
	}

	// Explicit directory fails.
	sub := filepath.Join(dir, "subdir")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Discover(sub, true); err == nil {
		t.Fatal("expected error for directory config")
	}
}

func TestResolvePaths(t *testing.T) {
	base := filepath.Join(t.TempDir(), "cfgdir")
	if got := ResolvePath(base, "out"); got != filepath.Join(base, "out") {
		t.Fatalf("ResolvePath relative=%q", got)
	}
	abs := filepath.Join(t.TempDir(), "abs")
	if got := ResolvePath(base, abs); got != abs {
		t.Fatalf("ResolvePath abs=%q want %q", got, abs)
	}
	if got := ResolvePath(".", "out"); got != "out" {
		t.Fatalf("ResolvePath dot=%q want out", got)
	}
	if got := ResolveExecutable(base, "ffmpeg"); got != "ffmpeg" {
		t.Fatalf("ResolveExecutable bare=%q want ffmpeg", got)
	}
	if got := ResolveExecutable(base, "bin/ffmpeg.exe"); got != filepath.Join(base, "bin/ffmpeg.exe") {
		t.Fatalf("ResolveExecutable rel=%q", got)
	}
	if got := ResolveExecutable(base, abs); got != abs {
		t.Fatalf("ResolveExecutable abs=%q want %q", got, abs)
	}
}

func TestParseSplitDuration(t *testing.T) {
	if mins, err := ParseSplitDuration(0); err != nil || mins != 0 {
		t.Fatalf("0 got (%d,%v)", mins, err)
	}
	if mins, err := ParseSplitDuration(90 * time.Minute); err != nil || mins != 90 {
		t.Fatalf("90m got (%d,%v)", mins, err)
	}
	if _, err := ParseSplitDuration(59 * time.Second); err == nil {
		t.Fatal("expected error for 59s")
	}
	if _, err := ParseSplitDuration(61 * time.Second); err == nil {
		t.Fatal("expected error for 61s")
	}
}
