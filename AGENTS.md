# AGENTS.md

`chzzk-recorder` is a **stdlib-only** Go CLI (`go 1.24`, zero external Go dependencies) porting the recording, multi-CDN continuity, and validation architecture of `munsy0227/Chzzk-Rekoda` onto direct FFmpeg piping.

## Build & Verify

Run this **tight** loop after code changes; work is done only when `vet`, every test, and the binary build pass with exit code `0`:

```powershell
go vet ./...; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test ./...; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go build -o chzzk-recorder.exe ./cmd/chzzk-recorder
```

`ffmpeg` (plus `ffprobe` for `TestEndToEndHighestQualityAndFailover` and `rclone` for `TestEndToEndRcloneSegmentUploadAndDelete`) must be on `PATH`.

## Hard Invariants

- **Credential isolation**: attach `NID_AUT`/`NID_SES` (after `chzzk.SanitizeCookie` strips control chars and `;`) exclusively to `https://api.chzzk.naver.com/service/` requests with redirects rejected (`http.ErrUseLastResponse`). Keep all CDN HTTP clients (`internal/continuity`, `internal/recorder`) **cookieless**.
- **Redacted output**: pass logged errors, FFmpeg diagnostics, `rclone` output, and config paths/errors through `chzzk.Redact` (collapsing URLs to `[URL host]` and masking `NID_AUT`/`NID_SES`), replacing local paths and remote destinations in `rclone` diagnostics. Emit config decode errors with byte offset or field/type only (omitting raw JSON and cookie values). Keep `internal/report` JSONL events strictly URL-, cookie-, and remote-path-free via `report.Event` allowlisted fields (`file_name` stays basename-only).
- **Validated media boundary**: run `media.Validate` on every init map (`moov`) and media fragment (TS 188-byte `0x47` sync or fMP4 `moof`+`mdat`) before writing to FFmpeg stdin or storing in `internal/buffer`. Treat LL-HLS partial assembly failures as fallback to the complete segment.
- **Stdlib-only**: implement protocol, parsing, crypto, buffering, and HTTP logic with the Go standard library; invoke `ffmpeg` only for muxing, splitting, and `webm` VP9/Opus encoding, and `rclone` only for `listremotes` preflight and `moveto` offload.
- **Atomic output & filenames**: write single-file recordings to `.part` and rename to final only when `ffmpeg` exits `0` with non-zero bytes; discard 0-byte outputs. Truncate filenames and remote folders exceeding 255 UTF-8 bytes on rune boundaries (`ShortenFilename`/`ShortenSegmentTemplate`/`FormatRemoteFolder`), guard Windows reserved names, and emit a UTF-8 `.txt` title sidecar only when shortened (moving it alongside its chunk during `rclone` offload).

## Config, Continuity & Protocol Contracts

