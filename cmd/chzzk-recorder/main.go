package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"sync/atomic"
	"syscall"
	"time"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/config"
	"chzzk-recorder/internal/merge"
	"chzzk-recorder/internal/rclone"
	"chzzk-recorder/internal/recorder"
	"chzzk-recorder/internal/report"
)

// version is injected at release build time via -ldflags "-X main.version=<version>".
var version = "dev"

var errShowVersion = errors.New("version requested")

func formatVersion() string {
	v := strings.TrimSpace(version)
	if v == "" {
		return "chzzk-recorder dev"
	}
	return "chzzk-recorder " + v
}

func main() {
	if len(os.Args) > 1 && os.Args[1] == "version" {
		if len(os.Args) > 2 {
			fmt.Fprintf(os.Stderr, "Usage: %s version\n", os.Args[0])
			os.Exit(2)
		}
		fmt.Fprintln(os.Stdout, formatVersion())
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "merge" {
		os.Exit(runMergeCommand(os.Args[2:], os.Stderr))
	}

	opts, loadedConfig, exitCode, err := resolveOptions(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
		if errors.Is(err, errShowVersion) {
			fmt.Fprintln(os.Stdout, formatVersion())
			return
		}
		if exitCode == 0 {
			os.Exit(0)
		}
		if exitCode != 2 {
			fmt.Fprintf(os.Stderr, "error: %s\n", chzzk.Redact(err.Error()))
		}
		os.Exit(exitCode)
	}
	if loadedConfig != "" && !opts.Quiet {
		fmt.Fprintf(os.Stderr, "loaded config: %s\n", chzzk.Redact(loadedConfig))
	}

	rec, err := recorder.New(opts)
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", chzzk.Redact(err.Error()))
		os.Exit(1)
	}
	defer func() { _ = rec.Close() }()

	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)

	recCtx, recCancel := context.WithCancel(context.Background())
	defer recCancel()
	postCtx, postCancel := context.WithCancel(context.Background())
	defer postCancel()
	stopSig := make(chan struct{})
	defer close(stopSig)
	var draining atomic.Bool

	go func() {
		for {
			select {
			case <-sigCh:
				if draining.Load() || recCtx.Err() != nil {
					postCancel()
					return
				}
				recCancel()
			case <-stopSig:
				return
			}
		}
	}()

	runErr := rec.RunWithPostContext(recCtx, postCtx)
	draining.Store(true)
	rec.Drain(postCtx)

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", chzzk.Redact(runErr.Error()))
		os.Exit(1)
	}
}

type mergeCLIOptions struct {
	Targets      []string
	OutputDir    string
	Format       string
	FFmpegPath   string
	FFprobePath  string
	DeleteSource bool
	IncludePart  bool
	Sort         string
	ReportPath   string
	Verbose      bool
	Quiet        bool
}

