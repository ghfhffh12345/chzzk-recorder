package main

import (
	"bytes"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

const testChannelID = "6ccaebc2569f62344c6fc257f8f2b9ad"

func chdirTemp(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	orig, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Chdir(dir); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chdir(orig) })
	return dir
}

func TestAutoLoadConfigAndPrecedence(t *testing.T) {
	chdirTemp(t)
	raw := `{
		"output": "cfg_out",
		"format": "mkv",
		"quality": "720p60",
		"split": "30m",
		"lookback": "1h",
		"wait": false,
		"once": true,
		"poll_interval": "45s",
		"threads": 5,
		"duration": "2h",
		"ffmpeg": "bin/ffmpeg.exe",
		"continuity_report": "report.jsonl",
		"verbose": true,
		"quiet": true,
		"cookies": {
			"NID_AUT": "cfg_aut",
			"NID_SES": "cfg_ses"
		},
		"rclone": {
			"dest": "gdrive:vods",
			"path": "rclone",
			"config": "rclone.conf",
			"args": ["--bwlimit", "10M"],
			"concurrency": 4,
			"timeout": "0s"
		},
		"extra_unknown": 123
	}`
	if err := os.WriteFile("config.json", []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"CHZZK_NID_AUT": "env_aut",
	}
	getenv := func(k string) string { return env[k] }

	var stderr bytes.Buffer
	opts, loaded, code, err := resolveOptions([]string{testChannelID}, getenv, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("resolveOptions failed: code=%d err=%v", code, err)
	}
	if loaded != "config.json" {
		t.Fatalf("loaded=%q want config.json", loaded)
	}
	if opts.OutputDir != "cfg_out" || opts.Format != "mkv" || opts.Quality != "720p60" {
		t.Fatalf("unexpected core opts: %+v", opts)
	}
	if opts.SplitMinutes != 30 || opts.Lookback != time.Hour || opts.PollInterval != 45*time.Second || opts.Duration != 2*time.Hour {
		t.Fatalf("unexpected durations: %+v", opts)
	}
	if opts.Wait != false || opts.Once != true || opts.Verbose != true || opts.Quiet != true || opts.Threads != 5 {
		t.Fatalf("unexpected flags: %+v", opts)
	}
	// Per-key cookie merge: env overrides NID_AUT while config supplies NID_SES.
	if opts.Cookies.NIDAut != "env_aut" || opts.Cookies.NIDSes != "cfg_ses" {
		t.Fatalf("unexpected cookies: %+v", opts.Cookies)
	}
	if opts.RcloneDest != "gdrive:vods" || opts.RcloneConcurrency != 4 || opts.RcloneTimeout != 0 {
		t.Fatalf("unexpected rclone opts: %+v", opts)
	}
	if !reflect.DeepEqual(opts.RcloneArgsList, []string{"--bwlimit", "10M"}) {
		t.Fatalf("RcloneArgsList=%v", opts.RcloneArgsList)
	}

	// Explicit CLI flags override config.json and env vars (including zero/false values).
	opts, _, code, err = resolveOptions([]string{
		"-o", "cli_out",
		"-f", "ts",
		"--quality", "best",
		"--split", "0",
		"--lookback", "0s",
		"--wait=true",
		"--once=false",
		"--poll-interval", "2m",
		"--rclone-dest", "",
		"--rclone-args", "--tpslimit 4",
		"--nid-aut", "cli_aut",
		"--nid-ses", "",
		"--verbose=false",
		"--quiet=false",
		testChannelID,
	}, getenv, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("CLI override failed: code=%d err=%v", code, err)
	}
	if opts.OutputDir != "cli_out" || opts.Format != "ts" || opts.Quality != "best" {
		t.Fatalf("unexpected overridden core: %+v", opts)
	}
	if opts.SplitMinutes != 0 || opts.Lookback != 0 || opts.PollInterval != 2*time.Minute {
		t.Fatalf("unexpected overridden durations: %+v", opts)
	}
	if opts.Wait != true || opts.Once != false || opts.Verbose != false || opts.Quiet != false {
		t.Fatalf("unexpected overridden bools: %+v", opts)
	}
	if opts.RcloneDest != "" || opts.RcloneArgs != "--tpslimit 4" || opts.RcloneArgsList != nil {
		t.Fatalf("unexpected overridden rclone: %+v", opts)
	}
	if opts.Cookies.NIDAut != "cli_aut" || opts.Cookies.NIDSes != "" {
		t.Fatalf("unexpected overridden cookies: %+v", opts.Cookies)
	}
}

