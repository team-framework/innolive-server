# innolive-server

실시간 WebRTC 라이브 방송을 받아 **AI 비식별화** 를 거친 뒤, 처리된 영상을 사용자에게 전달하고 방송 플랫폼으로 송출하는 Go 미디어 서버입니다.

서버는 사용자의 카메라 프레임을 받아 AI 서버로 전달합니다. AI 서버는 등록된 얼굴을 제외한 나머지 얼굴을 블러 처리하고, 서버는 그 결과를 사용자와 라이브로 내보냅니다. 방송 화면에 노출된 주변 사람들의 얼굴을 가려주는 라이브 방송 서버입니다.

---

## 이 프로젝트가 해결하는 문제

야외에서 방송을 켜면 발행자 뒤로 지나가는 사람들의 얼굴이 그대로 나갑니다. innolive-server는 방송 파이프라인 중간에 AI 프라이버시 단계를 넣어 본인 얼굴만 남기고 나머지 얼굴을 블러 처리합니다. AI 처리가 실패하면 서버는 원본을 내보내는 대신 화면을 검게 덮습니다.

## 주요 기능

- **WebRTC 인제스트/전달**: [pion/webrtc](https://github.com/pion/webrtc) 기반. STUN/TURN, ICE 재연결 유예, 네트워크 전환 시 ICE restart 복구를 지원합니다.
- **AI 프라이버시 파이프라인**: 프레임을 AI 서버로 보내 얼굴을 블러 처리합니다. `bypass`, `fixed_delay`, `real` 세 모드가 있고, 워커 여러 대 중 활성 스트림이 가장 적은 워커에 분배합니다.
- **fail-closed 실패 처리**: AI 처리가 지연되거나 실패하면 미처리 원본 대신 검은 화면을 내보냅니다.
- **AI 워커 상시 감시**: 주기마다 실제 프레임을 왕복시키는 프로브를 돌려, 프로세스는 살아 있는데 추론만 죽은 워커를 잡아냅니다.
- **플랫폼 송출**: 사용자가 연결한 YouTube 계정으로 방송을 만들고 FFmpeg로 RTMP 송출합니다. 방송 준비와 라이브 전환을 나눠서, 시청자에게 보이기 전에 화면을 확인할 수 있습니다.
- **방송 설정 저장**: 제목·설명·공개 범위·아동용 여부·카테고리·썸네일을 세션에 저장했다가 방송 준비 때 반영합니다.
- **비식별화 토글**: 송출을 유지한 채 AI 처리만 켜고 끕니다.
- **참조 얼굴 관리**: 블러에서 제외할 "본인 얼굴"을 REST API로 등록하고 삭제합니다.
- **세션 소유권 인증**: 세션마다 발급하는 토큰으로 소유자만 세션을 제어합니다.
- **사용자 계정 관리**: PostgreSQL + GORM. Google/Apple OAuth와 이메일 인증으로 계정을 만들고, 로그인 세션과 탈퇴를 다룹니다.
- **관측성**: Prometheus 메트릭, 구조화 JSON 로그, pprof 프로파일링(기본 꺼짐).
- **번들 웹 클라이언트**: 로그인부터 방송까지 확인할 수 있는 정적 클라이언트를 `/client/`로 서빙합니다.

## 기술 스택

| 영역 | 사용 기술 |
|------|-----------|
| 언어/런타임 | Go 1.25 |
| WebRTC | pion/webrtc v4, pion/rtp |
| AI 연동 | gRPC, protobuf |
| 미디어 트랜스코딩 | FFmpeg |
| DB | PostgreSQL 16, GORM, golang-migrate |
| 캐시 | Redis 7 (이메일 인증 코드, 가입 대기 상태) |
| 플랫폼 연동 | YouTube Data API v3 (방송 생성·라이브 전환) |
| 배포 | Docker / Docker Compose, GitHub Actions |

## 아키텍처

미디어 평면은 발행자에서 뷰어와 YouTube까지 프레임이 흐르는 경로입니다. 제어 평면은 계정과 방송 설정, 플랫폼 API를 다룹니다.

```
미디어 평면

[Publisher]
    │  WebRTC (H.264 영상 + Opus 오디오)
    ▼
internal/server   시그널링(WebSocket)
    │
    ▼
internal/session  세션·소유권·ICE 복구
    │
    ▼
internal/media    Processor ──gRPC(프레임)──► [AI 서버] ──블러 처리된 프레임──┐
    │ ◄──────────────────────────────────────────────────────────────────────┘
    │
    ├──► Track  ──WebRTC──►  [Viewer]
    └──► Egress ──FFmpeg──►  RTMP  ──►  [YouTube Live]


제어 평면

internal/server (REST)
    ├──► internal/auth      ──► PostgreSQL  계정·리프레시 세션·연결된 송출 계정
    │                       ──► Redis       이메일 인증 코드·가입 대기 상태
    └──► internal/streaming ──► YouTube Data API  방송 생성 / 라이브 전환 / 종료
```

### 코드 구조

```
cmd/server/            진입점: 설정 로드, DB/마이그레이션, 서버 부트스트랩
internal/
├── config/            환경변수 기반 설정 로드/검증
├── server/            HTTP 라우팅, REST 핸들러, 시그널링, 세션 소유권 인증
│   └── static/client/ 번들 웹 클라이언트 (`/client/`로 서빙)
├── session/           세션 매니저, 소유권, 시그널링 상태, ICE 복구, 방송 설정
├── media/             WebRTC 트랙, AI 프로세서, FFmpeg, RTMP 송출, 오디오 파이프
├── ai/                AI gRPC 클라이언트 풀, 기동 preflight, 상시 준비 상태 감시
├── auth/              계정·토큰·OAuth·이메일 인증·탈퇴·연결된 송출 계정
├── streaming/         송출 플랫폼 공통 계약(Prepare/GoLive/Stop)과 YouTube 구현
├── origin/            HTTP와 WebSocket이 공유하는 단일 Origin 정책
├── database/          PostgreSQL 연결·커넥션 풀, 마이그레이션(SQL 포함)
└── metrics/           Prometheus 레지스트리, 프로세스 메트릭
api/proto/             AI 프로세서 gRPC 정의 (+ 생성된 코드)
deploy/                프로덕션 compose·릴리스 적용 스크립트·운영 가이드
```

## 시작하기

### 사전 요구사항

- Go 1.25+
- FFmpeg (모든 프라이버시 모드에서 필수)
- PostgreSQL 16 (Docker Compose로 함께 실행 가능)
- Redis 7 (이메일 회원가입과 인증 코드를 쓸 때. Docker Compose에 포함)
- (선택) AI 서버. `real` 모드에서 gRPC로 연결합니다.

PostgreSQL에 연결하지 못하면 서버는 부팅 도중 종료합니다.

### Docker Compose로 실행

```bash
cp .env.example .env
# .env에서 POSTGRES_PASSWORD 설정
docker compose up --build
```

Compose는 서버를 `:8000`(HTTP)과 `50002-50020/udp`(WebRTC)로 엽니다. UDP 포트 구성은 [WebRTC 포트 구성](#webrtc-포트-구성)을 참고하세요.

### 로컬에서 직접 실행

```bash
export DATABASE_URL="postgres://innolive:innolive@localhost:5432/innolive?sslmode=disable"
make run          # go run ./cmd/server
```

### 개발 명령어

```bash
make build        # 바이너리 빌드
make test         # 전체 테스트
make test-race    # 레이스 감지 테스트
make proto        # protobuf 코드 생성
```

`internal/media`와 `internal/session`에는 고루틴·atomic·mutex가 몰려 있습니다. 두 패키지를 고쳤다면 `make test-race`까지 돌리세요.

## 설정

모든 설정은 환경변수로 주입합니다. 전체 목록과 기본값은 [`.env.example`](.env.example)를 참고하세요. 아래 표의 기본값은 코드(`internal/config`)가 쓰는 값입니다. `.env.example`이 로컬 개발용으로 다른 값을 싣는 항목은 설명에 적었습니다.

### 서버 · AI

| 변수 | 기본값 | 설명 |
|------|--------|------|
| `HTTP_ADDR` | `:8000` | HTTP 리스닝 주소 |
| `LOG_LEVEL` | `INFO` | `DEBUG` / `INFO` / `WARN` / `ERROR` |
| `PPROF_ENABLED` | `false` | `/debug/pprof/*` 노출. 인증이 없으니 프로파일링 중에만 켜세요 |
| `AI_PRIVACY_MODE` | `real` | `bypass` / `fixed_delay` / `real`. `.env.example`은 로컬용으로 `bypass`를 싣습니다 |
| `AI_GRPC_TARGETS` | 없음 | AI 워커 gRPC 타겟 목록(쉼표 구분). 비우면 `AI_GRPC_ADDR` 하나를 씁니다 |
| `AI_GRPC_ADDR` | `localhost:50051` | 단일 타겟 지정용 |
| `AI_GRPC_TIMEOUT` | `5s` | 프레임 한 장을 처리하는 요청의 제한 시간 |
| `AI_FAILURE_POLICY` | `blackout_latch` | AI 실패 시 정책. `blackout_latch`는 검은 화면, `freeze`는 마지막 처리 프레임 유지 |
| `AI_TIMEOUT_LATCH_THRESHOLD` | `3` | 연속 타임아웃이 이 횟수를 넘으면 블랙아웃 래치를 겁니다 |
| `AI_PREFLIGHT_REQUIRED` | `false` | 기동 preflight가 실패하면 부팅을 중단할지 여부 |
| `AI_PREFLIGHT_TIMEOUT` | `30s` | preflight 프로브 제한 시간 |
| `AI_PREFLIGHT_INTERVAL` | `30s` | 상시 감시 프로브 주기. `0`은 비활성이며 `AI_READINESS_TIMEOUT`보다 길어야 합니다. 응답 불가로 판정한 워커는 새 세션 배정에서 빠지고, 그 워커의 세션은 다른 워커로 옮깁니다 |
| `AI_READINESS_TIMEOUT` | `10s` | 상시 감시 프로브 하나의 제한 시간 |
| `AI_CONTROL_ADDR` | 없음 | AI 워커 교체 제어 API 주소(루프백 IP만, 예: `127.0.0.1:9091`). 배포 스크립트가 `POST /ai/workers/replace`로 새 워커를 띄운 뒤 진행 중인 방송을 다음 프레임부터 넘기고 옛 워커를 뺍니다. 비우면 끕니다 |
| `AI_CONTROL_TOKEN` | 없음 | 제어 API Bearer 토큰(32자 이상). `AI_CONTROL_ADDR`를 쓰면 필수입니다 |
| `AI_FRAME_WIRE_FORMAT` | `jpeg` | `jpeg` / `raw` |
| `AI_FACE_SWAP_ENABLED` | `false` | 세션이 `face_anonymization: "face_swap"`을 고를 수 있는지 (AI 서버에 합성 모델·프리셋 필요) |
| `AI_FACE_SWAP_TARGETS` | 없음 | 얼굴 합성 세션만 받는 AI 워커(쉼표 구분, `AI_GRPC_TARGETS`의 일부). `AI_FACE_SWAP_ENABLED=true`일 때 합성 세션은 여기에만, 블러 세션은 나머지 워커에만 배정합니다. 합성 워커가 모두 응답 불가면 합성 세션 생성은 503 `face_swap_unavailable`입니다. 비우면 모든 워커가 두 모드를 받습니다 |
| `AI_PRIVACY_FIXED_DELAY` | `20ms` | `fixed_delay` 모드에서 넣는 지연 |
| `REFERENCE_DECODE_CONCURRENCY` | `4` | 기준 얼굴 업로드 이미지의 프로세스 전역 동시 디코딩 상한. 동시 업로드가 메모리를 쌓아 실시간 경로를 침범하는 것을 막습니다. `0`은 무제한 |

### 세션 · WebRTC

| 변수 | 기본값 | 설명 |
|------|--------|------|
| `MAX_SESSIONS` | `0` | 동시 세션 상한. `0`은 무제한이고, 초과하면 세션 생성을 거절합니다 |
| `SESSION_NEGOTIATION_TIMEOUT` | `30s` | 시그널링을 시작하지 않은 세션을 회수하기까지의 시간 |
| `INNOLIVE_REQUIRE_SESSION_AUTH` | `true` | 사용자 인증과 세션 소유권 검사. 벤치마크에서만 끕니다 |
| `WEBRTC_STUN_URLS` | `stun:stun.l.google.com:19302` | STUN 서버 목록 |
| `WEBRTC_TURN_URLS` / `WEBRTC_TURN_USERNAME` / `WEBRTC_TURN_CREDENTIAL` | 없음 | TURN 서버와 자격증명 |
| `WEBRTC_ANNOUNCED_IP` | 없음 | 서버가 후보로 알릴 공인 IP |
| `WEBRTC_UDP_MUX_PORT` | `0` | 단일 UDP 포트로 다중화. `0`이 아니면 아래 포트 범위를 무시합니다 |
| `WEBRTC_UDP_PORT_MIN` / `WEBRTC_UDP_PORT_MAX` | `50000` / `60000` | 포트 범위 방식. `.env.example`과 Compose는 `50002` / `50020`을 씁니다 |
| `WEBRTC_DISCONNECTED_GRACE` | `10s` | `disconnected` 상태를 견디는 시간 |
| `WEBRTC_RECOVERY_WINDOW` | `50s` | 네트워크 전환 뒤 ICE restart를 기다리는 세션 유지 시간 |
| `WEBRTC_RECOVERY_DEBOUNCE` | `2s` | 일시 끊김을 거르는 시간 |
| `WEBRTC_RECOVERY_MAX_ATTEMPTS` | `10` | 서버가 수락할 ICE restart offer 상한 |

### 미디어 · 송출

| 변수 | 기본값 | 설명 |
|------|--------|------|
| `FFMPEG_PATH` | `ffmpeg` | FFmpeg 실행 경로 |
| `FFMPEG_SPAWN_CONCURRENCY` | `3` | FFmpeg 동시 스폰 상한. 콜드 스파이크를 막는 자원 거버너입니다 |
| `FFMPEG_ENCODER_THREADS` | `1` | 인코더 스레드 수 |
| `ENABLE_AUDIO_EGRESS` | `false` | 발행자 마이크(Opus)를 함께 송출. 끄면 무음으로 나갑니다 |
| `EGRESS_AUDIO_OFFSET_MS` | `0` | A/V 싱크 보정(밀리초). 양수면 오디오를 늦춥니다 |
| `EGRESS_VIDEO_BITRATE` | 없음 | 송출 비트레이트 고정. 비우면 해상도에 따라 정합니다 |
| `EGRESS_VIDEO_SIZE` | 없음 | 송출 해상도 고정(예: `1280x720`). 비우면 첫 프레임 해상도를 따릅니다 |
| `DECODER_PIN_LONG_EDGE` | `0` | 디코더 출력 장변 고정. 켜면 GPU 부하가 크게 올라가니 `MAX_SESSIONS`를 다시 재고 프로덕션에 넣으세요 |
| `EGRESS_LATENCY_LOG` | `false` | 인제스트에서 송출까지의 지연 통계 로깅(측정용) |

> 송출 대상은 사용자마다 연결한 플랫폼 계정에서 나옵니다. 서버에 스트림 키를 넣는 설정은 없습니다.

### 데이터 · 인증

| 변수 | 기본값 | 설명 |
|------|--------|------|
| `DATABASE_URL` | 없음 | PostgreSQL 연결 문자열. 운영에서는 TLS 연결 문자열을 쓰세요 |
| `DATABASE_MIGRATION_MODE` | `auto` | `auto`(GORM AutoMigrate) / `versioned`(내장 SQL) / `off` |
| `AUTH_ACCESS_TOKEN_TTL` / `AUTH_REFRESH_TOKEN_TTL` | `15m` / `720h` | 액세스·리프레시 토큰 수명 |
| `AUTH_CORS_ALLOWED_ORIGINS` | 로컬 개발 오리진 | 허용할 브라우저 오리진 목록 |
| `GOOGLE_OAUTH_WEB_CLIENT_ID` | 없음 | 로그인용 Google ID 토큰 audience |
| `APPLE_TEAM_ID` / `APPLE_CLIENT_ID` / `APPLE_KEY_ID` / `APPLE_PRIVATE_KEY_PATH` | 없음 | Apple 로그인 설정 |
| `YOUTUBE_OAUTH_CLIENT_ID` / `YOUTUBE_OAUTH_CLIENT_SECRET` | 없음 | **송출용** YouTube OAuth. 로그인용 Google OAuth와 별개 클라이언트이고, 둘 다 있어야 연동이 켜집니다 |
| `AUTH_PROVIDER_TOKEN_ENCRYPTION_KEY_BASE64` | 없음 | 저장하는 플랫폼 토큰을 암호화하는 32바이트 AES-256 키. 송출 연동을 켤 때 필요합니다 |
| `AUTH_EMAIL_SMTP_HOST` | 없음 | SMTP 호스트. 비어 있으면 이메일 로그인 API가 통째로 꺼집니다 |
| `AUTH_EMAIL_REDIS_ADDR` | 없음 | 가입 대기 정보와 인증 코드를 보관하는 Redis 주소 |
| `AUTH_EMAIL_VERIFICATION_CODE_TTL` | `5m` | 회원가입 인증 코드 만료 시간 |

### 비인증 체험 대기열 운영 계약

`GUEST_QUEUE_ENABLED=true`이면 비인증 사용자는 `POST /guest-queue`를 통해서만
체험 WebRTC 세션을 만들 수 있습니다. 이 기능은 개발용 인증 우회가 아니므로
`INNOLIVE_REQUIRE_SESSION_AUTH=true`를 유지합니다.

- `MAX_SESSIONS`는 반드시 `2` 이상이어야 합니다. 게스트의 활성 세션과 60초 입장
  예약을 합친 수는 `floor(MAX_SESSIONS × 0.5)`를 넘을 수 없고, 로그인 사용자는
  이 게스트 상한의 영향을 받지 않습니다.
- `GUEST_QUEUE_REDIS_ADDR`은 활성화 시 필수입니다. 인증 이메일용 Redis와 같은
  인스턴스를 사용해도 되며 게스트 키는 별도 접두어로 분리됩니다. Redis를 사용할 수
  없으면 게스트 큐와 게스트 세션 생성은 `503 queue_unavailable`으로 실패합니다.
- 대기표는 `GUEST_QUEUE_TTL`(기본 10분) 안에 heartbeat가 없으면 만료됩니다. SSE는
  순번 알림용이며 TTL을 연장하지 않습니다. 대기열은 최대 100명이고, 게스트 생성은
  IP별 5회/분 및 30회/시간으로 제한됩니다. 초과 응답은 `429`와 `Retry-After`입니다.
- admission 토큰은 한 번만 쓸 수 있으며 `GUEST_ADMISSION_TTL`(기본 60초) 안에
  소비하지 않으면 예약이 회수됩니다. 게스트 세션은 `GUEST_SESSION_TTL`(기본 10분)
  뒤 종료되고, 명시적 삭제·협상 실패·서버 종료를 포함한 모든 종료 경로에서 등록한
  기준 얼굴과 AI whitelist를 제거합니다.
- 허용된 특정 CORS origin에는 credential 응답이 적용됩니다. 게스트 대기열을 켠
  운영 환경에서는 `AUTH_CORS_ALLOW_ALL_ORIGINS=true`를 사용할 수 없고,
  `AUTH_CORS_ALLOWED_ORIGINS`에 기존 운영 웹 origin(예: `https://innolive.studio`)이
  포함되어 있어야 합니다.
- reverse proxy 또는 ingress를 거치면 `GUEST_QUEUE_TRUSTED_PROXY_CIDRS`에 서버로
  직접 접속하는 proxy CIDR만 설정합니다. 비워 두면 TCP peer IP를 사용합니다.

Prometheus에서는 `innolive_guest_queue_waiting`, `innolive_guest_active_sessions`,
`innolive_guest_admission_reservations`, `innolive_guest_queue_admitted_total`,
`innolive_guest_queue_expired_total`, `innolive_guest_rate_limited_total`로 대기열
상태를 관측합니다.

서버는 설정이 갖춰진 기능의 라우트만 마운트합니다. SMTP 설정이 없으면 이메일 가입 경로를, YouTube OAuth 설정이 없으면 계정 연결 경로를 등록하지 않고 404로 떨어뜨립니다.

### WebRTC 포트 구성

WebRTC UDP 포트는 두 방식 중 하나로 동작하고, 로컬과 프로덕션이 서로 다릅니다.

- **포트 범위 방식**: `WEBRTC_UDP_MUX_PORT=0`일 때 `WEBRTC_UDP_PORT_MIN/MAX` 범위를 씁니다. `.env.example`과 `compose.yaml`이 이 방식입니다.
- **단일 mux 방식**: `WEBRTC_UDP_MUX_PORT`가 `0`이 아니면 그 포트 하나로 모든 세션을 다중화하고, 포트 범위 설정은 코드가 무시합니다. 프로덕션이 이 방식이니 로컬 감각으로 프로덕션 포트를 추정하지 마세요.

### WebRTC 반환 정책

GET /webrtc/config의 선택적 `features.send_only_video=true`는 이 서버의 송신 전용 지원을 알린다.
이 값이 없거나 명시적 true가 아니면 클라이언트는 기존 방향을 유지해야 한다.
영상 offer의 기본 방향은 `sendrecv`다. `sendonly` 발행자에는 `recvonly` answer를
생성해 불필요한 반환 트랙을 추가하지 않는다. 방향은 SDP 세션에서 상속되며 영상
media section의 명시적 방향이 우선한다. 기존 `sendrecv` 클라이언트의 반환·코덱·
RTCP 피드백은 유지한다. ICE restart에서도 같은 영상 방향을 유지한다.

반환을 받지 않는 발행자도 영상 디코딩·보호 처리 및 방송 플랫폼 egress fanout은
계속 수행하며 사용하지 않는 WebRTC 반환 인코더는 시작하지 않는다. 이 경우 세션 응답의 `media.video_sender_active`는 `false`이며,
입력 트랙과 처리 프레임의 존재를 반환 sender 유무와 구분해야 한다. 이 기능은
별도 `ai_processing: on_device` 직접 RTMP 세션과 다른 WebRTC 방향 선택이다.

WebRTC 반환 인코더의 목표 bitrate는 처리 프레임 해상도를 따른다. 720p 이하는
2Mbps, FHD 세션(1080×1920)은 4Mbps이며 VP8과 H.264가 같다. H.264는 상한을 목표와
같게 두고 VBV 버퍼를 1초 분량(2Mbit/4Mbit)으로 제한해 상한 없는 CRF 출력의 큰
키프레임 버스트를 막는다. 한 프레임은 버퍼 크기(720p 250KB, FHD 500KB)를 넘지
않고, 실측 키프레임은 720p 약 29KB, FHD 약 37KB다. 0.1초 버퍼는 키프레임 화질을
크게 떨어뜨려 쓰지 않는다. H.264 level은 720p 3.1, FHD 4.0이다. VP8은
`-cpu-used 8`을 유지한다. 플랫폼 RTMP egress의 `EGRESS_VIDEO_BITRATE` 정책은
유지한다. 반환 상한이
네트워크 손실이나 전체 end-to-end 지연을 보장하는 것은 아니며, 운영 계측에서
피드백 기반 품질 적응과 패킷 pacing을 별도로 검증해야 한다.

### WebRTC 네트워크 복구 계약

`GET /webrtc/config`은 ICE 서버 목록과 함께 아래 `recovery` 값을 반환합니다.
웹·iOS·macOS·Android 클라이언트는 이 값을 같은 복구 계약으로 사용합니다.

```json
{
  "iceServers": [{ "urls": ["turn:turn.example:3478"], "username": "…", "credential": "…" }],
  "recovery": { "window_ms": 50000, "debounce_ms": 2000, "max_attempts": 10 }
}
```

`disconnected`는 `debounce_ms` 뒤, `failed`는 즉시 같은 `RTCPeerConnection`의
ICE restart 복구 창으로 전이합니다. 각 복구 창에서는 restart offer를 **한 번만**
보냅니다. 해당 offer에는 새 UUID `negotiation_id`와 `ice_restart: true`를 넣고,
그 offer의 SDP에 있는 ICE `usernameFragment`와 일치하는 **클라이언트 local
candidate**만 같은 `negotiation_id`로 보냅니다. 이전 generation client candidate와
`candidate: null` 종료 신호는 서버에 보내지 않습니다. 서버도 `candidate: null`
종료 신호를 보내지 않습니다. 서버가 trickle로 보내는 candidate는 candidate 안의
ICE `ufrag`를 answer SDP의 local ufrag에 연결해 해당 generation의
`negotiation_id`로 전달합니다.

offer를 보낸 뒤에는 브라우저의 STUN/TURN 연결 검사가 계속 진행됩니다. 클라이언트는
5초마다 로컬 `RTCPeerConnection` 상태만 관찰하며, 그 관찰 타이머에서 추가 offer를
보내거나 `/webrtc/config`를 다시 요청하지 않습니다. 서버의 `max_attempts`는 잘못된
복구 요청을 막는 수락 상한(현재 10)이며, 정상 클라이언트의 복구 횟수 정책이 아닙니다.
`window_ms` 안에 연결되지 않으면 서버가 세션을 종료합니다. 이후 클라이언트의
`GET /sessions/{id}` polling은 `404 not_found`를 받고 PeerConnection·signaling
WebSocket·카메라·마이크를 정리합니다. `peer_connection_recovery_exhausted`는 서버
로그와 세션 close reason에서만 쓰이며 HTTP 응답 code는 아닙니다. 이전 세대 candidate는
`409 stale_negotiation`으로 거절됩니다.

복구 중 활성 RTMP egress는 사용자 pause 상태로 바뀌지 않습니다. 대신 기존 취소
슬레이트와 무음 Opus를 유지하다가, ICE 연결과 첫 정상 처리 카메라 프레임이 모두
확인된 뒤에만 카메라 영상·오디오로 돌아갑니다.

## 송출 흐름

사용자가 자기 계정을 서버에 연결합니다. 서버는 그 계정의 토큰을 암호화해 보관했다가 방송을 만들 때 씁니다.

1. **계정 연결**: 클라이언트가 얻은 인가 코드를 `POST /auth/youtube/connect`로 보내 YouTube 계정을 연결합니다. 연결 목록은 `GET /auth/streaming/accounts`로 확인하고, `DELETE /auth/streaming/accounts/{provider}`로 해제합니다.
2. **세션 생성과 방송 설정**: `POST /sessions`로 세션을 만들고, `PUT /sessions/{id}/broadcast`로 제목·설명·공개 범위·아동용 여부·카테고리·썸네일을 저장합니다. `GET /sessions/{id}/broadcast/defaults`는 폼을 채울 기본값을 줍니다.
3. **방송 준비**: `POST /sessions/{id}/stream/prepare`가 플랫폼에 방송을 만들고 RTMP 송출을 시작합니다. 이 단계에서는 시청자에게 보이지 않으니 화면을 먼저 확인할 수 있습니다.
4. **라이브 전환**: `POST /sessions/{id}/stream/golive`로 시청자에게 공개합니다.
5. **제어와 종료**: 진행 중에는 `stream/pause`와 `stream/resume`으로 송출을 멈췄다 재개합니다. `stream/stop`은 송출을 끊고 플랫폼 방송까지 정리하며, 뷰어 WebRTC와 세션은 그대로 둡니다.


세션이 어떤 이유로 끝나든(WebRTC 실패, 복구 시간 초과, 로그아웃, 명시적 삭제) 서버가 플랫폼 방송을 단계에 맞춰 정리합니다. 준비까지만 간 방송은 삭제하고, 라이브였던 방송은 종료시킵니다. 플랫폼의 autoStop을 기다리면 다음 방송과 라이브가 겹치기 때문입니다.

## 주요 HTTP 엔드포인트

세션 경로는 사용자 인증(`requireUser`)과 세션 소유권 검사(`requireSessionOwner`)를 함께 거칩니다. 활성 세션 목록을 주는 엔드포인트는 두지 않았습니다. `session_id`를 전부 노출해 토큰 모델을 무력화하기 때문입니다.

### 공통

| 메서드 | 경로 | 설명 |
|--------|------|------|
| `GET` | `/` | 서비스 이름과 기동 여부 |
| `GET` | `/health` | 서버 및 AI 런타임 상태 |
| `GET` | `/metrics` | Prometheus 메트릭 |
| `GET` | `/webrtc/config` | 클라이언트용 ICE 서버 설정과 복구 파라미터 |
| `GET` | `/signaling` | WebRTC 시그널링(WebSocket) |
| `GET` | `/client/` | 번들 웹 클라이언트 |
| `GET` | `/debug/pprof/` | 프로파일링. `PPROF_ENABLED=true`일 때만 등록합니다 |

### 비인증 체험

| 메서드 | 경로 | 설명 |
|--------|------|------|
| `POST` | `/guest-queue` | 게스트 대기표 생성 또는 기존 대기·활성 상태 조회 |
| `GET`/`DELETE` | `/guest-queue/{ticket_id}` | 게스트 대기 상태 조회/취소 |
| `POST` | `/guest-queue/{ticket_id}/heartbeat` | 게스트 대기표 TTL 연장 |
| `GET` | `/guest-queue/{ticket_id}/events` | 게스트 순번·입장 SSE 이벤트 |
| `POST` | `/guest-sessions` | admission 토큰 소비 및 게스트 세션 생성 (owner token·ICE 설정 반환) |
| `GET`/`DELETE` | `/guest/sessions/{id}` | 게스트 세션 조회/삭제 (쿠키와 owner token 필요) |
| `PATCH` | `/guest/sessions/{id}/anonymization` | 게스트 비식별화 설정 변경 (쿠키와 owner token 필요) |
| `PUT` | `/guest/sessions/{id}/mosaic-config` | 게스트 블러 강도·영역 설정 변경 (쿠키와 owner token 필요) |
| `GET`/`POST`/`DELETE` | `/guest/sessions/{id}/reference-face` | 게스트 세션별 기준 얼굴 관리 (쿠키와 owner token 필요) |

### 세션 · 송출

| 메서드 | 경로 | 설명 |
|--------|------|------|
| `POST` | `/sessions` | 세션 생성. 응답에 `owner_token`을 한 번만 실어 보냅니다 |
| `GET`/`DELETE` | `/sessions/{id}` | 세션 조회/삭제 |
| `PUT` | `/sessions/{id}/broadcast` | 방송 설정 저장(제목·설명·공개 범위·아동용 여부·카테고리·썸네일) |
| `GET` | `/sessions/{id}/broadcast/defaults` | 방송 설정 폼의 기본값 |
| `POST` | `/sessions/{id}/stream/prepare` | 방송 준비. 플랫폼 방송 생성 + RTMP 송출 시작(시청자에게 노출되지 않음) |
| `POST` | `/sessions/{id}/stream/golive` | 준비된 방송을 라이브로 전환 |
| `POST` | `/sessions/{id}/stream/pause`\|`/resume` | RTMP 송출 일시 중지/재개 |
| `POST` | `/sessions/{id}/stream/stop` | 송출 종료. 플랫폼 방송도 단계에 맞춰 정리(뷰어 WebRTC·세션은 유지) |
| `PATCH` | `/sessions/{id}/anonymization` | `{ "enabled": true\|false }`로 비식별화 AI 처리만 켜거나 끔(WebRTC·RTMP 송출 유지) |
| `PUT` | `/sessions/{id}/mosaic-config` | 얼굴·번호판 블러 강도·영역 변경(송출 유지, 다음 프레임부터 적용). [블러 강도·영역](#블러-강도영역) 참고 |

### 블러 강도·영역

`PUT /sessions/{id}/mosaic-config` 본문은 세션 설정 전체입니다. 빠지거나 `null`인 필드는 AI 기본값이고 `0`과 구분합니다. `{}`는 전부 기본값으로 되돌립니다. 응답의 `media.mosaic_config`가 현재 값입니다.

| 필드 | 범위 | 비우면 | 의미 |
|------|------|--------|------|
| `blur_radius` | 0 초과 64 이하 실수 | 24 | 가우시안 블러 반경(px) |
| `pixel_size` | 정수 1..8 | 2 | 모자이크 블록 크기(px). 1이면 블러만 |
| `mask_margin` | 정수 0..64 | 8 | 검출 윤곽선 바깥으로 넓히는 폭(송출 영상 px). 0이면 윤곽선 안쪽만 |

- 범위 밖 값, 정수 필드의 음수·소수, 문자열, 모르는 필드는 400 `bad_request`(`details.field`)로 거절하고 세션 설정을 바꾸지 않습니다. AI 오류 응답 하나가 세션을 fail-closed로 잠그기 때문에 AI에는 유효한 값만 보냅니다.
- AI는 설정을 기억하지 않으므로 서버가 매 프레임 `VideoChunk.mosaic_config`로 싣습니다. 아무것도 지정하지 않은 세션은 field 7 없이 보내 이전과 같은 요청입니다.
- `mask_margin`은 `EGRESS_VIDEO_SIZE`가 있으면 그 크기 기준이며 AI 입력 프레임 픽셀로 바꿔 보냅니다(상한 64). 없으면 송출 영상과 AI 입력이 같아 그대로 보냅니다. `blur_radius`·`pixel_size`는 바꾸지 않습니다.
- 온디바이스 세션은 409 `on_device_processing`입니다.

### 참조 얼굴

| 메서드 | 경로 | 설명 |
|--------|------|------|
| `GET`/`POST`/`DELETE` | `/reference-face` | 참조(본인) 얼굴 등록/조회/전체 삭제 |
| `DELETE` | `/reference-face/{face_id}` | 참조 얼굴 개별 삭제 |

- AI 워커는 화이트리스트를 메모리에만 두어 재시작하면 등록 얼굴을 잃습니다. 서버는 기동 직후와 1분마다 저장된 워커별 엔트리와 각 워커의 화이트리스트를 대조하고, 한 워커에서라도 빠진 얼굴을 `faces[].reregistration_required: true`로 표시합니다. 응답 최상위 `reregistration_required`는 표시된 얼굴이 하나라도 있는지입니다. 답하지 않은 워커는 판정에 쓰지 않습니다.
- 서버는 얼굴 이미지·임베딩을 보관하지 않으므로 표시된 얼굴은 사용자가 사진을 다시 올려야 합니다. `POST /reference-face`에 `face_id` 필드와 이미지 1장을 함께 보내면 그 얼굴을 같은 `face_id`·이름으로 다시 등록하고 표시를 지웁니다(`name`을 함께 보내면 이름도 바꿉니다). 모르는 `face_id`는 404, 이미지가 1장이 아니면 400입니다. `image` 단일 필드 교체 업로드도 표시를 지웁니다.

### 인증

| 메서드 | 경로 | 설명 |
|--------|------|------|
| `POST` | `/auth/sign-up` | 이메일·비밀번호로 인증 코드를 발송하고 `signup_token` HttpOnly 쿠키 설정 |
| `POST` | `/auth/verify-email` | 쿠키의 가입 토큰과 인증 코드를 검증해 User 생성 및 Redis 상태 정리 |
| `POST` | `/auth/native/sign-up` | 네이티브 앱용. JSON 본문의 `signup_token`을 반환 |
| `POST` | `/auth/native/verify-email` | 네이티브 앱용. JSON의 `signup_token`, `verification_code`를 검증 |
| `POST` | `/auth/sign-in` | 이메일·비밀번호 로그인 및 토큰 발급 |
| `POST` | `/auth/google` | Google ID 토큰을 검증하고 토큰 발급 |
| `POST` | `/auth/apple` | Apple authorization code를 교환·검증하고 토큰 발급 |
| `POST` | `/auth/refresh` | 리프레시 토큰으로 액세스 토큰 재발급 |
| `POST` | `/auth/logout` | 로그아웃. 해당 사용자의 활성 세션도 정리 |
| `DELETE` | `/auth/me` | 계정 탈퇴. 세션·플랫폼 리소스·연결 자격증명·AI 기준 얼굴·계정 데이터를 정리한 뒤 `204 No Content`를 반환합니다 |
| `POST` | `/auth/youtube/connect` | 인가 코드를 받아 YouTube 송출 계정 연결 |
| `GET` | `/auth/youtube/config` | 웹 클라이언트가 OAuth 팝업을 초기화할 공개 설정 |
| `GET` | `/auth/streaming/accounts` | 연결된 송출 계정 목록 |
| `DELETE` | `/auth/streaming/accounts/{provider}` | 송출 계정 연결 해제 |

### 계정 탈퇴 정리 범위와 응답 계약

`DELETE /auth/me`는 현재 액세스 토큰의 사용자를 대상으로 실행합니다. 서버는 다음
순서로 정리한 뒤 마지막 데이터베이스 트랜잭션에서 계정 행을 삭제합니다. 유효한
액세스 토큰의 subject에 해당하는 사용자 행이 이미 없으면 외부 정리를 다시 실행하지
않고 응답 유실 재시도를 `204 No Content`로 조정합니다. 이 조정 경로에서는 현재 시각에
실제로 만료된 토큰만 서명·issuer·audience와 원래 유효 기간을 다시 검증합니다. 활성
사용자에게 제시된 만료 토큰, 아직 유효하지 않은 토큰, 잘못된 토큰, 그리고 행이 남은
비활성 사용자는 `401 Unauthorized`를 반환합니다. 사용자 상태 조회가 실패하면 원인을
서버 로그에 기록하고 재시도 가능한 `503 Service Unavailable`을 반환합니다.

| 대상 | 정리 내용 |
|------|----------|
| 활성 세션과 준비·라이브 방송 | 세션을 닫고 egress를 중지합니다. 준비 방송은 삭제하고 라이브 방송은 종료합니다 |
| `streaming_accounts` | YouTube 재사용 스트림을 삭제하고 Google 송출 권한을 취소한 뒤 연결 행을 삭제합니다. 스트림 삭제가 끝나면 그 식별자를 먼저 저장소에서 비워 후속 재시도에서 같은 외부 리소스를 다시 호출하지 않습니다 |
| Apple OAuth | 저장된 암호화 refresh token을 복호화해 Apple revoke API를 호출한 뒤 OAuth 행을 삭제합니다 |
| `email_accounts` | 이메일과 비밀번호 hash를 포함한 행을 삭제합니다 |
| `oauth_accounts` | provider subject, provider 이메일, 암호화 refresh token을 포함한 행을 삭제합니다 |
| `refresh_sessions` | token hash, IP 주소, User-Agent와 세션 메타데이터를 포함한 행을 삭제합니다 |
| AI·referenceStore | 사용자 AI bucket의 whitelist를 비우고 서버의 사용자별 얼굴 ID·worker entry ID·등록 시각 메타데이터를 삭제합니다. 업로드 원본은 계정별 영구 저장소에 보관하지 않으며, multipart 처리 중 생긴 요청 임시 파일은 요청이 끝날 때 제거합니다 |
| `users` | 사용자 행을 삭제합니다. 별도의 탈퇴 tombstone이나 법적 보관 예외를 두지 않습니다 |

Apple·YouTube·AI worker·파일 저장소 또는 데이터베이스 단계에서 오류가 나면 서버는
`204`를 반환하지 않습니다. YouTube 재사용 스트림을 삭제한 뒤 비운 식별자는
`streaming_accounts`에 저장하므로, 같은 인증 정보로 요청을 재시도할 때 완료한 외부
단계를 건너뜁니다. 세션 방송 정리 실패 목록은 프로세스 메모리에 보관해 같은 프로세스
안에서 재시도합니다. 같은 사용자의 탈퇴 요청이 진행 중이면
`409 withdrawal_in_progress`를, 탈퇴 중인 사용자의 세션 생성·세션 제어·시그널링·기준
얼굴 변경·송출 계정 연결/조회 요청도 같은 code를 반환합니다. 기존 `DELETE /auth/me`의
성공 응답은 계속 본문 없는 `204 No Content`입니다.

송출 플랫폼 refresh token이 이미 무효해 스트림 삭제에 인증할 수 없는 경우에는
현재 권한으로 외부 삭제를 수행할 수 없는 상태로 분류합니다. 서버의 스트림 식별자를
비우고 권한 취소를 멱등적으로 시도한 뒤 계정 데이터 삭제를 진행합니다. 이 처리는
서버가 관리하는 현재 연결과 재사용 스트림을 대상으로 하며, 이미 생성된 과거 YouTube
동영상 삭제까지 보장하지 않습니다.

## 관측성

`GET /metrics`가 `innolive_` 접두사의 Prometheus 메트릭을 노출합니다. 파이프라인을 진단할 때 먼저 보는 메트릭입니다.

- **세션**: `innolive_active_sessions`, `innolive_sessions_rejected_total`, `innolive_connection_failures_total`
- **AI 처리**: `innolive_ai_duration_seconds`, `innolive_ai_fallback_frames_total`, `innolive_ai_fallback_latched_total`, `innolive_ai_target_ready`, `innolive_ai_target_active_streams`
- **프레임 흐름**: `innolive_frame_received_total`, `innolive_frame_processed_total`, `innolive_frame_dropped_total`, `innolive_processing_queue_size`
- **송출**: `innolive_egress_frames_dropped_total`, `innolive_egress_reconnect_total`, `innolive_audio_samples_dropped_total`
- **WebRTC 복구**: `innolive_peer_recovery_started_total`, `innolive_peer_recovery_succeeded_total`, `innolive_peer_recovery_exhausted_total`

`innolive_audio_samples_dropped_total`은 `reason` 라벨로 원인을 나눕니다. `detached`(송출 연결 전 미리보기)와 `muted`(일시정지)는 정상 드롭이고, `queue_full`·`pipe_error`만 송출 중 실제 유실입니다.

`innolive_ai_target_ready`는 상시 감시 프로브가 워커마다 갱신하는 게이지입니다. 프로세스가 살아 있어도 추론이 죽은 워커는 여기서 `0`이 됩니다.

`innolive_ai_target_active_streams`는 워커마다 지금 배정된 영상 파이프라인 수입니다. 워커 하나가 프레임을 차례로 처리하므로 이 값이 한 워커에 몰리면 그 워커의 세션 지연이 늘어납니다.

## 배포

`main` 브랜치에 머지하면 GitHub Actions가 이미지를 빌드해 레지스트리에 올리고, 프로덕션 서버가 그 이미지를 받아 컨테이너를 재기동합니다. 배포 경로는 이 하나뿐입니다. 서버에 들어가 소스나 바이너리를 고치지 마세요. 자세한 절차와 비상 경로는 [`deploy/README.md`](deploy/README.md)에 있습니다.

## Third-party notices

`./cmd/server` 바이너리에 링크되는 Go 모듈 59개는 전부 허용형(MIT / BSD /
Apache-2.0)입니다. 런타임 컨테이너의 FFmpeg은 Debian이 `--enable-gpl`로
빌드하므로 GPL-2.0-or-later 조건입니다. 패키지별 라이선스와 본문은
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md)와 `third_party/licenses/`를
참고하세요. 배포 이미지에서는 `/usr/share/doc/innolive-server/`에도 들어 있습니다.

## 라이선스

Copyright 2026 team-framework

이 프로젝트는 [PolyForm Strict License 1.0.0](LICENSE)을 따릅니다. 비상업적 목적의
사용만 허용하며, 상업적 사용과 수정·재배포는 허용하지 않습니다. 이 범위를 벗어난
사용에는 저작권자의 별도 허가가 필요합니다.

### 세션별 AI 처리 위치

`POST /sessions`의 선택적 `ai_processing`은 `server`(기본) 또는 `on_device`다.
이전 서버와 같은 본문을 쓰는 앱은 `metadata.ai_processing`으로 요청할 수 있다.
둘 다 있으면 최상위 필드를 우선한다. 생성·조회 응답은 확정한 최상위 값을 반환한다.
`on_device` 세션은 이미 비식별화된 영상을 받으며 AI 스트림을 만들지 않는다.
해당 세션의 서버 비식별화 변경 요청은 409 `on_device_processing`을 반환한다.
다른 세션의 처리 모드에는 영향을 주지 않는다.

얼굴 등록은 기존 계정별 저장소를 유지한다. 한 장 업로드 시 선택적 multipart `name`을
받고 `faces[].name`으로 반환·영속화한다. 이름은 공백 정리 후 최대 40 Unicode scalar이며
CR/LF/NUL과 잘못된 UTF-8은 거절한다. 이름 없는 기존 요청·저장 데이터는 계속 지원한다.