func runMergeCommand(args []string, errOut io.Writer) int {
	opts, loadedConfig, exitCode, err := resolveMergeOptions(args, errOut)
	if err != nil {
		if exitCode == 0 {
			return 0
		}
		if exitCode != 2 {
			fmt.Fprintf(errOut, "error: %s\n", chzzk.Redact(err.Error()))
		}
		return exitCode
	}
	if loadedConfig != "" && !opts.Quiet {
		fmt.Fprintf(errOut, "loaded config: %s\n", chzzk.Redact(loadedConfig))
	}

	logf := func(level, msg string) {
		if level == "debug" && !opts.Verbose {
			return
		}
		if opts.Quiet && level != "error" {
			return
		}
		ts := time.Now().Format("2006-01-02 15:04:05")
		fmt.Fprintf(errOut, "%s [%s] %s\n", ts, strings.ToUpper(level), chzzk.Redact(msg))
	}

	var rep *report.Writer
	if opts.ReportPath != "" {
		rep, err = report.Open(opts.ReportPath)
		if err != nil {
			fmt.Fprintf(errOut, "error: open continuity report: %s\n", chzzk.Redact(err.Error()))
			return 1
		}
		defer func() { _ = rep.Close() }()
	}

	groups, err := merge.DiscoverGroups(opts.Targets, merge.DiscoverOptions{
		IncludePart: opts.IncludePart,
		Sort:        opts.Sort,
	}, logf)
	if err != nil {
		fmt.Fprintf(errOut, "error: %s\n", chzzk.Redact(err.Error()))
		return 1
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sigCh := make(chan os.Signal, 2)
	signal.Notify(sigCh, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sigCh)
	stopSig := make(chan struct{})
	defer close(stopSig)
	go func() {
		select {
		case <-sigCh:
			cancel()
		case <-stopSig:
		}
	}()

	var failed bool
	for _, g := range groups {
		if ctx.Err() != nil {
			failed = true
			break
		}
		if _, err := merge.Run(ctx, g, merge.Options{
			FFmpegPath:   opts.FFmpegPath,
			FFprobePath:  opts.FFprobePath,
			OutputDir:    opts.OutputDir,
			Format:       opts.Format,
			DeleteSource: opts.DeleteSource,
			OnEvent: func(ev report.Event) {
				rep.Write(ev)
			},
			OnLog: logf,
		}); err != nil {
			failed = true
			logf("error", fmt.Sprintf("merge failed for group %s: %s", g.BaseName, chzzk.Redact(err.Error())))
		}
	}
	if failed {
		return 1
	}
	return 0
}

func resolveMergeOptions(args []string, errOut io.Writer) (mergeCLIOptions, string, int, error) {
	var (
		outputDir    string
		format       string
		ffmpegPath   string
		ffprobePath  string
		deleteSource bool
		includePart  bool
		sortMode     = "input"
		configPath   string
		reportPath   string
		verbose      bool
		quiet        bool
	)

	fs := flag.NewFlagSet("chzzk-recorder merge", flag.ContinueOnError)
	fs.SetOutput(errOut)

	fs.StringVar(&outputDir, "o", "", "Output directory (defaults to input file directory; alias for --output)")
	fs.StringVar(&outputDir, "output", "", "Output directory (defaults to input file directory)")
	fs.StringVar(&format, "f", "", "Output container format: ts, mkv, mp4, webm (default: keep input; alias for --format)")
	fs.StringVar(&format, "format", "", "Output container format: ts, mkv, mp4, webm (default: keep input)")
	fs.StringVar(&ffmpegPath, "ffmpeg", "", "Path to ffmpeg executable (defaults to PATH)")
	fs.StringVar(&ffprobePath, "ffprobe", "", "Path to ffprobe executable (defaults to PATH)")
	fs.BoolVar(&deleteSource, "delete-source", false, "Delete source files after ffprobe-verified merge/normalization")
	fs.BoolVar(&includePart, "include-part", false, "Include incomplete .part media files")
	fs.StringVar(&sortMode, "sort", sortMode, "Ordering for explicit file lists: input or natural")
	fs.StringVar(&configPath, "config", "", "Optional config.json path (replaces ./config.json; empty string disables auto-load)")
	fs.StringVar(&reportPath, "continuity-report", "", "Optional JSONL path for URL/cookie-free merge events")
	fs.BoolVar(&verbose, "v", false, "Enable verbose debug logging (alias for --verbose)")
	fs.BoolVar(&verbose, "verbose", false, "Enable verbose debug logging")
	fs.BoolVar(&quiet, "quiet", false, "Suppress progress output (errors still logged)")

	fs.Usage = func() {
		fmt.Fprintf(errOut, "Usage: %s merge [flags] <files-or-directory>\n\n", os.Args[0])
		fmt.Fprintf(errOut, "Losslessly normalize timestamps and merge recorded files (-c copy).\n\nFlags:\n")
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return mergeCLIOptions{}, "", 0, err
		}
		return mergeCLIOptions{}, "", 2, err
	}
	if fs.NArg() == 0 {
		fs.Usage()
		return mergeCLIOptions{}, "", 2, errors.New("expected at least one file or directory")
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	opts := mergeCLIOptions{
		Targets: fs.Args(),
		Sort:    "input",
	}

	var loadedConfig string
	cfgPath, found, err := config.Discover(configPath, visited["config"])
	if err != nil {
		return mergeCLIOptions{}, "", 1, err
	}
	if found {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return mergeCLIOptions{}, "", 1, err
		}
		if cfg.FFmpeg != nil {
			opts.FFmpegPath = config.ResolveExecutable(cfg.BaseDir, *cfg.FFmpeg)
		}
		if cfg.ContinuityReport != nil {
			opts.ReportPath = config.ResolvePath(cfg.BaseDir, *cfg.ContinuityReport)
		}
		if cfg.Verbose != nil {
			opts.Verbose = *cfg.Verbose
		}
		if cfg.Quiet != nil {
			opts.Quiet = *cfg.Quiet
		}
		if cfg.Merge != nil {
			if cfg.Merge.Format != nil {
				opts.Format = strings.TrimSpace(*cfg.Merge.Format)
			}
			if cfg.Merge.DeleteSource != nil {
				opts.DeleteSource = *cfg.Merge.DeleteSource
			}
			if cfg.Merge.FFprobe != nil {
				opts.FFprobePath = config.ResolveExecutable(cfg.BaseDir, *cfg.Merge.FFprobe)
			}
		}
		loadedConfig = cfgPath
	}

	if visited["o"] || visited["output"] {
		opts.OutputDir = outputDir
	}
	if visited["f"] || visited["format"] {
		opts.Format = format
	}
	if visited["ffmpeg"] {
		opts.FFmpegPath = ffmpegPath
	}
	if visited["ffprobe"] {
		opts.FFprobePath = ffprobePath
	}
	if visited["delete-source"] {
		opts.DeleteSource = deleteSource
	}
	if visited["include-part"] {
		opts.IncludePart = includePart
	}
	if visited["sort"] {
		opts.Sort = sortMode
	}
	if visited["continuity-report"] {
		opts.ReportPath = reportPath
	}
	if visited["v"] || visited["verbose"] {
		opts.Verbose = verbose
	}
	if visited["quiet"] {
		opts.Quiet = quiet
	}

	normFmt, err := config.NormalizeMergeFormat(opts.Format)
	if err != nil {
		return mergeCLIOptions{}, "", 1, err
	}
	opts.Format = normFmt
	opts.Sort = strings.ToLower(strings.TrimSpace(opts.Sort))
	if opts.Sort != "input" && opts.Sort != "natural" {
		return mergeCLIOptions{}, "", 1, fmt.Errorf("invalid --sort %q (supported: input, natural)", opts.Sort)
	}
	return opts, loadedConfig, 0, nil
}

