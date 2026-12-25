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
	"chzzk-recorder/internal/rclone"
	"chzzk-recorder/internal/recorder"
)

func main() {
	opts, loadedConfig, exitCode, err := resolveOptions(os.Args[1:], os.Getenv, os.Stderr)
	if err != nil {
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
	drainCtx, drainCancel := context.WithCancel(context.Background())
	defer drainCancel()
	stopSig := make(chan struct{})
	defer close(stopSig)
	var draining atomic.Bool

	go func() {
		for {
			select {
			case <-sigCh:
				if draining.Load() {
					drainCancel()
					return
				}
				recCancel()
			case <-stopSig:
				return
			}
		}
	}()

	runErr := rec.Run(recCtx)
	draining.Store(true)
	rec.Drain(drainCtx)

	if runErr != nil {
		fmt.Fprintf(os.Stderr, "error: %s\n", chzzk.Redact(runErr.Error()))
		os.Exit(1)
	}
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
	fs.StringVar(&rcloneDest, "rclone-dest", "", "Remote destination for completed chunks (remote:path); requires --split >= 1m")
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

	fs.Usage = func() {
		fmt.Fprintf(errOut, "Usage: %s [flags] <chzzk-live-url-or-channel-id>\n\n", os.Args[0])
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
	if opts.Threads < 1 || opts.Threads > 10 {
		return fmt.Errorf("threads must be between 1 and 10 (got %d)", opts.Threads)
	}
	if opts.RcloneConcurrency < 1 {
		return fmt.Errorf("rclone-concurrency must be at least 1 (got %d)", opts.RcloneConcurrency)
	}
	if opts.RcloneTimeout < 0 {
		return fmt.Errorf("rclone-timeout must not be negative (got %s)", opts.RcloneTimeout)
	}
	if strings.TrimSpace(opts.RcloneDest) != "" && opts.SplitMinutes <= 0 {
		return errors.New("--rclone-dest requires --split >= 1m")
	}
	return nil
}
