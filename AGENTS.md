# AGENTS.md

`chzzk-recorder` is a **stdlib-only** Go CLI (`go 1.24`, zero external Go dependencies) porting the recording, multi-CDN continuity, and validation architecture of `munsy0227/Chzzk-Rekoda` onto direct FFmpeg piping.

## Build & Verify

Run this **tight** loop after code changes; work is done only when `vet`, every test, and the binary build pass with exit code `0`:

```powershell
go vet ./...; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go test ./...; if ($LASTEXITCODE -ne 0) { exit $LASTEXITCODE }
go build -o chzzk-recorder.exe ./cmd/chzzk-recorder
```

`ffmpeg` (and `ffprobe` for `TestEndToEndHighestQualityAndFailover`) must be on `PATH`.

## Hard Invariants

- **Credential isolation**: attach `NID_AUT`/`NID_SES` (after `chzzk.SanitizeCookie` strips control chars and `;`) exclusively to `https://api.chzzk.naver.com/service/` requests with redirects rejected (`http.ErrUseLastResponse`). Keep all CDN HTTP clients (`internal/continuity`, `internal/recorder`) **cookieless**.
- **Redacted output**: pass logged errors and FFmpeg diagnostics through `chzzk.Redact` (collapsing URLs to `[URL host]` and masking `NID_AUT`/`NID_SES`). Keep `internal/report` JSONL events strictly URL- and cookie-free via `report.Event` allowlisted fields.
- **Validated media boundary**: run `media.Validate` on every init map (`moov`) and media fragment (TS 188-byte `0x47` sync or fMP4 `moof`+`mdat`) before writing to FFmpeg stdin or storing in `internal/buffer`. Treat LL-HLS partial assembly failures as fallback to the complete segment.
- **Stdlib-only**: implement protocol, parsing, crypto, buffering, and HTTP logic with the Go standard library; invoke `ffmpeg` only for muxing, splitting, and `webm` VP9/Opus encoding.
- **Atomic output & filenames**: write single-file recordings to `.part` and rename to final only when `ffmpeg` exits `0` with non-zero bytes; discard 0-byte outputs. Truncate filenames exceeding 255 UTF-8 bytes on rune boundaries (`ShortenFilename`/`ShortenSegmentTemplate`), guard Windows reserved names, and emit a UTF-8 `.txt` title sidecar only when shortened.

## Continuity & Protocol Contract

- **Source discovery (`internal/chzzk`)**: decode `p2pPath` `cdn_url` query values after replacing `" "` with `"+"` (CHZZK leaves base64 `+` unescaped). Derive Akamai probes only by rewriting `nvelop-livecloud.pstatic.net`, `livecloud.pstatic.net`, or `ex-nlive-streaming.navercdn.com` HTTPS live origins to `livecloud.akamaized.net` with signed path/query intact; require `checkStandby` verification (matching rendition, init SHA-256, valid media, and non-Korean segment URI) before recovery or capture use.
- **Codec-safe variant matching (`internal/hls`)**: `MatchesVariant` pairs `hvc1`/`hev1` with `-hevc` and `avc1`/`avc3` with non-hevc renditions because CHZZK can share display names across AVC and HEVC.
- **Recovery order & boundaries (`internal/continuity`)**: preserve `korean` current → `korean` history (≤1h) → `akamai` order and shared timing budgets (`HedgeDelay` 2s, `HistoryBudget` 2s, `RecoveryTimeout` 90s, `APIRefreshInterval` 30s, `RecoveryRefreshInterval` 5s, `TimeTolerance` 20ms). On `#EXT-X-DISCONTINUITY` or init-map changes, emit a boundary, finalize the current file, and reopen at `ResumeState.From`. Stop `captureLoop` once `recovery_completed` fires.
- **FFmpeg flags (`internal/recorder`)**: use `-map_metadata 0` (`-map_metadata:s:a` exits `-22` on single-track streams) and escape literal `%` outside the trailing `%03d` via `EscapeFFmpegSegmentPath` for the segment muxer.

## Testing & Environment Gotchas

- **Synthetic E2E tests**: test recording, failover, AES-128, LL-HLS fallback, and discontinuity splits against FFmpeg-generated media served on `httptest.Server`. Set `cmd.Dir = outDir` when invoking `ffmpeg -hls_fmp4_init_filename init.mp4` so `init.mp4` stays inside the temp dir instead of the package cwd.
- **Live checks**: limit probes against real CHZZK channels to read-only `live-detail` and master-playlist metadata checks (respecting streamer recording restrictions such as `녹화X`).
- **Windows PowerShell 5.1**: chain commands with `;` and inspect `$LASTEXITCODE`; pass binary media to FFmpeg via temp files rather than PowerShell pipes (which corrupt bytes); treat `Invoke-RestMethod` UTF-8 output as unreliable when `charset=utf-8` is absent (Go's `encoding/json` decodes UTF-8 correctly).

## Reference

- [`README.md`](README.md): consult when modifying CLI flags, defaults, usage examples, or package layout so user-facing documentation matches the code.