- **`config.json` & CLI (`internal/config`, `cmd/chzzk-recorder`)**: auto-load `./config.json` when `--config` is omitted; explicit `--config <path>` replaces it and `--config=""` disables auto-load. Ignore unknown keys (Chzzk-Rekoda compatibility) and fail fast on malformed JSON or invalid field values during `Load`; enforce cross-field rules (such as `rclone.dest` requiring `split >= 1m`) after merging CLI flags. Apply precedence `flag.Visit` CLI > `CHZZK_NID_AUT`/`CHZZK_NID_SES` env (per-key cookie merge) > `config.json` > defaults. Accept Go duration strings only for all time fields/flags (`split`: `0` or whole minutes `1m`–`10080m`; `poll_interval`/`--poll-interval`: `> 0`; keep `--previous-hour` removed). Resolve relative `output`, `rclone.config`, and `continuity_report` against `filepath.Dir(configPath)`; resolve `ffmpeg` and `rclone.path` only when containing a path separator so bare names stay on `PATH`.
- **Source discovery (`internal/chzzk`)**: decode `p2pPath` `cdn_url` query values after replacing `" "` with `"+"` (CHZZK leaves base64 `+` unescaped). Derive Akamai probes only by rewriting `nvelop-livecloud.pstatic.net`, `livecloud.pstatic.net`, or `ex-nlive-streaming.navercdn.com` HTTPS live origins to `livecloud.akamaized.net` with signed path/query intact; require `checkStandby` verification (matching rendition, init SHA-256, valid media, and non-Korean segment URI) before recovery or capture use.
- **Codec-safe variant matching (`internal/hls`)**: `MatchesVariant` pairs `hvc1`/`hev1` with `-hevc` and `avc1`/`avc3` with non-hevc renditions because CHZZK can share display names across AVC and HEVC.
- **Recovery order & boundaries (`internal/continuity`)**: preserve `korean` current → `korean` history (≤1h) → `akamai` order and shared timing budgets (`HedgeDelay` 2s, `HistoryBudget` 2s, `RecoveryTimeout` 90s, `APIRefreshInterval` 30s, `RecoveryRefreshInterval` 5s, `TimeTolerance` 20ms). On `#EXT-X-DISCONTINUITY` or init-map changes, emit a boundary, finalize the current file, and reopen at `ResumeState.From`. Stop `captureLoop` once `recovery_completed` fires.
- **FFmpeg & segment list (`internal/recorder`)**: use `-map_metadata 0` (`-map_metadata:s:a` exits `-22` on single-track streams) and escape literal `%` outside the trailing `%03d` via `EscapeFFmpegSegmentPath` for the segment muxer. With `rclone` enabled, emit `-segment_list <csv> -segment_list_type csv`, parse only `\n`-terminated rows (sweeping remaining chunks after exit), and track monotonic totals via `segmentSizeTracker` so progress survives deleted chunks.
- **`rclone` offload (`internal/rclone`)**: require `--split >= 1m` with `--rclone-dest`, reject Windows drive paths in `ParseDest`, and preflight offline via `listremotes` (passing `--config` when set). Parse `--rclone-args` via `ParseArgs` (no shell; inside `"..."` escape only `\"` and `\\` so Windows paths stay intact); array `rclone.args` in `config.json` passes argv tokens verbatim via `ExtraArgsList`. Move only current-run non-empty files via `rclone moveto ... -- <src> <dst>` into a remote folder pinned once per `LiveID` from `chzzk.ParseOpenDate` (KST `+09:00`, falling back to recording start time). Retry indefinitely with exponential backoff while recording and across `--wait` cycles; drain only on process exit, leaving un-uploaded files locally with `abandoned` events on timeout or a second `Ctrl+C`.

## Testing & Environment Gotchas

- **Synthetic E2E tests**: test recording, failover, AES-128, LL-HLS fallback, discontinuity splits, and `rclone` offload against FFmpeg-generated media served on `httptest.Server`. Set `cmd.Dir = outDir` when invoking `ffmpeg -hls_fmp4_init_filename init.mp4` so `init.mp4` stays inside the temp dir instead of the package cwd. For `rclone` E2E tests, define a `type = alias` remote pointing at a temp directory in `rclone.conf` to avoid Windows drive-letter colon parsing quirks.
- **Live checks**: limit probes against real CHZZK channels to read-only `live-detail` and master-playlist metadata checks (respecting streamer recording restrictions such as `녹화X`).
- **Windows PowerShell 5.1**: chain commands with `;` and inspect `$LASTEXITCODE`; pass binary media to FFmpeg via temp files rather than PowerShell pipes (which corrupt bytes); treat `Invoke-RestMethod` UTF-8 output as unreliable when `charset=utf-8` is absent (Go's `encoding/json` decodes UTF-8 correctly).

## Reference

- [`README.md`](README.md), [`config.example.json`](config.example.json): update when changing CLI flags, `config.json` schema or defaults, usage examples, or package layout so user-facing docs stay in sync.