func resolveOptions(args []string, getenv func(string) string, errOut io.Writer) (recorder.Options, string, int, error) {
	var (
		outputDir         = "."
		format            = "ts"
		quality           = "best"
		splitDur          time.Duration
		lookbackDur       time.Duration
		wait              = true
		once              = false
		pollInterval      = recorder.DefaultPollInterval
		duration          time.Duration
		threads           = 2
		ffmpegPath        string
		ffprobePath       string
		proxyRaw          string
		mergeEnabled      bool
		mergeFormat       string
		deleteSource      bool
		rcloneDest        string
		rclonePath        string
		rcloneConfig      string
		rcloneArgs        string
		rcloneConcurrency = rclone.DefaultConcurrency
		rcloneTimeout     = rclone.DefaultDrainTimeout
		nidAut            string
		nidSes            string
		configPath        string
		reportPath        string
		verbose           bool
		quiet             bool
		showVersion       bool
	)

	fs := flag.NewFlagSet("chzzk-recorder", flag.ContinueOnError)
	fs.SetOutput(errOut)

	fs.StringVar(&outputDir, "o", outputDir, "Output directory for recorded files (alias for --output)")
	fs.StringVar(&outputDir, "output", outputDir, "Output directory for recorded files")
	fs.StringVar(&format, "f", format, "Output format: ts, mkv, webm (alias for --format)")
	fs.StringVar(&format, "format", format, "Output format: ts, mkv, webm")
	fs.StringVar(&quality, "q", quality, "Quality: best, 1080p60, 720p60, 480p, 360p, 144p (alias for --quality)")
	fs.StringVar(&quality, "quality", quality, "Quality: best, 1080p60, 720p60, 480p, 360p, 144p")
	fs.DurationVar(&splitDur, "split", 0, "Split recording at interval (Go duration, e.g. 10m, 1h; 0 disables)")
	fs.DurationVar(&lookbackDur, "lookback", 0, "Start from up to this far back if history exists (Go duration, e.g. 1h, 30m; 0 disables)")
	fs.BoolVar(&wait, "wait", wait, "Wait and poll when offline or after broadcast ends")
	fs.BoolVar(&once, "once", once, "Exit if offline or after current broadcast finishes")
	fs.DurationVar(&pollInterval, "poll-interval", pollInterval, "Wait interval between live-status checks when offline (Go duration, e.g. 60s)")
	fs.DurationVar(&duration, "duration", 0, "Optional maximum recording duration (Go duration, e.g. 30s, 10m; 0 disables)")
	fs.IntVar(&threads, "threads", threads, "LL-HLS part prefetch concurrency (1-10)")
	fs.StringVar(&ffmpegPath, "ffmpeg", "", "Path to ffmpeg executable (defaults to PATH)")
	fs.StringVar(&ffprobePath, "ffprobe", "", "Path to ffprobe executable (defaults to PATH)")
	fs.StringVar(&proxyRaw, "proxy", "", "Proxy URL for HTTP/HLS requests (http, https, socks5, socks5h; empty string forces direct)")
	fs.BoolVar(&mergeEnabled, "merge", false, "Normalize timestamps and merge broadcast files after recording ends")
	fs.StringVar(&mergeFormat, "merge-format", "", "Output format for merged files: ts, mkv, mp4, webm (default: keep input)")
	fs.BoolVar(&deleteSource, "delete-source", false, "Delete source files after ffprobe-verified merge (requires --merge)")
	fs.StringVar(&rcloneDest, "rclone-dest", "", "Remote destination for recorded files (remote:path)")
	fs.StringVar(&rclonePath, "rclone", "", "Path to rclone executable (defaults to PATH)")
	fs.StringVar(&rcloneConfig, "rclone-config", "", "Optional rclone config file path (--config)")
	fs.StringVar(&rcloneArgs, "rclone-args", "", "Additional rclone flags (e.g. \"--bwlimit 10M --tpslimit 4\")")
	fs.IntVar(&rcloneConcurrency, "rclone-concurrency", rcloneConcurrency, "Concurrent rclone upload workers")
	fs.DurationVar(&rcloneTimeout, "rclone-timeout", rcloneTimeout, "Max time to wait for pending rclone uploads on exit (0 = unlimited)")
	fs.StringVar(&nidAut, "nid-aut", "", "Naver NID_AUT cookie (or CHZZK_NID_AUT env)")
	fs.StringVar(&nidSes, "nid-ses", "", "Naver NID_SES cookie (or CHZZK_NID_SES env)")
	fs.StringVar(&configPath, "config", "", "Optional config.json path (replaces ./config.json; empty string disables auto-load)")
	fs.StringVar(&reportPath, "continuity-report", "", "Optional JSONL path for URL/cookie-free continuity events")
	fs.BoolVar(&verbose, "v", false, "Enable verbose debug logging (alias for --verbose; URLs and cookies stay redacted)")
	fs.BoolVar(&verbose, "verbose", false, "Enable verbose debug logging (URLs and cookies stay redacted)")
	fs.BoolVar(&quiet, "quiet", false, "Suppress progress output (errors still logged)")
	fs.BoolVar(&showVersion, "version", false, "Print version information and exit")

	fs.Usage = func() {
		fmt.Fprintf(errOut, "Usage:\n  %s [flags] <chzzk-live-url-or-channel-id>\n  %s merge [flags] <files-or-directory>\n  %s version\n\n", os.Args[0], os.Args[0], os.Args[0])
		fmt.Fprintf(errOut, "If ./config.json exists in the working directory, it is loaded automatically unless --config is set.\n")
		fmt.Fprintf(errOut, "Precedence: CLI flags > env vars > config.json > built-in defaults.\n\n")
		fmt.Fprintf(errOut, "Example:\n  %s \"https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad\"\n\nFlags:\n", os.Args[0])
		fs.PrintDefaults()
	}

	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return recorder.Options{}, "", 0, err
		}
		return recorder.Options{}, "", 2, err
	}
	if showVersion {
		return recorder.Options{}, "", 0, errShowVersion
	}
	if fs.NArg() != 1 {
		fs.Usage()
		return recorder.Options{}, "", 2, errors.New("expected exactly one channel URL or ID")
	}

	channelID, err := chzzk.ParseChannelID(fs.Arg(0))
	if err != nil {
		fmt.Fprintf(errOut, "error: %s\n", chzzk.Redact(err.Error()))
		return recorder.Options{}, "", 2, err
	}

	visited := make(map[string]bool)
	fs.Visit(func(f *flag.Flag) {
		visited[f.Name] = true
	})

	opts := recorder.Options{
		ChannelID:         channelID,
		OutputDir:         ".",
		Format:            "ts",
		Quality:           "best",
		SplitMinutes:      0,
		Lookback:          0,
		Wait:              true,
		Once:              false,
		PollInterval:      recorder.DefaultPollInterval,
		Threads:           2,
		RcloneConcurrency: rclone.DefaultConcurrency,
		RcloneTimeout:     rclone.DefaultDrainTimeout,
	}
	var cookies chzzk.AuthCookies

	// Layer 2: config.json (auto-discovered ./config.json or explicit --config).
	var loadedConfig string
	cfgPath, found, err := config.Discover(configPath, visited["config"])
	if err != nil {
		return recorder.Options{}, "", 1, err
	}
	if found {
		cfg, err := config.Load(cfgPath)
		if err != nil {
			return recorder.Options{}, "", 1, err
		}
		if err := applyConfig(&opts, &cookies, cfg); err != nil {
			return recorder.Options{}, "", 1, err
		}
		loadedConfig = cfgPath
	}

	// Layer 3: environment variables (per-key override over config.json cookies).
	if getenv != nil {
		if v := getenv("CHZZK_NID_AUT"); v != "" {
			cookies.NIDAut = v
		}
		if v := getenv("CHZZK_NID_SES"); v != "" {
			cookies.NIDSes = v
		}
		if v := strings.TrimSpace(getenv("CHZZK_PROXY")); v != "" {
			opts.Proxy = v
		}
	}

	// Layer 4: explicitly specified CLI flags.
	if visited["o"] || visited["output"] {
		opts.OutputDir = outputDir
	}
	if visited["f"] || visited["format"] {
		opts.Format = format
	}
	if visited["q"] || visited["quality"] {
		opts.Quality = quality
	}
	if visited["split"] {
		mins, err := config.ParseSplitDuration(splitDur)
		if err != nil {
			return recorder.Options{}, "", 1, err
		}
		opts.SplitMinutes = mins
	}
	if visited["lookback"] {
		opts.Lookback = lookbackDur
	}
	if visited["wait"] {
		opts.Wait = wait
	}
	if visited["once"] {
		opts.Once = once
	}
	if visited["poll-interval"] {
		opts.PollInterval = pollInterval
	}
	if visited["duration"] {
		opts.Duration = duration
	}
	if visited["threads"] {
		opts.Threads = threads
	}
	if visited["ffmpeg"] {
		opts.FFmpegPath = ffmpegPath
	}
	if visited["proxy"] {
		trimmed := strings.TrimSpace(proxyRaw)
		if trimmed == "" {
			opts.Proxy = ""
			opts.DisableProxy = true
		} else {
			opts.Proxy = trimmed
			opts.DisableProxy = false
		}
	}
	if visited["ffprobe"] {
		opts.FFprobePath = ffprobePath
	}
	if visited["merge"] {
		opts.MergeEnabled = mergeEnabled
	}
	if visited["merge-format"] {
		opts.MergeFormat = mergeFormat
	}
	if visited["delete-source"] {
		opts.MergeDeleteSource = deleteSource
	}
	if visited["rclone-dest"] {
		opts.RcloneDest = rcloneDest
	}
	if visited["rclone"] {
		opts.RclonePath = rclonePath
	}
	if visited["rclone-config"] {
		opts.RcloneConfig = rcloneConfig
	}
	if visited["rclone-args"] {
		opts.RcloneArgs = rcloneArgs
		opts.RcloneArgsList = nil
	}
	if visited["rclone-concurrency"] {
		opts.RcloneConcurrency = rcloneConcurrency
	}
	if visited["rclone-timeout"] {
		opts.RcloneTimeout = rcloneTimeout
	}
	if visited["nid-aut"] {
		cookies.NIDAut = nidAut
	}
	if visited["nid-ses"] {
		cookies.NIDSes = nidSes
	}
	if visited["continuity-report"] {
		opts.ReportPath = reportPath
	}
	if visited["v"] || visited["verbose"] {
		opts.Verbose = verbose
	}
	if visited["quiet"] {
		opts.Quiet = quiet
	}

	opts.Cookies = cookies.Sanitized()
	if err := validateMergedOptions(&opts); err != nil {
		return recorder.Options{}, "", 1, err
	}
	return opts, loadedConfig, 0, nil
}

