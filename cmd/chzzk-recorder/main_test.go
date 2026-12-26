package main

import (
	"bytes"
	"errors"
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
	// Cross-field check: rclone.dest from config is now allowed with split=0.
	if err := os.WriteFile("config.json", []byte(`{"rclone":{"dest":"gdrive:vods"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, _, code, err := resolveOptions([]string{testChannelID}, nil, &stderr)
	if err != nil || code != 0 || opts.SplitMinutes != 0 || opts.RcloneDest != "gdrive:vods" {
		t.Fatalf("expected rclone.dest with split=0 to succeed, got opts=%+v code=%d err=%v", opts, code, err)
	}
	// Overriding split on CLI still works with config's rclone.dest.
	opts, _, code, err = resolveOptions([]string{"--split", "10m", testChannelID}, nil, &stderr)
	if err != nil || code != 0 || opts.SplitMinutes != 10 {
		t.Fatalf("expected CLI --split 10m to succeed, got opts=%+v code=%d err=%v", opts, code, err)
	}
	// Cross-field check: --delete-source requires --merge.
	if _, _, code, err := resolveOptions([]string{"--delete-source", testChannelID}, nil, &stderr); err == nil || code != 1 || !strings.Contains(err.Error(), "--delete-source requires --merge") {
		t.Fatalf("expected --delete-source requires --merge error, got code=%d err=%v", code, err)
	}
	// Invalid --merge-format is rejected.
	if _, _, code, err := resolveOptions([]string{"--merge", "--merge-format", "avi", testChannelID}, nil, &stderr); err == nil || code != 1 {
		t.Fatalf("expected error for invalid --merge-format, got code=%d err=%v", code, err)
	}
	// merge subcommand rejects --proxy.
	if _, _, code, err := resolveMergeOptions([]string{"--config=", "--proxy", "http://127.0.0.1:8080", "sample.ts"}, &stderr); err == nil || code != 2 {
		t.Fatalf("expected exit 2 for merge --proxy, got code=%d err=%v", code, err)
	}
}

func TestProxyPrecedenceAndEmptySemantics(t *testing.T) {
	chdirTemp(t)
	var stderr bytes.Buffer

	// config.json "" leaves env fallback enabled (DisableProxy=false, Proxy="").
	if err := os.WriteFile("config.json", []byte(`{"proxy":""}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, _, code, err := resolveOptions([]string{testChannelID}, nil, &stderr)
	if err != nil || code != 0 || opts.Proxy != "" || opts.DisableProxy {
		t.Fatalf("expected empty config proxy to stay unset, got proxy=%q disable=%v code=%d err=%v", opts.Proxy, opts.DisableProxy, code, err)
	}

	// config.json proxy is used when CHZZK_PROXY is empty or unset.
	if err := os.WriteFile("config.json", []byte(`{"proxy":"socks5://cfg:1080"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	opts, _, code, err = resolveOptions([]string{testChannelID}, func(k string) string {
		if k == "CHZZK_PROXY" {
			return "   "
		}
		return ""
	}, &stderr)
	if err != nil || code != 0 || opts.Proxy != "socks5://cfg:1080" || opts.DisableProxy {
		t.Fatalf("expected config proxy when CHZZK_PROXY blank, got proxy=%q disable=%v code=%d err=%v", opts.Proxy, opts.DisableProxy, code, err)
	}

	// CHZZK_PROXY overrides config.json proxy.
	opts, _, code, err = resolveOptions([]string{testChannelID}, func(k string) string {
		if k == "CHZZK_PROXY" {
			return "http://env:8080"
		}
		return ""
	}, &stderr)
	if err != nil || code != 0 || opts.Proxy != "http://env:8080" || opts.DisableProxy {
		t.Fatalf("expected CHZZK_PROXY override, got proxy=%q disable=%v code=%d err=%v", opts.Proxy, opts.DisableProxy, code, err)
	}

	// CLI --proxy overrides CHZZK_PROXY and config.json proxy.
	opts, _, code, err = resolveOptions([]string{"--proxy", "socks5h://cli:1081", testChannelID}, func(k string) string {
		if k == "CHZZK_PROXY" {
			return "http://env:8080"
		}
		return ""
	}, &stderr)
	if err != nil || code != 0 || opts.Proxy != "socks5h://cli:1081" || opts.DisableProxy {
		t.Fatalf("expected CLI --proxy override, got proxy=%q disable=%v code=%d err=%v", opts.Proxy, opts.DisableProxy, code, err)
	}

	// Explicit --proxy="" forces direct mode (DisableProxy=true), overriding CHZZK_PROXY and config.json.
	opts, _, code, err = resolveOptions([]string{"--proxy=", testChannelID}, func(k string) string {
		if k == "CHZZK_PROXY" {
			return "http://env:8080"
		}
		return ""
	}, &stderr)
	if err != nil || code != 0 || opts.Proxy != "" || !opts.DisableProxy {
		t.Fatalf("expected --proxy=\"\" to force direct, got proxy=%q disable=%v code=%d err=%v", opts.Proxy, opts.DisableProxy, code, err)
	}

	// Invalid --proxy and CHZZK_PROXY fail with exit 1 and redact credentials.
	if _, _, code, err := resolveOptions([]string{"--proxy", "socks4://u:supersecret@bad:1080", testChannelID}, nil, &stderr); err == nil || code != 1 || strings.Contains(err.Error(), "supersecret") {
		t.Fatalf("expected redacted exit 1 for invalid --proxy, got code=%d err=%v", code, err)
	}
	if _, _, code, err := resolveOptions([]string{"--config=", testChannelID}, func(k string) string {
		if k == "CHZZK_PROXY" {
			return "badhost:8080"
		}
		return ""
	}, &stderr); err == nil || code != 1 {
		t.Fatalf("expected exit 1 for invalid CHZZK_PROXY, got code=%d err=%v", code, err)
	}
}

func TestMergeConfigAndSubcommandOptions(t *testing.T) {
	dir := chdirTemp(t)
	sub := filepath.Join(dir, "cfg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	cfgPath := filepath.Join(sub, "c.json")
	raw := `{
		"output": "rec_out",
		"ffmpeg": "bin/ffmpeg.exe",
		"continuity_report": "logs/m.jsonl",
		"merge": {
			"enabled": true,
			"format": "mp4",
			"delete_source": true,
			"ffprobe": "bin/ffprobe.exe"
		}
	}`
	if err := os.WriteFile(cfgPath, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	var stderr bytes.Buffer
	opts, loaded, code, err := resolveOptions([]string{"--config", cfgPath, testChannelID}, nil, &stderr)
	if err != nil || code != 0 || loaded != cfgPath {
		t.Fatalf("record resolveOptions failed: code=%d loaded=%q err=%v", code, loaded, err)
	}
	if !opts.MergeEnabled || opts.MergeFormat != "mp4" || !opts.MergeDeleteSource || opts.FFprobePath != filepath.Join(sub, "bin/ffprobe.exe") {
		t.Fatalf("unexpected merge record opts: %+v", opts)
	}

	// CLI overrides config merge settings cleanly.
	opts, _, code, err = resolveOptions([]string{"--config", cfgPath, "--merge=false", "--delete-source=false", "--merge-format", "", testChannelID}, nil, &stderr)
	if err != nil || code != 0 || opts.MergeEnabled || opts.MergeDeleteSource || opts.MergeFormat != "" {
		t.Fatalf("unexpected overridden merge opts: %+v code=%d err=%v", opts, code, err)
	}

	// Merge subcommand inherits merge settings (but not recording output dir).
	mopts, loaded, code, err := resolveMergeOptions([]string{"--config", cfgPath, "sample.ts"}, &stderr)
	if err != nil || code != 0 || loaded != cfgPath {
		t.Fatalf("resolveMergeOptions failed: code=%d err=%v", code, err)
	}
	if mopts.OutputDir != "" || mopts.Format != "mp4" || !mopts.DeleteSource || mopts.FFprobePath != filepath.Join(sub, "bin/ffprobe.exe") {
		t.Fatalf("unexpected merge subcommand opts: %+v", mopts)
	}
	// Invalid --sort rejected.
	if _, _, code, err := resolveMergeOptions([]string{"--config=", "--sort", "random", "sample.ts"}, &stderr); err == nil || code != 1 {
		t.Fatalf("expected invalid --sort error, got code=%d err=%v", code, err)
	}
	// Subcommand CLI flags override config.
	mopts, _, code, err = resolveMergeOptions([]string{"--config", cfgPath, "-o", "out", "-f", "mkv", "--delete-source=false", "--include-part", "--sort", "natural", "a.ts", "b.ts"}, &stderr)
	if err != nil || code != 0 {
		t.Fatalf("merge subcommand CLI override failed: code=%d err=%v", code, err)
	}
	if mopts.OutputDir != "out" || mopts.Format != "mkv" || mopts.DeleteSource || !mopts.IncludePart || mopts.Sort != "natural" || len(mopts.Targets) != 2 {
		t.Fatalf("unexpected overridden merge subcommand opts: %+v", mopts)
	}
}

func TestVersionFlagAndFormatter(t *testing.T) {
	chdirTemp(t)
	// Broken config.json must not block --version.
	if err := os.WriteFile("config.json", []byte(`{invalid`), 0o600); err != nil {
		t.Fatal(err)
	}

	var stderr bytes.Buffer
	for _, arg := range []string{"--version", "-version"} {
		_, loaded, code, err := resolveOptions([]string{arg}, nil, &stderr)
		if !errors.Is(err, errShowVersion) || code != 0 || loaded != "" {
			t.Fatalf("%s: expected errShowVersion with exit 0 and no config load, got loaded=%q code=%d err=%v", arg, loaded, code, err)
		}
	}

	orig := version
	t.Cleanup(func() { version = orig })

	version = "dev"
	if got := formatVersion(); got != "chzzk-recorder dev" {
		t.Fatalf("formatVersion()=%q want %q", got, "chzzk-recorder dev")
	}
	version = "0.1.0"
	if got := formatVersion(); got != "chzzk-recorder 0.1.0" {
		t.Fatalf("formatVersion()=%q want %q", got, "chzzk-recorder 0.1.0")
	}
	version = "   "
	if got := formatVersion(); got != "chzzk-recorder dev" {
		t.Fatalf("formatVersion()=%q want %q", got, "chzzk-recorder dev")
	}
}
