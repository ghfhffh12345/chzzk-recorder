# chzzk-recorder

치지직(CHZZK) 라이브 방송을 자동으로 감지해 최고 화질로 녹화하는 CLI 도구입니다. [munsy0227/Chzzk-Rekoda](https://github.com/munsy0227/Chzzk-Rekoda)의 라이브 감지·화질 선택·연속성 복구 아키텍처를 바탕으로, 별도 런타임 없이 단일 실행 파일과 `ffmpeg`만으로 동작하도록 만들었습니다.

## 주요 기능

- **자동 대기 및 최고 화질 녹화**: 방송이 꺼져 있으면 대기하다가 켜지면 자동으로 녹화를 시작하고, 해상도 → FPS → 비트레이트 순으로 최고 화질을 고릅니다.
- **끊김 복구 및 과거 구간 녹화**: CDN 장애나 네트워크 흔들림 시 한국 CDN → 과거 매니페스트 → Akamai 순으로 자동 복구하며, 가능한 경우 최대 1시간 전 구간(`--lookback`)부터 녹화할 수 있습니다.
- **무손실 병합 및 타임스탬프 정리**: 재인코딩 없이(`-c copy`) 여러 녹화 파일의 타임스탬프를 0부터 깔끔하게 정리하고 하나로 합칩니다.
- **`rclone` 클라우드 자동 업로드**: 녹화가 끝난 파일(단일·분할·병합본)과 제목 사이드카(`.txt`)를 원하는 원격 저장소로 자동 업로드·삭제합니다.
- **크로스 플랫폼 단일 바이너리**: Windows, macOS, Linux(x64/ARM64)용 실행 파일을 바로 내려받아 사용할 수 있습니다.

## 다운로드 및 설치

[Releases 페이지](https://github.com/ghfhffh12345/chzzk-recorder/releases)에서 운영체제와 아키텍처에 맞는 파일을 내려받아 압축을 해제하세요.

| 운영체제 | 아키텍처 | 파일명 |
| --- | --- | --- |
| Windows | x64 (`amd64`) | `chzzk-recorder_<버전>_windows_amd64.zip` |
| Windows | ARM64 | `chzzk-recorder_<버전>_windows_arm64.zip` |
| macOS | Apple Silicon (`arm64`) | `chzzk-recorder_<버전>_darwin_arm64.tar.gz` |
| macOS | Intel (`amd64`) | `chzzk-recorder_<버전>_darwin_amd64.tar.gz` |
| Linux | x64 (`amd64`) | `chzzk-recorder_<버전>_linux_amd64.tar.gz` |
| Linux | ARM64 | `chzzk-recorder_<버전>_linux_arm64.tar.gz` |

압축을 풀면 실행 파일(`chzzk-recorder` / `chzzk-recorder.exe`), `README.md`, `config.example.json`이 바로 들어 있습니다. 무결성 확인이 필요하면 같은 릴리즈의 `checksums.txt`(SHA-256)로 검증할 수 있습니다.

### 필요한 프로그램

- **`ffmpeg` (필수)**: `PATH`에 등록되어 있거나 `--ffmpeg` 옵션으로 경로를 지정할 수 있습니다. Windows에서는 실행 파일 기준 `ffmpeg/bin/ffmpeg.exe`도 자동으로 찾습니다.
- **`ffprobe` (선택)**: `--merge` 및 `merge` 명령의 스트림 호환성 검사, 출력 길이 검증, `--delete-source` 안전 삭제를 사용할 때 필요합니다.
- **`rclone` (선택)**: `--rclone-dest` 자동 업로드 기능을 사용할 때 필요합니다.

## 빠른 시작

채널 URL 또는 채널 ID만 넘겨 실행하면 됩니다.

**Windows (PowerShell)**

```powershell
.\chzzk-recorder.exe "https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad"
```

**macOS / Linux**

```bash
./chzzk-recorder "https://chzzk.naver.com/live/6ccaebc2569f62344c6fc257f8f2b9ad"
```

별도 옵션을 주지 않으면 현재 폴더에 `[YYYY-MM-DD HH_MM_SS] 채널명 방송제목.ts` 형식으로 저장됩니다. `--split`을 켜면 `rclone` 업로드 폴더와 동일한 `[YYYY-MM-DD HH_MM_SS] 채널명 방송제목 (liveID)` 하위 폴더를 만들어 분할 청크를 그 안에 보관하고, 방송 종료·`rclone` 업로드 완료·`--merge --delete-source` 삭제로 폴더가 완전히 비워지면 자동으로 정리합니다. 녹화 도중 `Ctrl+C`를 한 번 누르면 임시 `.part` 파일을 안전하게 마무리해 저장하고, 후처리(`--merge`)나 `rclone` 업로드가 켜져 있다면 끝까지 진행합니다. 한 번 더 누르면 즉시 중단합니다.

### 자주 쓰는 예시

```powershell
# 저장 폴더, 화질, 형식 지정
.\chzzk-recorder.exe -o "D:\recordings" -q 1080p60 -f mkv "https://chzzk.naver.com/live/<채널ID>"

# 1시간 단위로 파일 분할
.\chzzk-recorder.exe --split 1h "https://chzzk.naver.com/live/<채널ID>"

# 가능한 경우 방송 30분 전 구간부터 녹화 시작
.\chzzk-recorder.exe --lookback 30m "https://chzzk.naver.com/live/<채널ID>"

# 해외에서 SOCKS5/HTTP 프록시를 통해 API·플레이리스트·미디어 요청 우회
.\chzzk-recorder.exe --proxy "socks5://user:pass@127.0.0.1:1080" "https://chzzk.naver.com/live/<채널ID>"

# 방송 종료 후 무손실 MP4로 자동 병합하고 검증 후 원본 삭제
.\chzzk-recorder.exe --merge --merge-format mp4 --delete-source "https://chzzk.naver.com/live/<채널ID>"

# 녹화 완료 파일을 rclone 원격 저장소로 자동 이동
.\chzzk-recorder.exe --split 1h --rclone-dest "gdrive:chzzk" "https://chzzk.naver.com/live/<채널ID>"

# 오프라인이거나 현재 방송이 끝나면 대기하지 않고 종료
.\chzzk-recorder.exe --once "https://chzzk.naver.com/live/<채널ID>"
```

## 옵션 안내

시간 값은 Go duration 형식(`0s`, `30s`, `10m`, `1h` 등)을 사용합니다.

### 녹화 기본

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `-o`, `--output` | `.` | 저장 폴더 |
| `-f`, `--format` | `ts` | 출력 형식 (`ts`, `mkv`, `webm`) |
| `-q`, `--quality` | `best` | 화질 (`best`, `1080p60`, `720p60`, `480p`, `360p`, `144p` 등) |
| `--split` | `0s` | 파일 분할 주기 (`0s`면 단일 파일, 1분 단위 정수배 필수; 활성화 시 방송별 하위 폴더에 청크 저장) |
| `--lookback` | `0s` | 가능한 경우 과거 구간부터 녹화 (최대 `1h`) |
| `--wait` | `true` | 오프라인 대기 및 방송 종료 후 다음 방송 자동 대기 |
| `--once` | `false` | 오프라인이거나 현재 방송 종료 시 바로 종료 |
| `--poll-interval` | `60s` | 오프라인 상태 확인 주기 (`0s` 초과 필수) |
| `--duration` | `0s` | 최대 녹화 시간 (`0s`면 무제한) |
| `--threads` | `2` | LL-HLS 부분 조각 프리페치 동시성 (`1`–`10`) |

### 자동 병합

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `--merge` | `false` | 방송 종료 및 중단 시 무손실(`-c copy`) 타임스탬프 정규화·병합 자동 실행 (결과는 `-o` 루트에 저장) |
| `--merge-format` | `""` | 병합 출력 형식 (`ts`, `mkv`, `mp4`, `webm`; 비워 두면 입력 형식 유지) |
| `--delete-source` | `false` | `ffprobe` 검증 통과 후 원본 파일 삭제 (`--merge` 필수) |
| `--ffprobe` | `PATH` | `ffprobe` 실행 파일 경로 지정 |

### 클라우드 업로드 (`rclone`)

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `--rclone-dest` | `""` | 녹화 완료 파일을 업로드·삭제할 목적지 (`remote:path`, `--split 0s`와 `>= 1m` 모두 지원) |
| `--rclone` | `PATH` | `rclone` 실행 파일 경로 지정 |
| `--rclone-config` | `""` | `rclone.conf` 경로 지정 |
| `--rclone-args` | `""` | 추가 `rclone` 옵션 (예: `"--bwlimit 10M --tpslimit 4"`) |
| `--rclone-concurrency` | `2` | 병렬 업로드 워커 수 |
| `--rclone-timeout` | `5m` | 종료 시 남은 업로드 대기 상한 (`0s`면 무제한) |

### 인증 · 설정 · 로그 · 기타

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `--nid-aut`, `--nid-ses` | 환경 변수 | 성인·멤버십 방송용 네이버 쿠키 (`CHZZK_NID_AUT`, `CHZZK_NID_SES`) |
| `--proxy` | 환경 변수 | API·플레이리스트·미디어 요청용 프록시 URL (`http`, `https`, `socks5`, `socks5h`, `user:pass` 지원; `socks5://`도 원격 DNS 해석). `CHZZK_PROXY` → `config.json` `proxy` → `HTTP_PROXY`/`HTTPS_PROXY`/`ALL_PROXY`/`NO_PROXY` 순 폴백, 명시적 `--proxy=""`는 직접 연결 강제 |
| `--config` | `./config.json` | 설정 파일 경로 (지정 시 `./config.json` 대체, `--config=""`면 자동 로드 끔) |
| `--ffmpeg` | `PATH` | `ffmpeg` 실행 파일 경로 지정 |
| `--continuity-report` | `""` | URL·쿠키가 제외된 연속성·업로드·병합 이벤트 JSONL 저장 경로 |
| `-v`, `--verbose` | `false` | 상세 로그 출력 (URL 및 쿠키는 자동 마스킹) |
| `--quiet` | `false` | 진행률 및 설정 로드 안내 숨김 (오류는 계속 출력) |
| `--version` | - | 버전 정보 출력 후 종료 (`version` 서브커맨드도 동일) |

## 설정 파일 (`config.json`)

매번 옵션을 입력하기 번거롭다면 [`config.example.json`](config.example.json)을 `config.json`으로 복사해 실행 폴더에 두세요. 모든 항목은 선택 사항입니다.

- **우선순위**: `CLI 옵션` > `환경 변수 (CHZZK_NID_AUT, CHZZK_NID_SES, CHZZK_PROXY)` > `config.json` > `기본값` (쿠키는 `NID_AUT`/`NID_SES`를 따로 병합합니다. `config.json`의 `"proxy": ""`와 빈 `CHZZK_PROXY`는 미설정으로 취급해 표준 프록시 환경변수 폴백을 허용하며, 명시적 `--proxy`/`CHZZK_PROXY`/`config.json` `proxy` 지정 시에는 `NO_PROXY`를 무시합니다.)
- **`--config` 사용법**: `--config <경로>`로 다른 파일을 지정할 수 있고, `--config=""`로 주면 현재 폴더의 `config.json` 자동 로드를 건너뜁니다.
- **기존 설정 호환**: 알 수 없는 키는 경고 없이 무시하므로 기존 Chzzk-Rekoda `config.json`을 그대로 옮겨 쓸 수 있습니다.
- **상대 경로 기준**: `output`, `rclone.config`, `continuity_report`는 `config.json`이 있는 폴더 기준으로 해석됩니다. `ffmpeg`, `merge.ffprobe`, `rclone.path`는 경로 구분자가 포함된 상대 경로일 때만 같은 기준으로 해석되며, `"ffmpeg"` 같은 단순 이름은 `PATH`에서 찾습니다.
- **`rclone.args`**: 배열(`["--bwlimit", "10M"]`)과 단일 문자열(`"--bwlimit 10M --tpslimit 4"`) 모두 사용할 수 있습니다.
- **안전한 오류 출력**: JSON 문법 오류나 잘못된 값이 있으면 즉시 종료하며, 오류 메시지에는 원본 JSON이나 쿠키 값이 노출되지 않습니다.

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
  "proxy": "",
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

## 기존 녹화 파일 병합 (`merge`)

이미 녹화해 둔 파일이나 분할 파일을 재인코딩 없이(`-c copy`) 타임스탬프를 0부터 정리해 하나로 합칠 수 있습니다.

```powershell
# 폴더 안의 분할 파일을 방송 접두사 기준으로 자동 그룹화해 병합
.\chzzk-recorder.exe merge "D:\recordings"

# 여러 파일을 지정한 순서로 병합하고 MP4로 저장
.\chzzk-recorder.exe merge -f mp4 -o "D:\merged" "part1.ts" "part2.ts"

# 자연 정렬 + 미완성 .part 포함 + ffprobe 검증 후 원본 삭제
.\chzzk-recorder.exe merge --sort natural --include-part --delete-source "seg_2.ts" "seg_10.ts"
```

| 옵션 | 기본값 | 설명 |
| --- | --- | --- |
| `-o`, `--output` | 입력 폴더 | 출력 저장 폴더 (`config.json`의 `output`은 상속하지 않음; 상위 폴더 지정 시 하위 방송 폴더의 결과도 상위 폴더에 저장) |
| `-f`, `--format` | 입력 형식 | 출력 형식 (`ts`, `mkv`, `mp4`, `webm`; 비워 두면 입력 형식 유지) |
| `--ffmpeg` | `PATH` | `ffmpeg` 실행 파일 경로 |
| `--ffprobe` | `PATH` | `ffprobe` 실행 파일 경로 (없으면 경고 후 병합은 시도하되 `--delete-source`는 차단) |
| `--delete-source` | `false` | `ffprobe` 스트림·길이 검증 통과 시 원본 파일, 미사용 `.txt` 파일 및 비워진 방송 하위 폴더 삭제 |
| `--include-part` | `false` | 미완성 `.part` 파일 포함 |
| `--sort` | `input` | 명시적 파일 목록 정렬 방식 (`input`, `natural`) |
| `--config` | `./config.json` | 설정 파일 경로 (`--config=""`면 자동 로드 끔) |
| `--continuity-report` | `""` | 병합 이벤트(`kind: "merge"`) JSONL 저장 경로 |
| `-v`, `--verbose`, `--quiet` | `false` | 로그 수준 설정 |

> 상위 폴더를 지정하면 직계 하위 방송 폴더(`[YYYY-MM-DD HH_MM_SS] ...`)도 함께 탐색해 재연결 등으로 접두사가 다른 청크들을 확장자별로 시간순 단일 그룹으로 병합합니다(출력 파일명은 첫 청크 접두사 사용, `liveID` 제외). 방송 도중 해상도나 코덱 등 스트림 사양이 바뀌면 무손실 병합을 유지하기 위해 호환 구간별로 `_part1`, `_part2`로 나누어 저장하고 경고를 출력합니다.

## 자주 묻는 질문

- **해외에서 `--lookback`이나 지역제한 방송이 안 돼요.**
  `--proxy` 옵션, `CHZZK_PROXY` 환경 변수, 또는 `config.json`의 `"proxy"`에 한국 프록시(`http://`, `https://`, `socks5://`, `socks5h://`, 인증 포함 가능)를 설정하세요. `chzzk-recorder`의 API·플레이리스트·미디어 요청만 프록시를 거치며 `rclone` 업로드는 영향을 받지 않습니다. 프록시 연결이 실패해도 직접 연결로 우회하지 않고 에러·재시도로만 동작합니다.
- **성인·멤버십 방송이 녹화되지 않아요.**
  네이버 로그인 쿠키(`NID_AUT`, `NID_SES`)를 환경 변수(`CHZZK_NID_AUT`, `CHZZK_NID_SES`), `config.json`, 또는 `--nid-aut`/`--nid-ses` 옵션으로 설정하세요. 쿠키는 치지직 API(`api.chzzk.naver.com/service/`) 요청에만 전송되며 CDN 요청이나 로그에는 노출되지 않습니다.
- **`--merge`와 `--rclone-dest`를 함께 쓰면 어떻게 되나요?**
  실시간 분할 업로드 대신 방송이 끝나고 병합·정규화가 성공한 뒤 최종 결과물(및 `.txt` 파일)만 업로드합니다.
- **방송 제목이 너무 길면 어떻게 되나요?**
  OS 파일명 길이 제한(255바이트)에 맞춰 자동으로 자르고, 원본 제목을 담은 `.txt` 파일을 같은 이름으로 함께 저장합니다(`rclone` 업로드 시에도 같이 이동합니다).
- **버전은 어떻게 확인하나요?**
  `chzzk-recorder --version` 또는 `chzzk-recorder version`을 실행하세요.

## 주의사항

- 녹화한 영상의 사용 및 보관은 스트리머의 가이드라인, 저작권법, 치지직 이용약관을 준수해야 합니다.
- 본 프로젝트는 네이버 및 치지직과 무관한 비공식 도구입니다.