func TestExplicitConfigReplacesAutoLoadAndResolvesRelativePaths(t *testing.T) {
	dir := chdirTemp(t)
	if err := os.WriteFile("config.json", []byte(`{"format":"webm","output":"cwd_out"}`), 0o600); err != nil {
		t.Fatal(err)
	}

	sub := filepath.Join(dir, "sub")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	altPath := filepath.Join(sub, "alt.json")
	altJSON := `{
		"output": "vods",
		"ffmpeg": "tools/ffmpeg.exe",
		"continuity_report": "logs/c.jsonl",
		"rclone": {
			"path": "rclone",
			"config": "rclone.conf"
		}
	}`
	if err := os.WriteFile(altPath, []byte(altJSON), 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	opts, loaded, code, err := resolveOptions([]string{"--config", altPath, testChannelID}, nil, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("resolveOptions failed: code=%d err=%v", code, err)
	}
	if loaded != altPath {
		t.Fatalf("loaded=%q want %q", loaded, altPath)
	}
	// Format must come from default ("ts"), not from ./config.json ("webm").
	if opts.Format != "ts" {
		t.Fatalf("Format=%q want ts (alt config must replace ./config.json)", opts.Format)
	}
	if opts.OutputDir != filepath.Join(sub, "vods") {
		t.Fatalf("OutputDir=%q want %q", opts.OutputDir, filepath.Join(sub, "vods"))
	}
	if opts.FFmpegPath != filepath.Join(sub, "tools/ffmpeg.exe") {
		t.Fatalf("FFmpegPath=%q", opts.FFmpegPath)
	}
	if opts.RclonePath != "rclone" {
		t.Fatalf("RclonePath=%q want bare rclone", opts.RclonePath)
	}
	if opts.RcloneConfig != filepath.Join(sub, "rclone.conf") {
		t.Fatalf("RcloneConfig=%q", opts.RcloneConfig)
	}
	if opts.ReportPath != filepath.Join(sub, "logs/c.jsonl") {
		t.Fatalf("ReportPath=%q", opts.ReportPath)
	}

	// Explicit --config="" disables auto-load of ./config.json.
	opts, loaded, code, err = resolveOptions([]string{"--config=", testChannelID}, nil, &stderr)
	if err != nil || code != 0 || loaded != "" || opts.Format != "ts" || opts.OutputDir != "." {
		t.Fatalf("explicit empty --config failed: opts=%+v loaded=%q code=%d err=%v", opts, loaded, code, err)
	}
}

func TestRemovedFlagsAndValidationErrors(t *testing.T) {
	chdirTemp(t)
	var stderr bytes.Buffer

	// Removed --previous-hour flag is rejected.
	if _, _, code, err := resolveOptions([]string{"--previous-hour", testChannelID}, nil, &stderr); err == nil || code != 2 {
		t.Fatalf("expected exit 2 for --previous-hour, got code=%d err=%v", code, err)
	}
	// Bare integer --split is rejected.
	if _, _, code, err := resolveOptions([]string{"--split", "10", testChannelID}, nil, &stderr); err == nil || code != 2 {
		t.Fatalf("expected exit 2 for bare integer --split, got code=%d err=%v", code, err)
	}
	// Sub-minute --split is rejected.
	if _, _, code, err := resolveOptions([]string{"--split", "30s", testChannelID}, nil, &stderr); err == nil || code != 1 {
		t.Fatalf("expected exit 1 for 30s --split, got code=%d err=%v", code, err)
	}
	// Non-positive --poll-interval is rejected.
	if _, _, code, err := resolveOptions([]string{"--poll-interval", "0s", testChannelID}, nil, &stderr); err == nil || code != 1 {
		t.Fatalf("expected exit 1 for 0s --poll-interval, got code=%d err=%v", code, err)
	}
	// Cross-field check: rclone.dest from config requires split >= 1m.
	if err := os.WriteFile("config.json", []byte(`{"rclone":{"dest":"gdrive:vods"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, code, err := resolveOptions([]string{testChannelID}, nil, &stderr); err == nil || code != 1 || !strings.Contains(err.Error(), "--split >= 1m") {
		t.Fatalf("expected split >= 1m error, got code=%d err=%v", code, err)
	}
	// Overriding split on CLI satisfies config's rclone.dest.
	opts, _, code, err := resolveOptions([]string{"--split", "10m", testChannelID}, nil, &stderr)
	if err != nil || code != 0 || opts.SplitMinutes != 10 {
		t.Fatalf("expected CLI --split 10m to satisfy rclone.dest, got opts=%+v code=%d err=%v", opts, code, err)
	}
}
