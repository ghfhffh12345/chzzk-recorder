package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"sync/atomic"
	"syscall"
	"time"

	"chzzk-recorder/internal/chzzk"
	"chzzk-recorder/internal/rclone"
	"chzzk-recorder/internal/recorder"
)

func main() {
	var (
		outputDir         = flag.String("o", ".", "Output directory for recorded files")
		outputDirLng      = flag.String("output", "", "Output directory for recorded files (alias for -o)")
		format            = flag.String("f", "ts", "Output format: ts, mkv, webm")
		formatLng         = flag.String("format", "", "Output format (alias for -f)")
		quality           = flag.String("q", "best", "Quality: best, 1080p60, 720p60, 480p, 360p, 144p")
		qualityLng        = flag.String("quality", "", "Quality (alias for -q)")
		splitMinutes      = flag.Int("split", 0, "Split recording every N minutes (0 disables splitting)")
		lookback          = flag.Bool("previous-hour", false, "Start from up to 1 hour ago if history segments exist")
		lookbackSec       = flag.Int("lookback", 0, "Start from up to N seconds ago (e.g. 3600)")
		wait              = flag.Bool("wait", true, "Wait and poll when offline or after broadcast ends")
		once              = flag.Bool("once", false, "Exit if offline or after current broadcast finishes")
		pollSec           = flag.Int("poll-interval", 60, "Seconds between live-status checks when offline")
		threads           = flag.Int("threads", 2, "LL-HLS part prefetch concurrency (1-10)")
		ffmpegPath        = flag.String("ffmpeg", "", "Path to ffmpeg executable (defaults to PATH)")
		rcloneDest        = flag.String("rclone-dest", "", "Remote destination for completed chunks (remote:path); requires --split >= 1")
		rclonePath        = flag.String("rclone", "", "Path to rclone executable (defaults to PATH)")
		rcloneConfig      = flag.String("rclone-config", "", "Optional rclone config file path (--config)")
		rcloneArgs        = flag.String("rclone-args", "", "Additional rclone flags (e.g. \"--bwlimit 10M --tpslimit 4\")")
		rcloneConcurrency = flag.Int("rclone-concurrency", rclone.DefaultConcurrency, "Concurrent rclone upload workers")
		rcloneTimeout     = flag.Duration("rclone-timeout", rclone.DefaultDrainTimeout, "Max time to wait for pending rclone uploads on exit (0 = unlimited)")
		nidAut            = flag.String("nid-aut", os.Getenv("CHZZK_NID_AUT"), "Naver NID_AUT cookie (or CHZZK_NID_AUT env)")
		nidSes            = flag.String("nid-ses", os.Getenv("CHZZK_NID_SES"), "Naver NID_SES cookie (or CHZZK_NID_SES env)")
		configPath        = flag.String("config", "", "Optional Chzzk-Rekoda config.json to load NID_AUT/NID_SES cookies")
		reportPath        = flag.String("continuity-report", "", "Optional JSONL path for URL/cookie-free continuity events")
		duration          = flag.Duration("duration", 0, "Optional maximum recording duration (e.g. 30s, 10m)")
		verbose           = flag.Bool("v", false, "Enable verbose debug logging (URLs and cookies stay redacted)")
		quiet             = flag.Bool("quiet", false, "Suppress progress output (errors still logged)")
	)

	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, "Usage: %s [flags] <chzzk-live-url-or-channel-id>\n\n", os.Args[0])
		fmt.Fprintf(os.Stderr, "Example:\n  %s \"https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad\"\n\nFlags:\n", os.Args[0])
		flag.PrintDefaults()
	}
	flag.Parse()

	if flag.NArg() != 1 {
		flag.Usage()
		os.Exit(2)
	}

	channelID, err := chzzk.ParseChannelID(flag.Arg(0))
	if err != nil {
		fmt.Fprintf(os.Stderr, "error: %v\n", err)
		os.Exit(2)
	}

	cookies := chzzk.AuthCookies{NIDAut: *nidAut, NIDSes: *nidSes}
	if *configPath != "" && !cookies.Complete() {
		loaded, lerr := chzzk.LoadCookiesFromConfig(*configPath)
		if lerr != nil {
			fmt.Fprintf(os.Stderr, "warning: could not load cookies from %s: %v\n", *configPath, lerr)
		} else {
			if cookies.NIDAut == "" {
				cookies.NIDAut = loaded.NIDAut
			}
			if cookies.NIDSes == "" {
				cookies.NIDSes = loaded.NIDSes
			}
		}
	}

	outDir := *outputDir
	if *outputDirLng != "" {
		outDir = *outputDirLng
	}
	fmtName := *format
	if *formatLng != "" {
		fmtName = *formatLng
	}
	qual := *quality
	if *qualityLng != "" {
		qual = *qualityLng
	}
	lb := time.Duration(*lookbackSec) * time.Second
	if *lookback && lb == 0 {
		lb = 3600 * time.Second
	}

	rec, err := recorder.New(recorder.Options{
		ChannelID:         channelID,
		OutputDir:         outDir,
		Format:            fmtName,
		Quality:           qual,
		SplitMinutes:      *splitMinutes,
		Lookback:          lb,
		Wait:              *wait,
		Once:              *once,
		PollInterval:      time.Duration(*pollSec) * time.Second,
		Threads:           *threads,
		FFmpegPath:        *ffmpegPath,
		Cookies:           cookies,
		ReportPath:        *reportPath,
		Duration:          *duration,
		Verbose:           *verbose,
		Quiet:             *quiet,
		RcloneDest:        *rcloneDest,
		RclonePath:        *rclonePath,
		RcloneConfig:      *rcloneConfig,
		RcloneArgs:        *rcloneArgs,
		RcloneConcurrency: *rcloneConcurrency,
		RcloneTimeout:     *rcloneTimeout,
	})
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
