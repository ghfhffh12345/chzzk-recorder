# chzzk-recorder (Go)

[munsy0227/Chzzk-Rekoda](https://github.com/munsy0227/Chzzk-Rekoda)의 치지직 라이브 감지·화질 선택·연속성/복구 아키텍처를 분석하여 순수 Go 표준 라이브러리와 FFmpeg 파이프만으로 동작하도록 재구현한 CLI 녹화기입니다.

## 요구 사항

- Go 1.24 이상 (빌드 시)
- `ffmpeg` (`PATH`에 있거나 Windows에서는 실행 파일 기준 `ffmpeg/bin/ffmpeg.exe` 또는 `--ffmpeg`로 지정)

## 빌드

```powershell
go build -o chzzk-recorder.exe ./cmd/chzzk-recorder
```

## 사용법

```powershell
.\chzzk-recorder.exe "https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad"
```

별도 옵션 없이 실행하면 자동으로 가장 높은 화질(해상도 → FPS → 비트레이트 순)을 선택해 현재 폴더에 `[YYYY-MM-DD HH_MM_SS] 채널명 방송제목.ts`로 녹화합니다. 방송이 꺼져 있으면 대기하다가 켜지면 자동으로 녹화를 시작하고, `Ctrl+C`로 종료하면 `.part` 파일을 안전하게 마무리해 저장합니다.

### 주요 옵션

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `-o`, `--output` | `.` | 저장 폴더 |
| `-f`, `--format` | `ts` | 출력 형식 (`ts`, `mkv`, `webm`) |
| `-q`, `--quality` | `best` | 화질 (`best`, `1080p60`, `720p60`, `480p`, `360p`, `144p` 등) |
| `--split` | `0` | 지정한 분 단위로 파일 분할 (`0`이면 단일 파일) |
| `--previous-hour`, `--lookback` | `0` | 가능한 경우 최근 최대 1시간(3600초) 과거 구간부터 녹화 |
| `--wait` | `true` | 오프라인 대기 및 방송 종료 후 다음 방송 자동 대기 |
| `--once` | `false` | 오프라인이거나 현재 방송 종료 시 바로 종료 |
| `--poll-interval` | `60` | 오프라인 상태 확인 주기(초) |
| `--duration` | `0` | 최대 녹화 시간 (예: `30s`, `10m`) |
| `--threads` | `2` | LL-HLS 부분 조각 프리페치 동시성 (1–10) |
| `--nid-aut`, `--nid-ses` | 환경 변수 | 성인/멤버십 방송용 네이버 쿠키 (`CHZZK_NID_AUT`, `CHZZK_NID_SES`) |
| `--config` | `""` | 기존 Chzzk-Rekoda `config.json`에서 쿠키 불러오기 |
| `--continuity-report` | `""` | URL·쿠키가 제외된 연속성·업로드 이벤트 JSONL 저장 경로 |
| `--ffmpeg` | `PATH` | `ffmpeg` 실행 파일 경로 지정 |
| `--rclone-dest` | `""` | 완료된 분할 청크를 업로드·삭제할 rclone 목적지 (`remote:path`, `--split >= 1` 필수) |
| `--rclone` | `PATH` | `rclone` 실행 파일 경로 지정 |
| `--rclone-config` | `""` | 선택적 `rclone.conf` 경로 (`--config` 전달) |
| `--rclone-args` | `""` | 추가 `rclone` 플래그 (예: `"--bwlimit 10M --tpslimit 4"`) |
| `--rclone-concurrency` | `2` | `rclone` 병렬 업로드 워커 수 |
| `--rclone-timeout` | `5m` | 종료 시 잔여 업로드 대기 상한 (`0`이면 무제한, 대기 중 `Ctrl+C` 재입력 시 즉시 중단) |
| `-v` | `false` | 상세 로그 출력 (URL 및 쿠키는 자동 마스킹) |

## 구조

- `internal/chzzk`: 라이브 URL/채널 ID 파싱, v3 `live-detail` API 클라이언트(쿠키는 `api.chzzk.naver.com/service/` HTTPS 요청에만 부착, 리디렉션 차단), HLS/LL-HLS/`p2pPath` 기반 과거 매니페스트 추출, 한국 CDN → Akamai 프로브 경로 생성 및 우선순위 정렬
- `internal/hls`: 마스터·미디어(HLS/LL-HLS) M3U8 파서, 최고 화질/지정 화질 선택, AVC/HEVC 코덱 계열 검증
- `internal/media`: MPEG-TS(188바이트 `0x47` 동기 바이트) 및 ISO-BMFF(fMP4) 박스 경계 무결성 검사기, AES-128-CBC 복호화
- `internal/buffer`: 256 MiB / 120초 상한의 디스크 기반 검증 세그먼트 버퍼 (SHA-256 무결성 검증, 원자적 쓰기)
- `internal/continuity`: 단일 API 갱신, 2초 헤지·2초 과거 조회 예산·90초 복구 기한, 한국 현재 → 한국 과거 → Akamai 복구, LL-HLS 부분 조각 프리페치·병합(실패 시 전체 세그먼트 폴백), 불연속/초기화 변경 경계 처리 및 재개 체크포인트
- `internal/report`: URL·쿠키·원격 경로가 없는 연속성 및 `rclone` 업로드 JSONL 이벤트 기록기
- `internal/rclone`: 완료된 분할 청크와 `.txt` 사이드카를 `rclone moveto`로 병렬 업로드·삭제하고, 지수 백오프 재시도·종료 drain·진단 마스킹을 처리하는 업로더
- `internal/recorder`: 안전한 파일명/원격 폴더명 생성(예약어·금지 문자·255바이트 UTF-8 절단 및 원본 제목 `.txt` 사이드카), FFmpeg 파이프 먹싱/실시간 `-segment_list` 완료 감지/진행률 파싱/원자적 `.part` 리네임, 지수 백오프 재연결
- `cmd/chzzk-recorder`: CLI 엔트리포인트

## 주의사항

- 녹화한 영상의 사용 및 보관은 스트리머의 가이드라인, 저작권법, 치지직 이용약관을 준수해야 합니다.
- 본 프로젝트는 네이버 및 치지직과 무관한 비공식 도구입니다.
