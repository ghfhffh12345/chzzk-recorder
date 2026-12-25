# chzzk-recorder (Go)

[munsy0227/Chzzk-Rekoda](https://github.com/munsy0227/Chzzk-Rekoda)의 치지직 라이브 감지·화질 선택·연속성/복구 아키텍처를 분석하여 순수 Go 표준 라이브러리와 FFmpeg 파이프만으로 동작하도록 재구현한 CLI 녹화기입니다.

## 요구 사항

- Go 1.24 이상 (빌드 시)
- `ffmpeg` (`PATH`에 있거나 Windows에서는 실행 파일 기준 `ffmpeg/bin/ffmpeg.exe` 또는 `--ffmpeg`로 지정)
- `ffprobe` (선택 사항: `--merge` 및 `merge` 서브커맨드의 스트림 호환성 검사·출력 검증·`--delete-source` 허용 시 필요)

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
| `--split` | `0s` | 파일 분할 주기 (Go duration, 예: `10m`, `1h`; `0s`면 단일 파일, 1분 단위 정수배 필수) |
| `--lookback` | `0s` | 가능한 경우 과거 구간부터 녹화 (Go duration, 예: `1h`, `30m`, 최대 1시간) |
| `--wait` | `true` | 오프라인 대기 및 방송 종료 후 다음 방송 자동 대기 |
| `--once` | `false` | 오프라인이거나 현재 방송 종료 시 바로 종료 |
| `--poll-interval` | `60s` | 오프라인 상태 확인 주기 (Go duration, `0` 초과 필수) |
| `--duration` | `0s` | 최대 녹화 시간 (Go duration, 예: `30s`, `10m`; `0s`면 무제한) |
| `--threads` | `2` | LL-HLS 부분 조각 프리페치 동시성 (1–10) |
| `--nid-aut`, `--nid-ses` | 환경 변수 | 성인/멤버십 방송용 네이버 쿠키 (`CHZZK_NID_AUT`, `CHZZK_NID_SES`) |
| `--config` | `./config.json` | 설정 파일 경로 (`--config` 지정 시 `./config.json` 대체, `--config=""`면 자동 로드 비활성화) |
| `--continuity-report` | `""` | URL·쿠키가 제외된 연속성·업로드 이벤트 JSONL 저장 경로 |
| `--ffmpeg` | `PATH` | `ffmpeg` 실행 파일 경로 지정 |
| `--ffprobe` | `PATH` | `ffprobe` 실행 파일 경로 지정 (`--merge` 호환성 검사 및 검증용) |
| `--merge` | `false` | 방송(`LiveID`) 종료 및 중단 시 무손실(`-c copy`) 타임스탬프 정규화·통합 자동 실행 |
| `--merge-format` | `""` | 자동 통합 출력 컨테이너 (`ts`, `mkv`, `mp4`, `webm`; 빈 값이면 입력 형식 유지) |
| `--delete-source` | `false` | `ffprobe` 검증 완료 후 원본 파일 삭제 (`--merge` 필수) |
| `--rclone-dest` | `""` | 녹화 완료 파일을 업로드·삭제할 rclone 목적지 (`remote:path`, `--split 0s` 및 `--split >= 1m` 모두 지원) |
| `--rclone` | `PATH` | `rclone` 실행 파일 경로 지정 |
| `--rclone-config` | `""` | 선택적 `rclone.conf` 경로 (`--config` 전달) |
| `--rclone-args` | `""` | 추가 `rclone` 플래그 (예: `"--bwlimit 10M --tpslimit 4"`) |
| `--rclone-concurrency` | `2` | `rclone` 병렬 업로드 워커 수 |
| `--rclone-timeout` | `5m` | 종료 시 잔여 업로드 대기 상한 (`0s`이면 무제한, 대기 중 `Ctrl+C` 재입력 시 즉시 중단) |
| `-v`, `--verbose` | `false` | 상세 로그 출력 (URL 및 쿠키는 자동 마스킹) |
| `--quiet` | `false` | 진행률 및 설정 로드 안내 출력 숨김 (오류는 계속 출력) |

### 설정 파일 (`config.json`)

실행한 작업 디렉토리에 `config.json`이 있으면 별도 플래그 없이 자동으로 반영됩니다. [`config.example.json`](config.example.json)을 복사해 사용할 수 있으며, 모든 필드는 선택 사항입니다.

- **우선순위**: `CLI 플래그` > `환경 변수 (CHZZK_NID_AUT, CHZZK_NID_SES)` > `config.json` > `내장 기본값` (쿠키는 `NID_AUT`/`NID_SES` 키별 독립 병합)
- **`--config` 동작**: `--config <path>`를 지정하면 `./config.json` 대신 해당 파일만 읽습니다. `--config=""`로 지정하면 자동 로드를 건너뜁니다.
- **알 수 없는 키**: 경고 없이 무시되므로 기존 Chzzk-Rekoda `config.json`(쿠키 등)과 호환됩니다.
- **오류 처리**: JSON 문법 오류나 유효하지 않은 값은 즉시 오류 종료하며, 오류 메시지에는 원본 JSON이나 쿠키 값이 노출되지 않습니다.
- **시간 값**: `split`, `lookback`, `poll_interval`, `duration`, `rclone.timeout`은 모두 Go duration 문자열(`"0s"`, `"30s"`, `"10m"`, `"1h"`)을 사용합니다.
- **`rclone.args`**: 문자열 배열(`["--bwlimit", "10M"]`, argv로 직접 전달)과 단일 문자열(`"--bwlimit 10M --tpslimit 4"`)을 모두 허용합니다.
- **상대 경로**: `output`, `rclone.config`, `continuity_report`는 `config.json`이 있는 디렉토리 기준으로 해석됩니다. `ffmpeg`, `merge.ffprobe`, `rclone.path`는 경로 구분자가 포함된 상대 경로일 때만 같은 기준으로 해석되고, `"ffmpeg"`·`"ffprobe"`·`"rclone"` 같은 단순 이름은 `PATH`에서 탐색합니다.

### 수동 정규화·통합 (`merge` 서브커맨드)

기존에 녹화된 단일 파일 또는 분할 파일을 재인코딩 없이(`-c copy`) 타임스탬프를 0부터 단조 증가하도록 정규화하고 하나로 통합합니다.

```powershell
# 분할 파일 자동 그룹화 통합 (동일 '[YYYY-MM-DD HH_MM_SS] 채널 제목' 접두사 기준)
.\chzzk-recorder.exe merge "D:\recordings"

# 재연결 등으로 시각 접두사가 다른 파일들을 명시적 순서로 통합 + MP4 리먹싱
.\chzzk-recorder.exe merge -f mp4 -o "D:\merged" "part1.ts" "part2.ts"

# 자연 정렬 + 미완성 .part 포함 + ffprobe 검증 후 원본 삭제
.\chzzk-recorder.exe merge --sort natural --include-part --delete-source "seg_2.ts" "seg_10.ts"
```

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `-o`, `--output` | 입력 폴더 | 출력 저장 폴더 (`config.json`의 `output`은 상속하지 않음) |
| `-f`, `--format` | 입력 형식 | 출력 컨테이너 (`ts`, `mkv`, `mp4`, `webm`; 빈 값이면 입력 형식 유지) |
| `--ffmpeg` | `PATH` | `ffmpeg` 실행 파일 경로 |
| `--ffprobe` | `PATH` | `ffprobe` 실행 파일 경로 (없으면 경고 후 통합은 시도하되 `--delete-source`는 차단) |
| `--delete-source` | `false` | `ffprobe` 스트림·길이 검증 통과 시 원본 파일 및 미참조 `.txt` 사이드카 삭제 |
| `--include-part` | `false` | 미완성 `.part` 파일 포함 |
| `--sort` | `input` | 명시적 파일 목록 정렬 (`input`, `natural`) |
| `--config` | `./config.json` | 설정 파일 경로 (`--config=""`면 자동 로드 비활성화) |
| `--continuity-report` | `""` | `kind: "merge"` JSONL 이벤트 저장 경로 |
| `-v`, `--verbose`, `--quiet` | `false` | 로그 수준 설정 |

- **호환성 보호**: 코덱·해상도·오디오 파라미터가 바뀌면 연속 호환 구간별로 `_part1`, `_part2`로 나누어 무손실 통합하고 경고를 출력합니다.
- **시그널 및 `rclone` 연동**: 녹화 중 `--merge` 활성 시 첫 `Ctrl+C`는 녹화를 중단하고 후처리·업로드를 진행하며, 두 번째 `Ctrl+C`는 임시 `.part`를 삭제하고 즉시 중단합니다. `--merge`와 `--rclone-dest`를 함께 사용하면 실시간 분할 업로드 대신 통합·정규화 완료본(및 `.txt` 사이드카)만 업로드합니다.

```json
{
  "output": ".",
  "format": "ts",
  "quality": "best",
  "split": "0s",
  "lookback": "0s",
  "wait": true,
  "once": false,
  "poll_interval": "60s",
  "threads": 2,
  "duration": "0s",
  "ffmpeg": "",
  "continuity_report": "",
  "verbose": false,
  "quiet": false,
  "cookies": {
    "NID_AUT": "",
    "NID_SES": ""
  },
  "rclone": {
    "dest": "",
    "path": "",
    "config": "",
    "args": [],
    "concurrency": 2,
    "timeout": "5m"
  },
  "merge": {
    "enabled": false,
    "format": "",
    "delete_source": false,
    "ffprobe": ""
  }
}
```

## 구조

- `internal/config`: `config.json` 자동 탐색(`--config` 대체 및 `--config=""` 비활성화), Chzzk-Rekoda 호환 파싱(알 수 없는 키 무시), 비밀값 비노출 오류 포맷, Go duration·필드 검증, 설정 디렉토리 기준 상대 경로 해석
- `internal/chzzk`: 라이브 URL/채널 ID 파싱, v3 `live-detail` API 클라이언트(쿠키는 `api.chzzk.naver.com/service/` HTTPS 요청에만 부착, 리디렉션 차단), HLS/LL-HLS/`p2pPath` 기반 과거 매니페스트 추출, 한국 CDN → Akamai 프로브 경로 생성 및 우선순위 정렬
- `internal/hls`: 마스터·미디어(HLS/LL-HLS) M3U8 파서, 최고 화질/지정 화질 선택, AVC/HEVC 코덱 계열 검증
- `internal/media`: MPEG-TS(188바이트 `0x47` 동기 바이트) 및 ISO-BMFF(fMP4) 박스 경계 무결성 검사기, AES-128-CBC 복호화
- `internal/buffer`: 256 MiB / 120초 상한의 디스크 기반 검증 세그먼트 버퍼 (SHA-256 무결성 검증, 원자적 쓰기)
- `internal/continuity`: 단일 API 갱신, 2초 헤지·2초 과거 조회 예산·90초 복구 기한, 한국 현재 → 한국 과거 → Akamai 복구, LL-HLS 부분 조각 프리페치·병합(실패 시 전체 세그먼트 폴백), 불연속/초기화 변경 경계 처리 및 재개 체크포인트
- `internal/report`: URL·쿠키·원격 경로가 없는 연속성·`rclone` 업로드·통합(`merge`) JSONL 이벤트 기록기
- `internal/rclone`: 완료된 녹화 파일(단일/분할/통합본)과 `.txt` 사이드카를 `rclone moveto`로 병렬 업로드·삭제하고, 지수 백오프 재시도·종료 drain·진단 마스킹을 처리하는 업로더
- `internal/merge`: 무손실(`-c copy`) 타임스탬프 정규화·`concat` 통합, `ffprobe` 기반 호환성 분리(`_part1`/`_part2`) 및 길이 검증, 폴더 자동 그룹화·자연 정렬, 원자적 `.part` 교체·`.txt` 사이드카 정리
- `internal/recorder`: 안전한 파일명/원격 폴더명 생성(예약어·금지 문자·255바이트 UTF-8 절단 및 원본 제목 `.txt` 사이드카), FFmpeg 파이프 먹싱/실시간 `-segment_list` 완료 감지/진행률 파싱/원자적 `.part` 리네임, `LiveID`별 자동 후처리(`merge`), 지수 백오프 재연결
- `cmd/chzzk-recorder`: CLI 엔트리포인트

## 주의사항

- 녹화한 영상의 사용 및 보관은 스트리머의 가이드라인, 저작권법, 치지직 이용약관을 준수해야 합니다.
- 본 프로젝트는 네이버 및 치지직과 무관한 비공식 도구입니다.