func applyConfig(opts *recorder.Options, cookies *chzzk.AuthCookies, cfg *config.File) error {
	if cfg.Output != nil {
		resolved := config.ResolvePath(cfg.BaseDir, *cfg.Output)
		if resolved == "" {
			resolved = "."
		}
		opts.OutputDir = resolved
	}
	if cfg.Format != nil {
		if trimmed := strings.TrimSpace(*cfg.Format); trimmed != "" {
			opts.Format = trimmed
		}
	}
	if cfg.Quality != nil {
		if trimmed := strings.TrimSpace(*cfg.Quality); trimmed != "" {
			opts.Quality = trimmed
		}
	}
	if cfg.Split != nil {
		if trimmed := strings.TrimSpace(*cfg.Split); trimmed != "" {
			d, err := config.ParseDuration("split", trimmed)
			if err != nil {
				return err
			}
			mins, err := config.ParseSplitDuration(d)
			if err != nil {
				return err
			}
			opts.SplitMinutes = mins
		}
	}
	if cfg.Lookback != nil {
		if trimmed := strings.TrimSpace(*cfg.Lookback); trimmed != "" {
			d, err := config.ParseDuration("lookback", trimmed)
			if err != nil {
				return err
			}
			opts.Lookback = d
		}
	}
	if cfg.Wait != nil {
		opts.Wait = *cfg.Wait
	}
	if cfg.Once != nil {
		opts.Once = *cfg.Once
	}
	if cfg.PollInterval != nil {
		if trimmed := strings.TrimSpace(*cfg.PollInterval); trimmed != "" {
			d, err := config.ParseDuration("poll_interval", trimmed)
			if err != nil {
				return err
			}
			opts.PollInterval = d
		}
	}
	if cfg.Threads != nil {
		opts.Threads = *cfg.Threads
	}
	if cfg.Duration != nil {
		if trimmed := strings.TrimSpace(*cfg.Duration); trimmed != "" {
			d, err := config.ParseDuration("duration", trimmed)
			if err != nil {
				return err
			}
			opts.Duration = d
		}
	}
	if cfg.FFmpeg != nil {
		opts.FFmpegPath = config.ResolveExecutable(cfg.BaseDir, *cfg.FFmpeg)
	}
	if cfg.Proxy != nil {
		if trimmed := strings.TrimSpace(*cfg.Proxy); trimmed != "" {
			opts.Proxy = trimmed
		}
	}
	if cfg.ContinuityReport != nil {
		opts.ReportPath = config.ResolvePath(cfg.BaseDir, *cfg.ContinuityReport)
	}
	if cfg.Verbose != nil {
		opts.Verbose = *cfg.Verbose
	}
	if cfg.Quiet != nil {
		opts.Quiet = *cfg.Quiet
	}
	if cfg.Cookies != nil {
		if cfg.Cookies.NIDAut != nil {
			cookies.NIDAut = *cfg.Cookies.NIDAut
		}
		if cfg.Cookies.NIDSes != nil {
			cookies.NIDSes = *cfg.Cookies.NIDSes
		}
	}
	if cfg.Rclone != nil {
		if cfg.Rclone.Dest != nil {
			opts.RcloneDest = strings.TrimSpace(*cfg.Rclone.Dest)
		}
		if cfg.Rclone.Path != nil {
			opts.RclonePath = config.ResolveExecutable(cfg.BaseDir, *cfg.Rclone.Path)
		}
		if cfg.Rclone.Config != nil {
			opts.RcloneConfig = config.ResolvePath(cfg.BaseDir, *cfg.Rclone.Config)
		}
		if cfg.Rclone.Args != nil {
			if cfg.Rclone.Args.IsList {
				opts.RcloneArgs = ""
				opts.RcloneArgsList = cfg.Rclone.Args.List
			} else {
				opts.RcloneArgs = cfg.Rclone.Args.Str
				opts.RcloneArgsList = nil
			}
		}
		if cfg.Rclone.Concurrency != nil {
			opts.RcloneConcurrency = *cfg.Rclone.Concurrency
		}
		if cfg.Rclone.Timeout != nil {
			if trimmed := strings.TrimSpace(*cfg.Rclone.Timeout); trimmed != "" {
				d, err := config.ParseDuration("rclone.timeout", trimmed)
				if err != nil {
					return err
				}
				opts.RcloneTimeout = d
			}
		}
	}
	if cfg.Merge != nil {
		if cfg.Merge.Enabled != nil {
			opts.MergeEnabled = *cfg.Merge.Enabled
		}
		if cfg.Merge.Format != nil {
			opts.MergeFormat = strings.TrimSpace(*cfg.Merge.Format)
		}
		if cfg.Merge.DeleteSource != nil {
			opts.MergeDeleteSource = *cfg.Merge.DeleteSource
		}
		if cfg.Merge.FFprobe != nil {
			opts.FFprobePath = config.ResolveExecutable(cfg.BaseDir, *cfg.Merge.FFprobe)
		}
	}
	return nil
}

func validateMergedOptions(opts *recorder.Options) error {
	if opts.OutputDir == "" {
		opts.OutputDir = "."
	}
	normFmt, err := config.NormalizeFormat(opts.Format)
	if err != nil {
		return err
	}
	opts.Format = normFmt
	if opts.Lookback < 0 {
		return fmt.Errorf("lookback must not be negative (got %s)", opts.Lookback)
	}
	if opts.PollInterval <= 0 {
		return errors.New("poll-interval must be greater than 0")
	}
	if opts.Duration < 0 {
		return fmt.Errorf("duration must not be negative (got %s)", opts.Duration)
	}
	if !opts.DisableProxy && strings.TrimSpace(opts.Proxy) != "" {
		if _, err := chzzk.ParseProxyURL(opts.Proxy); err != nil {
			return fmt.Errorf("invalid proxy: %w", err)
		}
	}
	if opts.Threads < 1 || opts.Threads > 10 {
		return fmt.Errorf("threads must be between 1 and 10 (got %d)", opts.Threads)
	}
	if opts.RcloneConcurrency < 1 {
		return fmt.Errorf("rclone-concurrency must be at least 1 (got %d)", opts.RcloneConcurrency)
	}
	if opts.RcloneTimeout < 0 {
		return fmt.Errorf("rclone-timeout must not be negative (got %s)", opts.RcloneTimeout)
	}
	normMergeFmt, err := config.NormalizeMergeFormat(opts.MergeFormat)
	if err != nil {
		return err
	}
	opts.MergeFormat = normMergeFmt
	if opts.MergeDeleteSource && !opts.MergeEnabled {
		return errors.New("--delete-source requires --merge")
	}
	return nil
}
