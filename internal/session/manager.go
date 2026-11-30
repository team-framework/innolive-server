package session

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"inno-live-server/internal/ai"
	"inno-live-server/internal/config"
	"inno-live-server/internal/media"
	"inno-live-server/internal/metrics"
	"inno-live-server/internal/plan"

	"github.com/google/uuid"
	"github.com/pion/logging"
	"github.com/pion/rtcp"
	"github.com/pion/webrtc/v4"
)

var (
	ErrInvalidAIProcessing       = errors.New("invalid AI processing mode")
	ErrOnDeviceProcessing        = errors.New("anonymization is controlled on device")
	ErrInvalidFaceAnonymization  = errors.New("invalid face anonymization")
	ErrFaceSwapUnavailable       = errors.New("face swap is not enabled on this server")
	ErrFaceSwapWorkerUnavailable = errors.New("no face swap AI worker is ready")
	ErrNotFound                  = errors.New("session not found")
	ErrCapacityExceeded          = errors.New("session capacity exceeded")
	ErrUserSessionExists         = errors.New("user already has an active session")
	ErrUserSignedOut             = errors.New("the account was signed out while the session was being created")
	ErrUserWithdrawalInProgress  = errors.New("the account is being withdrawn")
	ErrNoVideoTrack              = errors.New("no video track is available")
	ErrStreamActive              = errors.New("stream egress is already active")
	ErrStreamNotActive           = errors.New("stream egress is not active")
	ErrStreamPaused              = errors.New("stream egress is already paused")
	ErrStreamNotPaused           = errors.New("stream egress is not paused")
	ErrRecoveryAttemptsExhausted = errors.New("WebRTC recovery attempts are exhausted")
	ErrStaleNegotiation          = errors.New("signaling message belongs to a stale negotiation")
	// 플랫폼 방송 라이프사이클(준비 → 라이브) 위반.
	ErrBroadcastPrepared    = errors.New("the platform broadcast is already prepared")
	ErrBroadcastNotPrepared = errors.New("the platform broadcast is not prepared")
	ErrBroadcastLive        = errors.New("the platform broadcast is already live")
	ErrBroadcastGoingLive   = errors.New("the platform broadcast is switching to live")
	// ErrChannelInUseByOtherAccount는 같은 플랫폼 채널로 다른 InnoLive 계정이
	// 준비·송출 중이다. 한 채널은 동시에 한 계정만 송출한다(#406).
	ErrChannelInUseByOtherAccount = errors.New("the channel is broadcasting from another account")
)

type Timing struct {
	SessionToOfferMS       *int64 `json:"session_to_offer_ms"`
	OfferToAnswerMS        *int64 `json:"offer_to_answer_ms"`
	OfferToConnectedMS     *int64 `json:"offer_to_connected_ms"`
	AnswerToConnectedMS    *int64 `json:"answer_to_connected_ms"`
	OfferToICECompletedMS  *int64 `json:"offer_to_ice_completed_ms"`
	AnswerToICECompletedMS *int64 `json:"answer_to_ice_completed_ms"`
}

type StreamState struct {
	Status            string     `json:"status"`
	StartedAt         *time.Time `json:"started_at"`
	StoppedAt         *time.Time `json:"stopped_at"`
	UpdatedAt         time.Time  `json:"updated_at"`
	TargetURL         *string    `json:"target_url"`
	PublisherActive   bool       `json:"publisher_active"`
	LastError         *string    `json:"last_error"`
	StopReason        *string    `json:"stop_reason"`
	ReconnectAttempts int        `json:"reconnect_attempts"`
	VideoWidth        uint16     `json:"video_width"`
	VideoHeight       uint16     `json:"video_height"`
	VideoFPS          int        `json:"video_fps"`
	PausedAt          *time.Time `json:"paused_at"`
	// BroadcastPhase는 플랫폼 방송의 위치(idle/prepared/live)다. egress는
	// "준비만 된 방송"을 알 수 없어 egress phase에서 파생할 수 없다.
	BroadcastPhase BroadcastPhase `json:"broadcast_phase"`
}

// TargetState는 한 플랫폼으로 나가는 송출의 상태다. 대상 순서는 provider
// 이름 정렬로 고정한다 — 응답마다 순서가 흔들리면 클라이언트가 대상을
// 위치로 기억할 수 없다.
type TargetState struct {
	Provider string      `json:"provider"`
	Stream   StreamState `json:"stream"`
	// AccountID·ChannelTitle은 이 대상이 송출하는 채널이다(#390). 유튜브 채널이 여러
	// 개일 때 "○○ 채널로 송출 중"을 보여 주는 데 쓴다. 준비 전에는 비어 있다.
	AccountID    *uuid.UUID `json:"account_id,omitempty"`
	ChannelTitle string     `json:"channel_title,omitempty"`
	// VideoID는 유튜브 방송의 영상 ID다(#420). 유튜브는 방송 ID가 곧 영상 ID라, 앱이
	// 팝아웃 채팅(live_chat?v=)을 띄우는 데 쓴다. 준비 전과 치지직 대상은 비어 있다.
	VideoID string `json:"video_id,omitempty"`
}

// PeerRecoveryStatus는 WebRTC 입력 연결의 네트워크 복구 단계다. RTMP egress의
// 재연결 상태와 달리, 이 값은 같은 PeerConnection에서 ICE 후보를 다시 모으는
// 세션 계층의 수명만 나타낸다.
type PeerRecoveryStatus string

const (
	PeerRecoveryStatusIdle       PeerRecoveryStatus = "idle"
	PeerRecoveryStatusWaiting    PeerRecoveryStatus = "waiting"
	PeerRecoveryStatusRecovering PeerRecoveryStatus = "recovering"
)

// PeerConnectionState는 WebRTC 연결과 네트워크 복구 관측값을 함께 반환한다.
// StreamState와 분리하여 RTMP 장애와 입력 연결 장애를 API에서 혼동하지 않게 한다.
type PeerConnectionState struct {
	ConnectionState     string             `json:"connection_state"`
	ICEConnectionState  string             `json:"ice_connection_state"`
	SignalingState      string             `json:"signaling_state"`
	RecoveryStatus      PeerRecoveryStatus `json:"recovery_status"`
	ReconnectAttempts   int                `json:"reconnect_attempts"`
	RecoveryDeadline    *time.Time         `json:"recovery_deadline"`
	LastConnectionError *string            `json:"last_connection_error"`
}

// WebRTCRecoveryPolicy는 모든 클라이언트가 동일한 서버 복구 창 안에서 ICE
// restart를 시도하도록 /webrtc/config으로 전달하는 읽기 전용 계약이다.
type WebRTCRecoveryPolicy struct {
	WindowMS    int64 `json:"window_ms"`
	DebounceMS  int64 `json:"debounce_ms"`
	MaxAttempts int   `json:"max_attempts"`
}

type TrackState struct {
	ID         string `json:"id"`
	Kind       string `json:"kind"`
	ReadyState string `json:"ready_state"`
}

const (
	AIProcessingServer   = "server"
	AIProcessingOnDevice = "on_device"
)

// 얼굴 가림 방식이다. 세션 생성 때 정하고 바꾸지 않는다 — AI 계약상 합성 모드는
// ProcessVideo 한 RPC 동안 고정이다.
const (
	FaceAnonymizationBlur     = "blur"
	FaceAnonymizationFaceSwap = "face_swap"
)

type Response struct {
	AIProcessing string `json:"ai_processing"`
	// FaceAnonymization은 서버 처리 세션의 얼굴 가림 방식(blur·face_swap)이다.
	FaceAnonymization string              `json:"face_anonymization"`
	SessionID         string              `json:"session_id"`
	Provider          string              `json:"provider"`
	Status            string              `json:"status"`
	CreatedAt         time.Time           `json:"created_at"`
	UpdatedAt         time.Time           `json:"updated_at"`
	Metadata          map[string]string   `json:"metadata"`
	Peer              PeerConnectionState `json:"peer_connection"`
	Timing            Timing              `json:"timing"`
	Media             struct {
		RawVideoTrack          *TrackState `json:"raw_video_track"`
		ProcessedVideoTrack    *TrackState `json:"processed_video_track"`
		VideoSenderActive      bool        `json:"video_sender_active"`
		IgnoredTrackCount      int         `json:"ignored_track_count"`
		UnsupportedTrackPolicy string      `json:"unsupported_track_policy"`
		AIFallbackActive       bool        `json:"ai_fallback_active"`
		AnonymizationEnabled   bool        `json:"anonymization_enabled"`
		ScreenBlurEnabled      bool        `json:"screen_blur_enabled"`
		// MosaicConfig는 블러 강도·영역 설정이다(#483). null 필드는 AI 기본값이다.
		MosaicConfig media.MosaicConfig `json:"mosaic_config"`
	} `json:"media"`
	Stream StreamState `json:"stream"`
	// Targets는 대상별 송출 상태다(#233). 대상이 하나뿐인 세션에서는 Stream과
	// 같은 값 하나가 들어간다 — 기존 클라이언트는 Stream만 읽으면 되고,
	// 동시 송출을 아는 클라이언트는 여기서 대상을 구분한다. 대상이 아직
	// 없으면 실리지 않는다.
	Targets   []TargetState             `json:"targets,omitempty"`
	Broadcast *YouTubeBroadcastResponse `json:"broadcast"`
	// ChzzkBroadcast는 치지직 세션에서만 실린다. omitempty라 유튜브 응답은
	// 이 필드가 생기기 전과 바이트 단위로 같다.
	ChzzkBroadcast *ChzzkBroadcastResponse `json:"chzzk_broadcast,omitempty"`
	// BroadcastResolution은 세션 생성 시 정한 송출 해상도다(#271).
	BroadcastResolution string `json:"broadcast_resolution"`
	// Notices는 방송 한도 알림이다(#275). 코드별로 한 번씩 쌓인다.
	Notices []Notice `json:"notices"`
	// BroadcastRemainingSeconds는 현재 송출 방식으로 더 방송할 수 있는
	// 시간이다(#276). 월 잔여 ÷ 현재 배수와 1회 잔여 중 작은 값이다. 방송 중에는 한도
	// 점검 주기(15초)마다 갱신되고, 방송 전에는 대상 하나 기준으로, 송출이 멈춘 뒤에는
	// 마지막 값으로 실린다(#394). 무제한·게스트 세션은 null이다.
	BroadcastRemainingSeconds *int64 `json:"broadcast_remaining_seconds"`
	// ResolutionSwitch는 방송 중 해상도 전환(#283)의 진행 상태다. 전환한 적이
	// 없으면 null이다.
	ResolutionSwitch *ResolutionSwitchState `json:"resolution_switch"`
	// UpgradeOffer는 빈자리로 화질을 올릴 수 있다는 제안이다(#278). 없으면 null.
	UpgradeOffer *UpgradeOffer `json:"upgrade_offer"`
}

type Session struct {
	AIProcessing string
	// FaceAnonymization은 생성 시점에 정해지고 바뀌지 않으므로 mu 없이 읽는다.
	FaceAnonymization string
	privacyMode       config.PrivacyMode
	mu                sync.RWMutex

	ID     string
	UserID uuid.UUID
	// Provider는 이 세션이 송출할 플랫폼이다(#227). 생성 시점에 정해지고 이후
	// 바뀌지 않으므로 mu 없이 읽는다. 값 집합은 서버 계층이 검증한다 —
	// internal/session은 internal/auth에 의존하지 않는다.
	Provider string
	// Plan은 생성 시점의 소유자 요금제다(#270). 이후 바뀌지 않으므로 mu 없이
	// 읽는다. 게스트 세션과 플랜 조회가 조립되지 않은 배포(벤치·로컬)는 빈 값이다.
	Plan plan.Plan
	// BroadcastResolution은 송출 해상도(720p·fhd)다(#271). 일시정지 중 바뀔 수
	// 있으므로(#283) mu로 보호하고, 다른 패키지는 Resolution()으로 읽는다.
	// pinLongEdge는 그 해상도의 디코더 장변이다.
	BroadcastResolution string
	pinLongEdge         int
	// GuestID는 비인증 체험 세션에 서버가 발급하는 불투명 식별자다.
	// 공개 세션 응답에는 절대 포함하지 않는다.
	GuestID    string
	AIClientID string
	CreatedAt  time.Time
	UpdatedAt  time.Time
	Metadata   map[string]string
	Status     string
	PC         *webrtc.PeerConnection
	Output     *webrtc.TrackLocalStaticSample
	VideoCodec media.VideoCodec
	Sender     *webrtc.RTPSender
	Timing     Timing
	Stream     StreamState

	ownerHash        [32]byte
	rawTrackID       string
	processedTrackID string
	audioTrackID     string
	audioPipe        *media.AudioPipe
	// 시청 기기(#576): 시청 전용 토큰의 다이제스트(hasViewerToken이 false면 없음)와
	// 연결된 시청 기기(세션당 하나).
	viewerHash     [32]byte
	hasViewerToken bool
	viewer         *viewerConn
	// egress 수명은 명시적 start~stop 구간이다(#83). 트랙 수명이 아니라(#84)
	// 카메라 전환에도 살아남고, 파이프라인은 egressFanout을 통해서만 참조하므로
	// 트랙 도착 이후에 시작해도 실행 중인 파이프라인에 꽂힌다.
	// baseCtx는 세션 수명 컨텍스트로, start 시점의 egress 컨텍스트 파생원이다.
	baseCtx      context.Context
	egressFanout *media.EgressFanout
	// targets는 플랫폼별 송출 상태다(#232). 지금은 세션의 Provider 하나만
	// 채워진다 — 동시 송출(#233)이 둘째를 넣는다.
	targets   map[string]*streamTarget
	processor *media.Processor
	// mosaic은 세션 수명 동안의 얼굴·번호판 블러 누계다(#412). 파이프라인이
	// 다시 만들어져도 이어서 세고, 세션 종료 로그에 요약을 남긴다.
	mosaic *media.MosaicTally
	// aiInputPaused는 방송 pause 의도를 보존한다. egress가 재구성·재연결 중인
	// 경우와 카메라 트랙이 교체되는 경우에도 새 카메라 프레임을 AI worker로
	// 보내지 않도록, egress의 순간 상태가 아니라 세션에 기록한다.
	aiInputPaused        bool
	anonymizationEnabled bool
	screenBlurEnabled    bool
	// mosaicConfig는 세션의 블러 강도·영역이다(#483). 파이프라인이 다시 만들어져도
	// 새 Processor에 그대로 넘긴다.
	mosaicConfig media.MosaicConfig
	broadcast    *YouTubeBroadcastSettings
	// chzzkBroadcast는 치지직 대상의 방송 설정이다(#229). 동시 송출 세션은
	// broadcast와 이 필드를 함께 든다(#233) — 플랫폼이 셋 이상이 되면
	// 그때 추상화한다.
	chzzkBroadcast      *ChzzkBroadcastSettings
	ignoredTracks       int
	offerReceivedAt     time.Time
	answerCreatedAt     time.Time
	pendingICE          []webrtc.ICECandidateInit
	activeNegotiationID string
	// localCandidateRoutes는 Pion이 만든 candidate의 ufrag를 해당 candidate를
	// 수집한 signaling generation에 연결한다. Pion의 내부 queue는 callback을
	// 늦게 실행할 수 있으므로, 가변 "현재 generation"으로 후보를 표기하면 안 된다.
	localCandidateRoutes     map[string]localCandidateRoute
	localCandidateRouteOrder []string
	negotiationMu            sync.Mutex
	cancel                   context.CancelFunc
	trackCancel              context.CancelFunc
	recovery                 peerRecovery
	wasConnected             bool
	closed                   bool
	// lastActivityAt은 소유자가 마지막으로 세션을 사용한 시각이다. 미협상 회수는
	// 이 시각을 기준으로 다시 재므로, 방송 설정을 채우는 동안에는 회수되지 않는다(#147).
	lastActivityAt time.Time
	// notices는 한도 알림(#275), lastMediaFrameNano는 마지막 처리 프레임 시각이다.
	// 후자는 프레임마다 갱신되므로 잠금 없이 원자적으로 쓴다.
	notices            []Notice
	broadcastRemaining *int64
	lastMediaFrameNano atomic.Int64
	mediaIdleResetNano atomic.Int64
	// heartbeatNano는 앱이 직접 송출 중임을 마지막으로 알린 시각이다(#436).
	// 라이브 전환에서도 다시 시작한다 — 첫 하트비트 전의 공백을 입력 없음으로
	// 보지 않는다.
	heartbeatNano atomic.Int64
	// heartbeatRecordedNano는 마지막으로 저장한 하트비트를 받은 시각이다(P1-33).
	heartbeatRecordedNano atomic.Int64
	// directStops는 서버가 끝낸 직접 송출 대상과 사유다(#436). 앱만 연결을 끊을
	// 수 있으므로 다음 하트비트 응답으로 넘기고 비운다. Session.mu로 보호한다.
	directStops map[string]string
	// videoTrack·pipelineDone은 해상도 변경(#283)이 같은 트랙으로 파이프라인을
	// 다시 띄우는 데 쓴다. pipelineDone은 현재 파이프라인이 끝나면 닫힌다.
	// resolutionMu는 변경 요청을 하나씩 처리한다.
	videoTrack   *webrtc.TrackRemote
	pipelineDone chan struct{}
	resolutionMu sync.Mutex
	// aiSettingsMu는 익명화·화면 블러·블러 설정 변경을 하나씩 processor에
	// 적용한다. 적용은 진행 중인 AI 호출을 기다리므로 Session.mu 밖에서 한다(P1-1).
	aiSettingsMu     sync.Mutex
	resolutionSwitch *ResolutionSwitchState
	// aiTarget은 지금 영상 파이프라인이 배정받은 AI 워커 주소다. 그 워커가 응답
	// 불가가 되면 파이프라인을 다시 띄워 다른 워커로 옮긴다(#499). aiMovedAt은 마지막
	// 이동 시각으로, 워커 상태가 오락가락해도 이동이 반복되지 않게 한다.
	aiTarget  string
	aiMovedAt time.Time
	// aiStream은 지금 영상 파이프라인의 AI 스트림이다. 워커를 교체할 때 파이프라인을
	// 다시 띄우지 않고 다음 프레임부터 다른 워커로 넘긴다(#515). 실제 AI 모드가 아니거나
	// 파이프라인이 없으면 nil이다.
	aiStream *ai.SwitchableStream
	// handoff는 서버 교체 배포로 다른 프로세스에서 넘겨받은 세션의 이어 가기 상태다
	// (#517). 직접 만든 세션이면 nil이다.
	handoff *sessionHandoff
	// upgradeOffer는 걸려 있는 화질 올리기 제안, upgradeOffered는 제안한 적이
	// 있는지다(#278). 한 세션에 한 번만 제안한다.
	upgradeOffer   *UpgradeOffer
	upgradeOffered bool
	upgradeTimer   *time.Timer
}

// pendingCreate는 아직 sessions에 등록되지 않은 진행 중인 세션 생성이다.
// closeUserSessions는 sessions만 훑으므로 등록 전인 세션을 볼 수 없다(#180).
// 그 사이에 소유자가 로그아웃·탈퇴하면 여기에 표시를 남기고, 생성하는 쪽이
// 등록을 포기한다. revoked는 Manager.mu가 보호한다.
type pendingCreate struct {
	revoked bool
}

// UserOperationGate는 auth.AccountWithdrawalService가 구현한다. 탈퇴가 사용자의
// 정리 순서를 쥐고 있는 동안 새 회원 세션이 들어오지 못하게 매니저가 쓴다.
type UserOperationGate interface {
	BeginOperation(uuid.UUID) (func(), bool)
}

type pendingBroadcastCleanup struct {
	broadcast PlatformBroadcast
	phase     BroadcastPhase
}

type Manager struct {
	cfg       config.Config
	logger    *slog.Logger
	metrics   *metrics.Registry
	ai        *ai.Pool
	spawnGate *media.SpawnGate
	// egressSlots는 동시 송출 자리 예산이다. 상한이 필요한 이유는 GPU가 아니라
	// 회선이며, nil이면 제한도 카드 배정도 없다(종전 동작).
	egressSlots *media.EgressSlotBudget
	// onDeviceIdleTimeout은 생성 시 고정한 onDeviceIdleTimeout 값이다(#451).
	onDeviceIdleTimeout time.Duration
	api                 *webrtc.API
	ice                 []webrtc.ICEServer

	mu       sync.RWMutex
	sessions map[string]*Session
	// channelMu는 채널 선점 판정(다른 계정이 같은 채널로 송출 중인지)과 선점을
	// 한 덩어리로 만든다. 세션 잠금보다 먼저 잡는다(#406).
	channelMu sync.Mutex
	pending   int
	// pendingUsers는 아직 sessions에 등록되지 않은 생성 중인 세션의 소유자다.
	// 사용자별 상한은 세션을 map에 넣기 한참 전에 검사하므로, 예약 없이는 같은
	// 사용자의 동시 요청이 모두 검사를 통과한다. 상한이 1이라 한 사용자의 예약은
	// 최대 하나다.
	pendingUsers map[uuid.UUID]*pendingCreate
	// beforeSessionRegister는 예약과 sessions 등록 사이에 끼어들 자리다. 그 구간이
	// 로그아웃 정리가 놓치던 창인데(#180), 경합으로 재현하면 스케줄러에 좌우돼
	// GOMAXPROCS=1에서는 한 번도 그 창에 들어가지 못한다. 테스트가 그 순간을
	// 결정적으로 재현하는 데만 쓰며 운영에서는 nil이다.
	beforeSessionRegister func()
	// deleting은 sessions에서 제거됐지만 아직 서버 소유 cleanup hook까지 도달하지
	// 않은 teardown 호출을 추적한다. graceful shutdown은 hook이 쓰는 의존성을 닫기
	// 전에 이 작업들을 기다린다.
	deleting sync.WaitGroup
	// platformCleanups는 진행 중인 플랫폼 방송 정리 고루틴이다(P1-26).
	platformCleanups sync.WaitGroup
	// pipelines는 아직 살아 있는 미디어 파이프라인(FFmpeg 쌍)을 가진 세션을
	// 추적한다. map에서 제거됐지만 아직 종료되지 않은 세션도 포함하며, 종료
	// 유예 시간 동안 재연결 반복으로 프로세스가 중복 배정되지 않도록
	// MaxSessions 사용량에 계속 포함한다. 값은 세션의 실행 중인 파이프라인 수다 —
	// 카메라를 전환하면 이전 파이프라인이 끝나기 전에 새 파이프라인이 뜬다(P1-4).
	pipelines map[string]int

	// broadcastCleanup은 세션이 끝날 때 남은 플랫폼 방송을 치우는 훅이다.
	// 세션 계층은 플랫폼 provider를 몰라야 하므로(역방향 결합) 서버가 조립
	// 시점에 주입한다. nil이면 정리를 하지 않는다. phase는 정리 방법을
	// 가르는 값이다 — prepared는 삭제, live는 즉시 종료다.
	broadcastCleanup func(userID uuid.UUID, broadcast PlatformBroadcast, phase BroadcastPhase)
	// directBroadcastEnded는 직접 송출 세대가 닫힐 때의 훅이다(#437).
	directBroadcastEnded func(userID uuid.UUID, usageID string, broadcast PlatformBroadcast)
	// broadcastCleanupWithContext는 계정 탈퇴가 쓰는 동기 버전이다. 오류가 DB 삭제
	// 표시를 커밋하기 전에 DELETE /auth/me까지 전달돼야 한다.
	broadcastCleanupWithContext func(context.Context, uuid.UUID, PlatformBroadcast, BroadcastPhase) error
	sessionCleanup              func(*Session)
	userOperationGate           UserOperationGate
	planResolver                func(context.Context, uuid.UUID) (plan.Plan, error)
	// usage는 실사용 기록(#266)이다. nil이면 기록하지 않는다.
	usage UsageRecorder
	// 방송은 플랫폼 호출 전에 세션에서 빠진다. 실패한 정리를 여기 보관해 다음 탈퇴
	// 요청이 id로 다시 시도하게 한다.
	pendingWithdrawalBroadcasts map[uuid.UUID][]pendingBroadcastCleanup
	// 탈퇴 컨텍스트가 끝나기 전에 egress가 다 빠지지 않은 닫힌 세션도 다음 재시도가
	// 기다려야 한다. 포인터를 여기 두어 그 egress가 도는 동안 최종 계정 삭제를 막는다.
	pendingWithdrawalSessions map[uuid.UUID][]*Session
}

// SetBroadcastCleanup은 세션 종료 시 준비된 플랫폼 방송을 치우는 훅을 등록한다.
// WebRTC 실패·유예 시간 초과·로그아웃·명시적 삭제가 모두 Delete로 모이므로
// 훅 하나로 전부 덮인다. 서버 조립 직후 한 번만 호출한다.
func (m *Manager) SetBroadcastCleanup(cleanup func(userID uuid.UUID, broadcast PlatformBroadcast, phase BroadcastPhase)) {
	m.broadcastCleanup = cleanup
}

// SetBroadcastCleanupWithContext는 계정 탈퇴가 쓰는, 오류를 돌려주는 정리를
// 등록한다. 일반 세션 정리는 기존 비동기 콜백과 동작을 그대로 쓴다.
func (m *Manager) SetBroadcastCleanupWithContext(cleanup func(context.Context, uuid.UUID, PlatformBroadcast, BroadcastPhase) error) {
	m.broadcastCleanupWithContext = cleanup
}

// SetSessionCleanup은 모든 종료 경로(명시적 삭제, timeout, peer 실패)에 적용할
// 서버 소유 cleanup을 등록한다.
func (m *Manager) SetSessionCleanup(cleanup func(*Session)) { m.sessionCleanup = cleanup }

func (m *Manager) SetUserOperationGate(gate UserOperationGate) {
	m.userOperationGate = gate
}

// planResolveTimeout은 세션 생성 중 플랜 조회(DB 한 행)의 상한이다.
const planResolveTimeout = 5 * time.Second

// SetPlanResolver는 회원 세션 생성 시 소유자 플랜을 읽는 함수를 등록한다(#270).
// 서버 조립 직후 한 번만 호출한다.
func (m *Manager) SetPlanResolver(resolver func(context.Context, uuid.UUID) (plan.Plan, error)) {
	m.planResolver = resolver
}

// cleanupPlatformBroadcast는 세션에 남은 플랫폼 방송을 치운다. 라이브였던
// 방송도 여기서 끝낸다 — autoStop을 기다리면 그 사이(실측 약 1분)에 시작한
// 다음 방송과 겹쳐 라이브가 둘이 된다. 플랫폼 왕복이 세션 teardown을 붙잡지
// 않도록 별도 고루틴에서 돌린다.
func (m *Manager) cleanupPlatformBroadcast(s *Session) {
	s.mu.Lock()
	pending := make([]pendingBroadcast, 0, len(s.targets))
	for provider, t := range s.targets {
		m.endDirectUsageLocked(s, t, "session_closed")
		broadcast, phase := takeBroadcastLocked(s, provider)
		pending = append(pending, pendingBroadcast{broadcast: broadcast, phase: phase})
	}
	s.mu.Unlock()
	for _, item := range pending {
		m.disposeBroadcast(s.UserID, item.broadcast, item.phase)
	}
}

// endDirectUsageLocked는 앱이 직접 송출하던 대상(egress 없음)의 송출 세대를
// 닫는다(#435). egress가 있는 대상은 runEgress가 닫으므로 건드리지 않는다.
// Session.mu를 가진 호출자만 쓴다.
func (m *Manager) endDirectUsageLocked(s *Session, t *streamTarget, reason string) {
	if t.egress != nil || t.usageID == "" {
		return
	}
	m.recordUsage(UsageEvent{Kind: UsageBroadcastEnded, BroadcastID: t.usageID, Reason: reason})
	if m.directBroadcastEnded != nil && t.platformBroadcast != nil && t.platformBroadcast.BroadcastID != "" {
		// 플랫폼 시각 대조(#437)는 플랫폼 왕복이라 잠금 밖에서 돈다.
		go m.directBroadcastEnded(s.UserID, t.usageID, *t.platformBroadcast)
	}
	t.usageID = ""
}

// endDirectUsages는 세션의 직접 송출 세대를 모두 닫는다.
func (m *Manager) endDirectUsages(s *Session, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.targets {
		m.endDirectUsageLocked(s, t, reason)
	}
}

// SetDirectBroadcastEnded는 직접 송출 세대가 닫힐 때 부를 훅을 등록한다(#437).
// 서버가 플랫폼의 실제 방송 시각을 읽어 실사용 기록과 대조한다. 서버 조립 직후
// 한 번만 호출한다.
func (m *Manager) SetDirectBroadcastEnded(hook func(userID uuid.UUID, usageID string, broadcast PlatformBroadcast)) {
	m.directBroadcastEnded = hook
}

// pendingBroadcast는 세션에서 떼어낸, 아직 플랫폼에서 치우지 않은 방송이다.
type pendingBroadcast struct {
	broadcast PlatformBroadcast
	phase     BroadcastPhase
}

// takeBroadcastLocked는 정리해야 할 방송을 세션에서 떼어내고 단계를 idle로
// 되돌린다. 라이브 전환 왕복 중이면 손대지 않는다 — 이미 나간 요청의 결과를
// 받는 쪽이 마무리해야 하기 때문이다. Session.mu를 가진 호출자만 쓴다.
func takeBroadcastLocked(s *Session, provider string) (PlatformBroadcast, BroadcastPhase) {
	t := s.target(provider)
	phase := t.phase
	if phase == BroadcastPhaseGoingLive {
		return PlatformBroadcast{}, BroadcastPhaseIdle
	}
	var broadcast PlatformBroadcast
	if t.platformBroadcast != nil && (phase == BroadcastPhasePrepared || phase == BroadcastPhaseLive) {
		broadcast = *t.platformBroadcast
	} else {
		phase = BroadcastPhaseIdle
	}
	t.platformBroadcast = nil
	t.phase = BroadcastPhaseIdle
	return broadcast, phase
}

// disposeBroadcast는 떼어낸 방송을 플랫폼에서 치운다. 치울 것이 없으면 아무
// 일도 하지 않는다.
func (m *Manager) disposeBroadcast(userID uuid.UUID, broadcast PlatformBroadcast, phase BroadcastPhase) {
	if m.broadcastCleanup == nil || phase == BroadcastPhaseIdle || broadcast.BroadcastID == "" {
		return
	}
	// 종료(WaitForDeletes)가 기다리도록 센다. 기다리지 않으면 프로세스가 먼저 끝나
	// 라이브 종료 호출이 나가지 않고 방송이 autoStop까지 남는다(P1-26).
	m.platformCleanups.Add(1)
	go func() {
		defer m.platformCleanups.Done()
		m.broadcastCleanup(userID, broadcast, phase)
	}()
}

// streamPauseController는 일시 중지·재개 제어에 필요한 egress 동작만
// 나타낸다. 상태 확인과 제어 호출 사이의 종료 경합을 별도 테스트할 수 있게
// 최소 계약으로 둔다.
type streamPauseController interface {
	Status() media.EgressStatus
	Pause() bool
	Resume() bool
}

func NewManager(cfg config.Config, logger *slog.Logger, registry *metrics.Registry, aiPool *ai.Pool, spawnGate *media.SpawnGate) (*Manager, error) {
	if cfg.PrivacyMode == config.PrivacyModeReal && aiPool == nil {
		return nil, errors.New("real privacy mode requires an AI client pool")
	}
	if aiPool != nil && registry != nil {
		aiPool.SetStreamObserver(registry.SetAITargetActiveStreams)
	}
	var settingEngine webrtc.SettingEngine
	if cfg.UDPMuxPort > 0 {
		// 모든 ICE UDP 트래픽을 단일 포트에 multiplex한다. 기본값처럼 미디어를
		// ephemeral 포트 범위에 분산하면 흐름마다 NAT binding이 하나씩 생겨,
		// 다중 세션에서 가정용 공유기 NAT 테이블을 소진한다. 클라이언트가 다른
		// 장비에서 실행될 때 심한 RTP 패킷 손실로 관찰됐다. 단일 mux 포트는 이를
		// binding 하나로 줄이고 방화벽에서도 UDP 포트 하나만 열면 된다.
		udpConn, err := net.ListenUDP("udp", &net.UDPAddr{IP: net.IPv4zero, Port: cfg.UDPMuxPort})
		if err != nil {
			return nil, fmt.Errorf("open WebRTC UDP mux port %d: %w", cfg.UDPMuxPort, err)
		}
		settingEngine.SetICEUDPMux(webrtc.NewICEUDPMux(logging.NewDefaultLoggerFactory().NewLogger("ice-udp-mux"), udpConn))
	} else if err := settingEngine.SetEphemeralUDPPortRange(cfg.UDPPortMin, cfg.UDPPortMax); err != nil {
		return nil, fmt.Errorf("configure WebRTC UDP port range: %w", err)
	}
	if cfg.AnnouncedIP != "" {
		settingEngine.SetNAT1To1IPs([]string{cfg.AnnouncedIP}, webrtc.ICECandidateTypeHost)
	}
	iceServers := buildICEServers(cfg)
	manager := &Manager{
		cfg:                         cfg,
		logger:                      logger,
		metrics:                     registry,
		ai:                          aiPool,
		spawnGate:                   spawnGate,
		egressSlots:                 media.NewEgressSlotBudget(cfg.MaxEgressSlots, cfg.EgressNVENCGPUs),
		onDeviceIdleTimeout:         onDeviceIdleTimeout,
		api:                         webrtc.NewAPI(webrtc.WithSettingEngine(settingEngine)),
		ice:                         iceServers,
		sessions:                    make(map[string]*Session),
		pendingUsers:                make(map[uuid.UUID]*pendingCreate),
		pipelines:                   make(map[string]int),
		pendingWithdrawalBroadcasts: make(map[uuid.UUID][]pendingBroadcastCleanup),
		pendingWithdrawalSessions:   make(map[uuid.UUID][]*Session),
	}
	// 플랜별 전용 몫(#272). 각 플랜은 자기 몫과 하위 플랜의 빈 몫을 쓴다.
	manager.egressSlots.SetTierReserves(cfg.EgressTierReserves())
	// 자리 상한은 첫 송출을 기다리지 않고 지금 낸다. 이 게이지에서 0은
	// "제한 없음"이라, 설정해 둔 상한이 첫 방송 전까지 0으로 보이면
	// 운영자는 설정이 안 먹은 것으로 읽는다.
	registry.SetEgressSlots(manager.egressSlots.Used(), manager.egressSlots.Capacity())
	if aiPool != nil {
		// 응답 불가가 된 워커에 붙은 세션을 다른 워커로 옮긴다(#499).
		aiPool.SetReadinessObserver(manager.handleAIReadinessChange)
	}
	return manager, nil
}

func (m *Manager) ICEServers() []webrtc.ICEServer {
	result := make([]webrtc.ICEServer, len(m.ice))
	copy(result, m.ice)
	return result
}

func (m *Manager) WebRTCRecoveryPolicy() WebRTCRecoveryPolicy {
	return WebRTCRecoveryPolicy{
		WindowMS:    recoveryWindow(m.cfg).Milliseconds(),
		DebounceMS:  recoveryDebounce(m.cfg).Milliseconds(),
		MaxAttempts: recoveryMaxAttempts(m.cfg),
	}
}

// Capacity는 용량을 사용하는 세션 수(실행 중 + 예약)와 설정한 제한을 반환한다.
// 제한값 0은 무제한을 뜻한다.
func (m *Manager) Capacity() (active, limit int) {
	m.mu.RLock()
	active = len(m.sessions) + m.pending
	m.mu.RUnlock()
	return active, m.cfg.MaxSessions
}

// pipelineStarted·pipelineDone은 세션의 실행 중인 파이프라인 수를 센다. 이전
// 파이프라인의 종료가 새 파이프라인의 등록을 지우면 안 된다(P1-4).
func (m *Manager) pipelineStarted(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.pipelines[id]++
}

func (m *Manager) pipelineDone(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.pipelines[id] <= 1 {
		delete(m.pipelines, id)
		return
	}
	m.pipelines[id]--
}

// capacityInUseLocked는 실행 중인 세션, 진행 중인 예약, 종료 중인 FFmpeg 쌍이
// 남은 삭제 세션의 orphaned pipeline을 센다. 호출자는 m.mu를 잡고 있어야 한다.
func (m *Manager) capacityInUseLocked() int {
	inUse := len(m.sessions) + m.pending
	for id := range m.pipelines {
		if _, live := m.sessions[id]; !live {
			inUse++
		}
	}
	return inUse
}

// userHasSessionLocked는 userID가 이미 세션을 쓰고 있는지 본다. 실행 중인 세션과
// 생성 중인 세션을 모두 본다. 호출자는 m.mu를 잡고 있어야 한다.
func (m *Manager) userHasSessionLocked(userID uuid.UUID) bool {
	if _, creating := m.pendingUsers[userID]; creating {
		return true
	}
	for _, liveSession := range m.sessions {
		if liveSession.UserID == userID {
			return true
		}
	}
	return false
}

// Create는 새 세션을 만들고 평문 owner token과 함께 반환한다. token은 여기서
// 정확히 한 번만 반환하며, 서버는 생성 응답으로 생성자에게 전달한 뒤 다시
// 노출해서는 안 된다.
func (m *Manager) Create(metadata map[string]string) (*Session, string, error) {
	return m.CreateForUser(uuid.Nil, metadata)
}

// DefaultProvider는 송출 플랫폼을 지정하지 않은 세션이 쓰는 값이다. 기존
// 클라이언트는 provider를 보내지 않으므로 종전 동작(유튜브)이 유지된다.
const DefaultProvider = "youtube"

// youtubeProvider는 유튜브 대상 이름이다. 영상 ID처럼 유튜브에만 있는 응답 필드를 가른다.
const youtubeProvider = "youtube"

// CreateForUser는 userID가 소유하는 세션을 만든다. AI client ID는 요청 metadata로
// 받지 않고 여기서 계산해, 얼굴 whitelist와 미디어 스트림이 항상 같은 인증 범위를
// 사용하게 한다.
func (m *Manager) CreateForUser(userID uuid.UUID, metadata map[string]string) (*Session, string, error) {
	return m.CreateForUserWithProvider(userID, DefaultProvider, metadata)
}

// CreateForUserWithProvider는 송출 플랫폼을 지정해 세션을 만든다. 빈 provider는
// DefaultProvider로 채운다.
func (m *Manager) CreateForUserWithProvider(userID uuid.UUID, provider string, metadata map[string]string) (*Session, string, error) {
	return m.CreateForUserWithAIProcessing(userID, provider, AIProcessingServer, metadata)
}

// CreateForUserWithAIProcessing은 이 세션의 처리 위치를 정한다.
func (m *Manager) CreateForUserWithAIProcessing(userID uuid.UUID, provider, processing string, metadata map[string]string) (*Session, string, error) {
	return m.CreateForUserWithResolution(userID, provider, processing, "", metadata)
}

// CreateForUserWithResolution은 송출 해상도까지 정해 세션을 만든다(#271). 빈
// resolution은 720p다.
func (m *Manager) CreateForUserWithResolution(userID uuid.UUID, provider, processing, resolution string, metadata map[string]string) (*Session, string, error) {
	return m.CreateForUserWithFaceAnonymization(userID, provider, processing, resolution, "", metadata)
}

// CreateForUserWithFaceAnonymization은 얼굴 가림 방식까지 정해 세션을 만든다. 빈
// 값은 blur다. face_swap은 서버 처리 세션에서만, 합성이 켜진 배포에서만 받는다.
func (m *Manager) CreateForUserWithFaceAnonymization(userID uuid.UUID, provider, processing, resolution, faceAnonymization string, metadata map[string]string) (*Session, string, error) {
	resolution, err := normalizeResolution(resolution)
	if err != nil {
		return nil, "", err
	}
	if processing == "" {
		processing = AIProcessingServer
	}
	if processing != AIProcessingServer && processing != AIProcessingOnDevice {
		return nil, "", ErrInvalidAIProcessing
	}
	switch faceAnonymization {
	case "":
		faceAnonymization = FaceAnonymizationBlur
	case FaceAnonymizationBlur:
	case FaceAnonymizationFaceSwap:
		// 온디바이스 세션은 서버가 영상을 처리하지 않아 합성을 적용할 곳이 없다.
		if processing != AIProcessingServer {
			return nil, "", ErrInvalidFaceAnonymization
		}
		if !m.cfg.AIFaceSwapEnabled {
			return nil, "", ErrFaceSwapUnavailable
		}
		// 합성 세션은 합성 워커에만 간다(#507). 그 워커가 모두 응답 불가면 세션이
		// 처음부터 fail-closed 블러로 잠기므로, 만들기 전에 거절한다.
		if m.ai != nil && !m.ai.HasReadyTarget(true) {
			return nil, "", ErrFaceSwapWorkerUnavailable
		}
	default:
		return nil, "", ErrInvalidFaceAnonymization
	}
	return m.create(userID, "", provider, processing, resolution, faceAnonymization, metadata)
}

// CreateForGuest는 서버가 발급한 guest identity가 소유하는 세션을 만든다.
// guest route가 uuid.Nil로 인증 사용자 소유권 검사를 통과하지 못하도록 UserID와
// identity를 분리한다.
func (m *Manager) CreateForGuest(guestID string, metadata map[string]string) (*Session, string, error) {
	if strings.TrimSpace(guestID) == "" {
		return nil, "", errors.New("guest ID is required")
	}
	return m.create(uuid.Nil, guestID, DefaultProvider, AIProcessingServer, Resolution720p, FaceAnonymizationBlur, metadata)
}

func (m *Manager) create(userID uuid.UUID, guestID, provider, processing, resolution, faceAnonymization string, metadata map[string]string) (*Session, string, error) {
	if strings.TrimSpace(provider) == "" {
		provider = DefaultProvider
	}
	var releaseOperation func()
	if userID != uuid.Nil && m.userOperationGate != nil {
		var admitted bool
		releaseOperation, admitted = m.userOperationGate.BeginOperation(userID)
		if !admitted {
			return nil, "", ErrUserWithdrawalInProgress
		}
		defer releaseOperation()
	}

	// 회원은 동시에 한 세션만 가진다(#178). 전역 MAX_SESSIONS는 프로덕션에서 2라,
	// 상한이 없으면 사용자 한 명이 세션 생성을 반복하는 것만으로 다른 모든
	// 사용자의 세션 생성을 막을 수 있다. 게스트는 uuid.Nil이며 guest queue가
	// 따로 상한을 건다.
	var pending *pendingCreate
	if userID != uuid.Nil {
		m.mu.Lock()
		if m.userHasSessionLocked(userID) {
			m.mu.Unlock()
			return nil, "", fmt.Errorf("%w: user_id=%s", ErrUserSessionExists, userID)
		}
		pending = &pendingCreate{}
		m.pendingUsers[userID] = pending
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			delete(m.pendingUsers, userID)
			m.mu.Unlock()
		}()
	}
	// reserved는 이 생성이 m.pending에 잡은 자리다. 등록과 같은 m.mu 구간에서
	// 풀어야 한다 — defer까지 미루면 그 사이 세션이 sessions·pending 양쪽에
	// 집계돼 다른 생성이 부당하게 거부된다(#306).
	var reserved bool
	if limit := m.cfg.MaxSessions; limit > 0 {
		m.mu.Lock()
		if m.capacityInUseLocked() >= limit {
			active := len(m.sessions)
			m.mu.Unlock()
			m.metrics.IncSessionsRejected()
			return nil, "", fmt.Errorf("%w: active=%d limit=%d", ErrCapacityExceeded, active, limit)
		}
		m.pending++
		reserved = true
		m.mu.Unlock()
		defer func() {
			m.mu.Lock()
			if reserved {
				m.pending--
			}
			m.mu.Unlock()
		}()
	}
	// 플랜은 PeerConnection보다 먼저 읽는다 — 조회가 실패해도 정리할 자원이
	// 없다. 조회 실패를 기본 플랜으로 덮지 않는다: 유료 사용자가 소리 없이
	// 무료 제한을 받게 된다.
	var ownerPlan plan.Plan
	if userID != uuid.Nil && m.planResolver != nil {
		planCtx, cancelPlan := context.WithTimeout(context.Background(), planResolveTimeout)
		resolved, err := m.planResolver(planCtx, userID)
		cancelPlan()
		if err != nil {
			return nil, "", fmt.Errorf("resolve user plan: %w", err)
		}
		ownerPlan = resolved
	}
	ownerToken, ownerHash, err := newOwnerToken()
	if err != nil {
		return nil, "", fmt.Errorf("generate owner token: %w", err)
	}
	// 공인 IP를 host 후보로 알리면 서버는 srflx/relay가 필요 없다. 클라이언트용
	// STUN/TURN을 여기서도 쓰면 non-trickle answer가 수집 완료(응답 없는
	// 서버는 5초 타임아웃)를 기다리고 TURN relay 포트도 서버가 차지한다(#292).
	var serverICE []webrtc.ICEServer
	if m.cfg.AnnouncedIP == "" {
		serverICE = m.ice
	}
	pc, err := m.api.NewPeerConnection(webrtc.Configuration{ICEServers: serverICE})
	if err != nil {
		return nil, "", fmt.Errorf("create PeerConnection: %w", err)
	}
	id := uuid.NewString()
	ctx, cancel := context.WithCancel(context.Background())
	now := time.Now().UTC()
	aiClientID := AIClientIDForUser(userID)
	if guestID != "" {
		aiClientID = "guest:" + guestID + ":session:" + id
	}
	privacyMode := m.cfg.PrivacyMode
	if processing == AIProcessingOnDevice {
		privacyMode = config.PrivacyModeBypass
	}
	s := &Session{
		AIProcessing:         processing,
		FaceAnonymization:    faceAnonymization,
		privacyMode:          privacyMode,
		ID:                   id,
		UserID:               userID,
		Provider:             provider,
		Plan:                 ownerPlan,
		BroadcastResolution:  resolution,
		pinLongEdge:          pinLongEdgeFor(resolution, m.cfg.DecoderPinLongEdge),
		GuestID:              guestID,
		AIClientID:           aiClientID,
		CreatedAt:            now,
		UpdatedAt:            now,
		lastActivityAt:       now,
		Metadata:             copyMetadata(metadata),
		Status:               "active",
		PC:                   pc,
		Stream:               StreamState{Status: "idle", UpdatedAt: now, BroadcastPhase: BroadcastPhaseIdle},
		anonymizationEnabled: privacyMode == config.PrivacyModeReal,
		ownerHash:            ownerHash,
		cancel:               cancel,
		recovery:             peerRecovery{status: PeerRecoveryStatusIdle},
	}
	s.baseCtx = ctx
	s.egressFanout = media.NewEgressFanout()
	s.mosaic = media.NewMosaicTally()
	// 대상은 세션 생성과 함께 만들어 둔다 — 읽기 잠금만 쥔 경로에서 지연
	// 생성하면 targets 맵을 쓰기와 경합시킨다.
	s.targets = map[string]*streamTarget{provider: {phase: BroadcastPhaseIdle}}
	// audio pipe는 트랙 도착 순서와 무관하게 미리 만든다. 영상 또는 오디오 트랙의
	// OnTrack 중 무엇이 먼저 실행돼도 egress가 연결할 수 있다. 마이크 트랙이
	// 입력을 공급하고 egress가 pipe를 연결할 때까지는 샘플을 버리며 유휴 상태다.
	// 사용자별 송출(#83)에서는 세션 생성 시점에 송출 여부를 알 수 없으므로 오디오
	// egress 설정만 보고 만든다.
	if m.cfg.EnableAudioEgress {
		s.audioPipe = media.NewAudioPipe(m.logger.With("session_id", id), m.metrics, 2)
		go s.audioPipe.Run(ctx)
	}
	m.installHandlers(ctx, s)
	if m.beforeSessionRegister != nil {
		m.beforeSessionRegister()
	}
	m.mu.Lock()
	// 등록 직전에 소유자가 로그아웃·탈퇴했다면 그 정리는 이 세션을 보지 못했다(#180).
	// 같은 m.mu 아래에서 표시와 등록의 순서가 정해지므로, 표시를 봤다면 정리가
	// 지나간 뒤다. 만들어둔 것을 여기서 되돌린다.
	if pending != nil && pending.revoked {
		m.mu.Unlock()
		s.close("user_signed_out", m.logger)
		return nil, "", fmt.Errorf("%w: user_id=%s", ErrUserSignedOut, userID)
	}
	m.sessions[id] = s
	if reserved {
		m.pending--
		reserved = false
	}
	count := len(m.sessions)
	m.mu.Unlock()
	m.metrics.SetActiveSessions(count)
	m.metrics.IncConnections()
	if timeout := m.cfg.NegotiationTimeout; timeout > 0 {
		time.AfterFunc(timeout, func() { m.reapUnnegotiated(id) })
	}
	m.logger.Info("created live session", "session_id", id, "user_id", userID)
	m.recordUsage(UsageEvent{Kind: UsageSessionStarted, At: now, SessionID: id, UserID: userID, AIProcessing: processing, Resolution: resolution})
	return s, ownerToken, nil
}

// GuestCount는 guest가 소유한 활성 세션 수를 반환한다.
func (m *Manager) GuestCount() int {
	m.mu.RLock()
	defer m.mu.RUnlock()
	count := 0
	for _, liveSession := range m.sessions {
		if liveSession.GuestID != "" {
			count++
		}
	}
	return count
}

// AIClientIDForUser는 인증된 사용자가 사용하는 유일한 whitelist bucket 식별자다.
// 접두사는 호출자가 제어하는 선택자를 노출하지 않으면서 legacy global bucket
// (빈 client ID)과 구분한다.
func AIClientIDForUser(userID uuid.UUID) string {
	return "user:" + userID.String()
}

// maxNegotiationExtension은 미협상 세션이 활동으로 회수를 미룰 수 있는 상한이다.
// 마지막 활동 기준으로 타임아웃을 다시 재면(#147) 방송 설정 저장을 반복하는 것만으로
// 세션이 무기한 살아남아 MAX_SESSIONS 슬롯을 점유할 수 있어, 생성 이후 이 시간이
// 지나면 더 연장하지 않는다. 폼을 채우는 데 걸리는 시간보다 넉넉하고, 상한에 걸려
// 회수돼도 클라이언트는 새 세션으로 이어간다.
var maxNegotiationExtension = 10 * time.Minute

// reapUnnegotiated는 SESSION_NEGOTIATION_TIMEOUT 안에 협상을 시작하지 않은
// 세션을 해제한다. POST /sessions만 호출해 MAX_SESSIONS 슬롯을 무기한 점유하지
// 못하게 한다.
func (m *Manager) reapUnnegotiated(id string) {
	s, err := m.Get(id)
	if err != nil {
		return
	}
	if s.AIProcessing == AIProcessingOnDevice {
		m.reapIdleOnDevice(s)
		return
	}
	s.mu.RLock()
	// answer를 끝까지 만들어낸 세션만 협상을 시작한 것으로 본다(#178). offer 수신
	// 시각은 SDP를 적용하기 전에 기록하므로, 그 값으로 판정하면 SetRemoteDescription이
	// 실패한 세션까지 회수 대상에서 빠진다. 협상에 실패한 세션은 ICE agent가 시작되지
	// 않아 PeerConnection failed 정리 경로에도 걸리지 않아, 슬롯을 영구 점유한다.
	bare := s.answerCreatedAt.IsZero() && !s.wasConnected && !s.closed
	idleFor := time.Since(s.lastActivityAt)
	s.mu.RUnlock()
	if !bare {
		return
	}
	// 방송 설정을 저장하는 소유자는 세션을 방치한 것이 아니다(#147). 마지막 활동
	// 이후로 타임아웃을 다시 재, 폼을 채우는 동안 회수되지 않게 한다. 활동이 없는
	// 세션은 원래대로 timeout 뒤에 슬롯을 돌려준다. 연장은 maxNegotiationExtension까지만
	// 허용해 협상 없는 세션의 수명 상한을 유지한다.
	if remaining := m.cfg.NegotiationTimeout - idleFor; remaining > 0 {
		if extendable := maxNegotiationExtension - time.Since(s.CreatedAt); extendable > 0 {
			time.AfterFunc(min(remaining, extendable), func() { m.reapUnnegotiated(id) })
			return
		}
		m.logger.Info("unnegotiated session exceeded extension limit", "session_id", id,
			"limit", maxNegotiationExtension)
	}
	m.logger.Info("reaping unnegotiated session", "session_id", id, "timeout", m.cfg.NegotiationTimeout)
	_ = m.Delete(id, "negotiation_timeout")
}

// onDeviceIdleTimeout은 직접 송출 대상이 없는 온디바이스 세션을 방치로 보고
// 회수하기까지의 시간이다(#451).
var onDeviceIdleTimeout = 10 * time.Minute

// reapIdleOnDevice는 온디바이스 세션의 회수 판정이다(#451). 앱이 플랫폼으로 직접
// 송출해 시그널링을 하지 않으므로 answer가 생기지 않고, 서버 GPU도 쓰지 않는다.
// 직접 송출이 라이브이거나 전환 중이면 활동으로 보고, 그 밖에는 마지막 활동 후
// onDeviceIdleTimeout이 지나면 MAX_SESSIONS 슬롯을 돌려준다.
func (m *Manager) reapIdleOnDevice(s *Session) {
	now := time.Now()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	for _, t := range s.targets {
		if t.egress == nil && (t.phase == BroadcastPhaseGoingLive || t.phase == BroadcastPhaseLive) {
			s.lastActivityAt = now
			break
		}
	}
	idleFor := now.Sub(s.lastActivityAt)
	s.mu.Unlock()
	if remaining := m.onDeviceIdleTimeout - idleFor; remaining > 0 {
		time.AfterFunc(remaining, func() { m.reapUnnegotiated(s.ID) })
		return
	}
	m.logger.Info("reaping idle on-device session", "session_id", s.ID, "timeout", m.onDeviceIdleTimeout)
	_ = m.Delete(s.ID, "on_device_idle_timeout")
}

func (m *Manager) Get(id string) (*Session, error) {
	m.mu.RLock()
	s := m.sessions[id]
	m.mu.RUnlock()
	if s == nil {
		return nil, ErrNotFound
	}
	return s, nil
}

// VerifyOwner는 세션을 찾고 호출자가 소유자인지 확인한다. 세션이 없으면
// ErrNotFound를, token이 일치하지 않으면 ErrUnauthorized를 반환한다. 세션 인증을
// 끈 경우(로컬 개발 전용)에는 token을 검사하지 않지만 세션은 존재해야 한다.
// HTTP middleware와 WebRTC signaling 경로가 함께 사용하는 단일 관문이다.
func (m *Manager) VerifyOwner(id, token string) (*Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	if m.cfg.RequireSessionAuth && !s.verifyOwnerToken(token) {
		return nil, ErrUnauthorized
	}
	return s, nil
}

func (m *Manager) List() []*Session {
	m.mu.RLock()
	result := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		result = append(result, s)
	}
	m.mu.RUnlock()
	sort.Slice(result, func(i, j int) bool { return result[i].CreatedAt.Before(result[j].CreatedAt) })
	return result
}

// ProviderInUse는 사용자의 세션 중 그 플랫폼 대상이 준비·라이브 중이거나 송출
// 방식을 전환하는 중인지다(#348). 전환 중에는 대상이 잠깐 비었다가 다시 열리므로
// 사용 중으로 본다. accountID를 주면 그 연결(채널)로 나가는 방송만 센다(#390) —
// 아직 연결이 정해지지 않은 준비 구간과 연결 ID 없는 방송은 안전하게 사용 중으로 본다.
func (m *Manager) ProviderInUse(userID uuid.UUID, provider string, accountID uuid.UUID) bool {
	for _, s := range m.List() {
		if s.UserID != userID {
			continue
		}
		if s.ResolutionSwitching() {
			return true
		}
		s.mu.RLock()
		target := s.targets[provider]
		busy := target != nil && target.phase != BroadcastPhaseIdle
		if busy && accountID != uuid.Nil && target.platformBroadcast != nil &&
			target.platformBroadcast.AccountID != uuid.Nil && target.platformBroadcast.AccountID != accountID {
			busy = false
		}
		s.mu.RUnlock()
		if busy {
			return true
		}
	}
	return false
}

// CloseUserSessions는 탈퇴한 사용자의 모든 활성 세션을 종료한다. 세션 소유권은
// 메모리에 있으므로, 이후 API 요청을 거부하는 DB 계정 상태 확인과 함께 쓴다.
func (m *Manager) CloseUserSessions(userID uuid.UUID) {
	m.closeUserSessions(userID, "user_withdrawal")
}

// CloseUserSessionsForWithdrawal은 사용자의 세션을 닫고 플랫폼 정리가 끝나길
// 기다린다. 실패한 방송 정리는 메모리에 남겨 다음 탈퇴 요청이 같은 플랫폼 id로
// 다시 시도하게 한다.
func (m *Manager) CloseUserSessionsForWithdrawal(ctx context.Context, userID uuid.UUID) error {
	if ctx == nil {
		ctx = context.Background()
	}

	m.mu.Lock()
	if pending := m.pendingUsers[userID]; pending != nil {
		pending.revoked = true
	}
	pendingSessions := append([]*Session(nil), m.pendingWithdrawalSessions[userID]...)
	delete(m.pendingWithdrawalSessions, userID)
	sessions := make([]*Session, 0)
	for id, liveSession := range m.sessions {
		if liveSession.UserID != userID {
			continue
		}
		sessions = append(sessions, liveSession)
		m.deleting.Add(1)
		delete(m.sessions, id)
		m.egressSlots.ReleaseHold(id)
	}
	count := len(m.sessions)
	pending := append([]pendingBroadcastCleanup(nil), m.pendingWithdrawalBroadcasts[userID]...)
	m.mu.Unlock()
	m.metrics.SetActiveSessions(count)

	failed := make([]pendingBroadcastCleanup, 0, len(pending)+len(sessions))
	failedSessions := make([]*Session, 0, len(pendingSessions))
	var errs []error
	for index, item := range pending {
		if err := m.cleanupWithdrawalBroadcast(ctx, userID, item.broadcast, item.phase); err != nil {
			errs = append(errs, fmt.Errorf("retry platform broadcast cleanup: %w", err))
			failed = append(failed, pending[index:]...)
			break
		}
	}
	for _, liveSession := range pendingSessions {
		if err := m.waitForEgress(ctx, liveSession); err != nil {
			errs = append(errs, fmt.Errorf("wait for pending session egress: %w", err))
			failedSessions = append(failedSessions, liveSession)
		}
	}

	for _, liveSession := range sessions {
		// 직접 송출 세대는 egress가 없어 서버가 닫는다. 방송을 떼어내기 전에 닫아야
		// 플랫폼 시각 대조(#437)가 방송 정보를 받는다(P1-35).
		m.endDirectUsages(liveSession, "user_withdrawal")
		taken := takeWithdrawalBroadcasts(liveSession)
		liveSession.close("user_withdrawal", m.logger)
		m.recordSessionEnded(liveSession, "user_withdrawal")
		if err := m.waitForEgress(ctx, liveSession); err != nil {
			errs = append(errs, fmt.Errorf("wait for session egress: %w", err))
			failedSessions = append(failedSessions, liveSession)
		}
		for _, item := range taken {
			if err := m.cleanupWithdrawalBroadcast(ctx, userID, item.broadcast, item.phase); err != nil {
				errs = append(errs, fmt.Errorf("cleanup platform broadcast: %w", err))
				if item.phase != BroadcastPhaseIdle && item.broadcast.BroadcastID != "" {
					failed = append(failed, pendingBroadcastCleanup{broadcast: item.broadcast, phase: item.phase})
				}
			}
		}
		if m.sessionCleanup != nil {
			m.sessionCleanup(liveSession)
		}
		m.deleting.Done()
	}

	m.mu.Lock()
	if len(failed) == 0 {
		delete(m.pendingWithdrawalBroadcasts, userID)
	} else {
		if m.pendingWithdrawalBroadcasts == nil {
			m.pendingWithdrawalBroadcasts = make(map[uuid.UUID][]pendingBroadcastCleanup)
		}
		m.pendingWithdrawalBroadcasts[userID] = failed
	}
	if len(failedSessions) == 0 {
		delete(m.pendingWithdrawalSessions, userID)
	} else {
		if m.pendingWithdrawalSessions == nil {
			m.pendingWithdrawalSessions = make(map[uuid.UUID][]*Session)
		}
		m.pendingWithdrawalSessions[userID] = failedSessions
	}
	m.mu.Unlock()
	return errors.Join(errs...)
}

func (m *Manager) cleanupWithdrawalBroadcast(ctx context.Context, userID uuid.UUID, broadcast PlatformBroadcast, phase BroadcastPhase) error {
	if phase == BroadcastPhaseIdle || broadcast.BroadcastID == "" {
		return nil
	}
	if m.broadcastCleanupWithContext == nil {
		return errors.New("platform broadcast cleanup is unavailable")
	}
	return m.broadcastCleanupWithContext(ctx, userID, broadcast, phase)
}

// takeWithdrawalBroadcasts는 탈퇴로 치워야 할 방송을 대상마다 떼어낸다.
// 동시 송출 세션은 대상마다 방송이 있으므로 하나만 훑으면 나머지 플랫폼에
// 방송이 남는다(#233).
func takeWithdrawalBroadcasts(s *Session) []pendingBroadcast {
	s.mu.Lock()
	providers := make([]string, 0, len(s.targets))
	for provider := range s.targets {
		providers = append(providers, provider)
	}
	s.mu.Unlock()
	sort.Strings(providers)
	taken := make([]pendingBroadcast, 0, len(providers))
	for _, provider := range providers {
		broadcast, phase := takeWithdrawalBroadcast(s, provider)
		taken = append(taken, pendingBroadcast{broadcast: broadcast, phase: phase})
	}
	return taken
}

func takeWithdrawalBroadcast(s *Session, provider string) (PlatformBroadcast, BroadcastPhase) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t := s.target(provider)
	if t.platformBroadcast == nil {
		t.phase = BroadcastPhaseIdle
		t.goLiveStopRequested = false
		return PlatformBroadcast{}, BroadcastPhaseIdle
	}
	broadcast := *t.platformBroadcast
	phase := t.phase
	if phase == BroadcastPhaseGoingLive {
		// 탈퇴 중에는 세션 HTTP 작업이 막히므로 진행 중이던 전환은 이 시점에 끝났다.
		// 남은 표시는 라이브로 보고 자동 종료에 맡기지 않고 명시적으로 끝낸다.
		phase = BroadcastPhaseLive
	}
	if phase != BroadcastPhasePrepared && phase != BroadcastPhaseLive {
		phase = BroadcastPhaseIdle
	}
	t.platformBroadcast = nil
	t.phase = BroadcastPhaseIdle
	t.goLiveStopRequested = false
	return broadcast, phase
}

func (m *Manager) waitForEgress(ctx context.Context, s *Session) error {
	s.mu.RLock()
	waits := make([]chan struct{}, 0, len(s.targets))
	for _, target := range s.targets {
		if target.done != nil {
			waits = append(waits, target.done)
		}
	}
	s.mu.RUnlock()
	for _, done := range waits {
		if err := waitForDone(ctx, done); err != nil {
			return err
		}
	}
	return nil
}

func waitForDone(ctx context.Context, done chan struct{}) error {
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// CloseUserSessionsForLogout는 로그아웃한 사용자의 모든 활성 세션을 즉시
// 종료한다. Session.close가 egress context를 취소하면 RTMPEgress.Run은 stop
// 이벤트를 거쳐 stopped로 전이한다.
func (m *Manager) CloseUserSessionsForLogout(userID uuid.UUID) {
	m.closeUserSessions(userID, "user_logout")
}

func (m *Manager) closeUserSessions(userID uuid.UUID, reason string) {
	m.mu.Lock()
	// 생성 중인 세션은 아직 sessions에 없어 아래 스캔에 잡히지 않는다(#180).
	// 표시를 남겨 생성하는 쪽이 등록을 포기하게 한다.
	if pending := m.pendingUsers[userID]; pending != nil {
		pending.revoked = true
	}
	ids := make([]string, 0)
	for id, liveSession := range m.sessions {
		if liveSession.UserID == userID {
			ids = append(ids, id)
		}
	}
	m.mu.Unlock()
	for _, id := range ids {
		if err := m.Delete(id, reason); err != nil && !errors.Is(err, ErrNotFound) {
			m.logger.Warn("close user session failed", "session_id", id, "user_id", userID, "reason", reason, "error", err)
		}
	}
}

// streamTarget은 한 플랫폼으로 나가는 송출 한 세대다. egress와 플랫폼 방송의
// 상태가 대상마다 독립이어야 동시 송출에서 한쪽의 재연결·종료가 다른 쪽을
// 건드리지 않는다(#232). zero value는 "아무것도 없는 idle"이라 생성 시점과
// 최초 사용 시점을 구분할 필요가 없다.
type streamTarget struct {
	egress            *media.RTMPEgress
	cancel            context.CancelFunc
	done              chan struct{}
	stopReason        *string
	platformBroadcast *PlatformBroadcast
	phase             BroadcastPhase
	// goLiveStopRequested는 라이브 전환 왕복 중에 들어온 중지 요청이다.
	// 이미 플랫폼으로 나간 전환 요청은 취소할 수 없으므로, 중지가 이겼다는
	// 사실만 남겨두고 전환 결과를 받은 쪽이 방송을 종료시킨다. 대상마다
	// 따로 둔다 — 한쪽 중지가 다른 쪽의 라이브 전환을 취소하면 안 된다.
	goLiveStopRequested bool
	// channel은 이 대상이 준비 때 선점한 플랫폼 채널 키다(#406). phase가 idle이
	// 아닐 때만 의미가 있다 — 다음 선점이 덮어쓴다.
	channel string
	// usageID는 실사용 기록에서 이 egress 한 세대를 가리키는 식별자다.
	usageID string
}

// target은 provider의 송출 상태를 돌려준다. 없으면 만든다. phase만은 zero
// value("")가 아니라 idle로 시작한다 — 응답 계약의 값 집합에 빈 문자열이
// 없어서, 그대로 내보내면 클라이언트가 단계로 분기할 수 없다.
// Session.mu를 가진 호출자만 쓴다.
func (s *Session) target(provider string) *streamTarget {
	if s.targets == nil {
		s.targets = make(map[string]*streamTarget, 1)
	}
	existing, ok := s.targets[provider]
	if !ok {
		existing = &streamTarget{phase: BroadcastPhaseIdle}
		s.targets[provider] = existing
	}
	return existing
}

// targetProvider는 호출자가 고른 대상을 정한다. 생략하면 세션의 기본
// 대상(Session.Provider)이다 — 대상이 하나뿐인 세션을 다루는 호출자가
// 여전히 대부분이라, 대상을 고르는 경로(#233)를 가변 인자로 얹는다.
func (s *Session) targetProvider(providers []string) string {
	if len(providers) > 0 && providers[0] != "" {
		return providers[0]
	}
	return s.Provider
}

// readTarget은 읽기 잠금에서 쓰는 스냅샷이다. 값으로 돌려주므로 읽기 경로가
// 실수로 상태를 바꿀 수 없고, targets 맵을 읽기 중에 쓰지도 않는다.
// 대상이 아직 없으면 idle이다.
func (s *Session) readTarget(provider string) streamTarget {
	if existing := s.targets[provider]; existing != nil {
		return *existing
	}
	return streamTarget{phase: BroadcastPhaseIdle}
}

// StreamOptions는 egress 한 세대의 동작을 호출자가 조정하는 값이다. 지금은
// 재연결 예산 하나뿐이고, 0이면 media의 기본값을 쓴다. 프로바이더별 판단은
// 서버 계층이 한다 — internal/session은 플랫폼을 알지 않는다.
type StreamOptions struct {
	// Provider는 이 egress를 붙일 대상이다. 비우면 세션의 기본 대상이다.
	Provider            string
	ReconnectMaxElapsed time.Duration
	// Paused는 일시 중지 상태로 시작한다. 다른 프로세스에서 일시 중지 중이던 송출을
	// 이어 붙일 때(#517) 첫 프레임부터 슬레이트·무음을 내야 한다.
	Paused bool
}

// StartStream은 세션의 처리(블러) 완료 출력에 RTMP egress를 붙인다.
// outputURL은 스트림 키가 포함된 완성 URL이므로 로그에 남기지 않는다
// (egress가 자체 마스킹으로 기록한다). 파이프라인이 이미 돌고 있어도
// egressSlot을 통해 즉시 프레임이 흐르기 시작한다.
// startStreamPrecheck는 StartStream이 자리를 잡기 전에 하는 검증이다.
func startStreamPrecheck(s *Session, options []StreamOptions) error {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var providers []string
	if len(options) > 0 {
		providers = []string{options[0].Provider}
	}
	if s.closed {
		return ErrNotFound
	}
	if s.rawTrackID == "" {
		return ErrNoVideoTrack
	}
	if t := s.targets[s.targetProvider(providers)]; t != nil && t.egress != nil && t.stopReason == nil && t.egress.Status().Phase != media.EgressPhaseStopped {
		return ErrStreamActive
	}
	return nil
}

func (m *Manager) StartStream(id, outputURL string, options ...StreamOptions) (*Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	// 자리를 잡기 전에 싼 검증을 먼저 한다. 만석이면 자리를 기다리다 503으로
	// 끝나 실제 원인(409)이 가려지고, 검증에 걸릴 요청이 자리를 잠깐 쥐어 정상
	// 요청을 밀어낼 수 있다(P2-8). 잠금을 놓은 뒤 바뀔 수 있으므로 아래에서 다시 본다.
	if err := startStreamPrecheck(s, options); err != nil {
		return nil, err
	}
	// 자리는 세션 잠금 밖에서 잡는다 — 만석이면 짧게 기다리는데, 그동안 잠금을
	// 쥐고 있으면 같은 세션의 다른 요청까지 멈춘다. 뒤이은 검증이 실패하면
	// 아래 defer가 되돌린다.
	claim := egressClaimFor(s)
	lease, err := m.egressSlots.AcquireClaim(context.Background(), claim)
	if err != nil {
		return nil, err
	}
	started := false
	defer func() {
		if !started {
			lease.Release()
		}
	}()
	s.mu.Lock()
	defer s.mu.Unlock()
	var providers []string
	if len(options) > 0 {
		providers = []string{options[0].Provider}
	}
	provider := s.targetProvider(providers)
	t := s.target(provider)
	if s.closed {
		return nil, ErrNotFound
	}
	// 자리를 잡는 사이 해상도가 바뀌었으면(#283) 유닛을 지금 해상도로 맞춘다.
	if fhd := s.BroadcastResolution == ResolutionFHD; fhd != claim.HighRes {
		if err := m.egressSlots.ChangeResolution(s.ID, fhd); err != nil {
			return nil, err
		}
	}
	// 트랙 먼저, 시작 나중 — 종전 501 스텁 시절부터의 계약(409)을 유지한다.
	if s.rawTrackID == "" {
		return nil, ErrNoVideoTrack
	}
	// 중지가 요청된(stopReason != nil) egress는 종료 절차 중이므로 활성으로
	// 보지 않는다 — stop 직후의 재시작이 이전 Run 고루틴의 종료 타이밍에
	// 좌우되면 안 된다.
	//
	// 검사는 대상 단위다. 같은 대상에 egress를 겹쳐 붙이는 것만 막고, 다른
	// 대상의 송출은 막지 않는다 — 영상 팬아웃과 대상별 오디오 스트림이
	// 갖춰졌으므로(#232) 두 ffmpeg가 같은 파이프를 읽는 문제는 없다.
	if t.egress != nil && t.stopReason == nil && t.egress.Status().Phase != media.EgressPhaseStopped {
		return nil, ErrStreamActive
	}
	egressCtx, egressCancel := context.WithCancel(s.baseCtx)
	egress := media.NewRTMPEgress(m.cfg.FFmpegPath, m.logger.With("session_id", s.ID, "provider", provider), m.metrics, media.TranscoderOptions{
		Gate:               m.spawnGate,
		WireFormat:         m.cfg.AIWireFormat,
		EgressVideoEncoder: m.cfg.EgressVideoEncoder,
	}, outputURL, s.audioPipe, m.cfg.EgressLatencyLog, m.cfg.EgressAudioOffset, m.cfg.EgressVideoBitrate, m.cfg.EgressVideoSize)
	// 예산·카드 배정은 Run이 시작하면 고정되므로 고루틴을 띄우기 전에 정한다.
	paused := false
	if len(options) > 0 {
		egress.SetReconnectMaxElapsed(options[0].ReconnectMaxElapsed)
		paused = options[0].Paused && egress.StartPaused()
	}
	egress.SetNVENCDevice(lease.Device())
	if s.processor != nil {
		// 지금 설정보다 앞서 처리돼 큐에 남은 프레임은 정지 화면에 쓰지 않는다(#311).
		egress.InvalidateHeldFrame(s.processor.PrivacyGeneration())
	}
	m.publishEgressSlots()
	// 오디오 mute는 스트림마다 독립이므로(#232) 이전 방송이 남긴 상태가 없다.
	// 새 egress가 Attach할 때 자기 mute 의도를 싣고 시작한다.
	s.setAIInputPaused(false)
	t.egress = egress
	t.cancel = egressCancel
	t.stopReason = nil
	s.egressFanout.Add(provider, egress)
	egressDone := make(chan struct{})
	t.done = egressDone
	usageID := uuid.NewString()
	t.usageID = usageID
	s.UpdatedAt = time.Now().UTC()
	// 자리는 egress 한 세대의 수명 전체를 점유한다. 프로세스 단위로 잡으면
	// 재연결 때 반납·재획득이 일어나고, 만석이면 그 재연결이 실패한다.
	started = true
	s.restartMediaIdleClock(time.Now())
	go func() {
		defer close(egressDone)
		defer func() {
			lease.Release()
			m.publishEgressSlots()
		}()
		m.runEgress(s, provider, egress, egressCtx, usageID)
	}()
	m.recordUsage(UsageEvent{Kind: UsageBroadcastStarted, SessionID: s.ID, BroadcastID: usageID, Provider: provider})
	// 이미 라이브인 대상에 다시 붙인 송출(이관, #517)은 라이브 전환을 거치지 않는다.
	// 원장은 라이브 시각이 있는 세대만 세므로 지금부터 라이브로 기록한다.
	if t.phase == BroadcastPhaseLive {
		m.recordUsage(UsageEvent{Kind: UsageBroadcastLive, BroadcastID: usageID})
	}
	if paused {
		m.recordUsage(UsageEvent{Kind: UsageBroadcastPaused, BroadcastID: usageID})
		go m.syncAIInputPauseAfterProfile(egressCtx, s, egress)
	}
	m.logger.Info("RTMP egress started", "session_id", s.ID, "provider", provider, "url", egress.Status().TargetURL,
		"reconnect_max_elapsed", egress.ReconnectMaxElapsed(), "nvenc_device", egress.NVENCDevice(),
		"egress_slots_used", m.egressSlots.Used())
	return s, nil
}

// egressProfilePollInterval은 일시 중지로 시작한 egress의 첫 프로필 확정을 확인하는
// 간격이다. 프로필 측정은 수십 프레임(약 1초)이 걸린다.
const egressProfilePollInterval = 100 * time.Millisecond

// syncAIInputPauseAfterProfile은 일시 중지로 시작한 egress가 첫 출력 프로필을
// 확정한 뒤 AI 입력 차단을 다시 맞춘다. 프로필 측정에는 처리 프레임이 필요해 그
// 전에는 차단하지 않는다(allTargetsPaused). egress가 끝나면 함께 끝난다.
func (m *Manager) syncAIInputPauseAfterProfile(ctx context.Context, s *Session, egress *media.RTMPEgress) {
	ticker := time.NewTicker(egressProfilePollInterval)
	defer ticker.Stop()
	for egress.Status().Phase == media.EgressPhasePausedReconfiguring {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return
	}
	s.setAIInputPaused(allTargetsPausedLocked(s))
}

// egressClaimFor는 세션의 송출 회계 정보다(#272). 유닛은 세션 단위로 합산되고
// (해상도·송출 수), 등급은 Spark < Beam < Plasma다. 플랜이 없는 세션(인증을 끈
// 벤치)은 등급 규칙 없이 "none"으로 센다.
func egressClaimFor(s *Session) media.EgressClaim {
	return media.EgressClaim{
		Owner:   s.ID,
		HighRes: s.Resolution() == ResolutionFHD,
		Tier:    egressTierFor(s.Plan),
		Group:   egressGroupFor(s.Plan),
	}
}

// egressTierFor는 config.EgressTierReserves의 순서(Spark, Beam, Plasma)와 같다.
// Glow는 서버 송출 대상이 아니지만(#273이 막는다) 새어 들어오면 가장 낮게 센다.
func egressTierFor(value plan.Plan) int {
	switch value {
	case plan.Spark, plan.Glow:
		return 0
	case plan.Beam:
		return 1
	case plan.Plasma:
		return 2
	default:
		return media.EgressTierUnrestricted
	}
}

func (m *Manager) publishEgressSlots() {
	m.metrics.SetEgressSlots(m.egressSlots.Used(), m.egressSlots.Capacity())
	m.metrics.SetEgressUnitsByPlan(m.egressSlots.UsedByGroup())
}

// EgressSlots는 자리 예산이다. 누수 감시가 카드별 회계를 읽는다.
func (m *Manager) EgressSlots() *media.EgressSlotBudget { return m.egressSlots }

// runEgress는 egress의 자체 종료를 세션 슬롯 정리와 연결한다. Run 고루틴이
// 재연결 예산을 소진해 끝난 경우에도 세션과 WebRTC 미리보기는 살아 있어야 하므로,
// 이 함수는 세션을 지우지 않고 해당 egress만 슬롯에서 분리한다.
func (m *Manager) runEgress(s *Session, provider string, egress *media.RTMPEgress, egressCtx context.Context, usageID string) {
	egress.Run(egressCtx)
	status := egress.Status()

	s.mu.Lock()
	t := s.target(provider)
	// 새 egress로 교체된 경우에도 이 세대의 종료는 기록한다. 교체는 이전
	// 세대의 중지 뒤에만 가능하다.
	usageReason := "user_requested"
	switch {
	case status.StopReason != nil:
		usageReason = string(*status.StopReason)
	case t.egress == egress && t.stopReason != nil:
		usageReason = *t.stopReason
	case s.closed:
		usageReason = "session_closed"
	}
	endedAt := time.Now().UTC()
	if status.StoppedAt != nil {
		endedAt = *status.StoppedAt
	}
	m.recordUsage(UsageEvent{Kind: UsageBroadcastEnded, At: endedAt, BroadcastID: usageID, Reason: usageReason})
	if t.usageID == usageID {
		t.usageID = ""
	}
	if t.egress != egress {
		s.mu.Unlock()
		return
	}
	// 같은 세션에서 새 방송이 먼저 시작된 경우에는 ClearIf가 새 egress를
	// 지우지 않는다. 이 비교·교환은 트랙 파이프라인과의 경계를 원자적으로
	// 유지한다.
	s.egressFanout.RemoveIf(provider, egress)
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
	if !s.closed {
		// pause 상태에서 재연결 예산이 소진된 경우에도 미리보기·AI 파이프라인은
		// 계속 동작해야 하므로 egress 종료와 함께 AI 입력 차단을 해제한다.
		// 남은 대상이 아직 일시 중지 중이면 그 의도를 지키고 유지한다.
		s.setAIInputPaused(allTargetsPausedLocked(s))
	}
	// egress가 스스로 끝난 경우에도 플랫폼 방송과 단계를 정리한다. 그러지
	// 않으면 단계가 live에 남아 설정 변경이 영구히 409로 막히고, 유튜브 쪽
	// 방송도 다음 송출과 겹친다. 중지가 요청된 세대는 중지한 쪽이 이미
	// 정리했다 — 종료 유예 안에 같은 대상을 다시 준비했다면 지금 남은 방송은
	// 그 새 준비의 것이다.
	var broadcast PlatformBroadcast
	phase := BroadcastPhaseIdle
	if t.stopReason == nil {
		broadcast, phase = takeBroadcastLocked(s, provider)
	}
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()
	m.disposeBroadcast(s.UserID, broadcast, phase)

	if status.StopReason != nil {
		lastError := ""
		if status.LastError != nil {
			lastError = *status.LastError
		}
		m.logger.Warn("RTMP egress stopped after terminal recovery failure",
			"session_id", s.ID,
			"stop_reason", *status.StopReason,
			"reconnect_attempts", status.ReconnectAttempts,
			"last_error", lastError)
	}
}

// StopStream은 egress만 종료한다 — 세션과 뷰어(WebRTC) 송출은 유지된다.
// 두 번째 반환값은 호출자가 플랫폼에서 지워야 할 방송이다(없으면 zero value와
// false). 중지 시점의 단계 판정과 상태 전이가 갈라지면 라이브 전환과 경합하므로
// 한 번의 잠금 안에서 함께 정한다.
// 플랫폼 방송은 autoStop(송출 중단 약 1분 후 반영, 실측 57.6초)을 기다리지
// 않고 여기서 끝낸다 — 그 사이에 다음 방송을 시작하면 재사용 스트림 키를 통해
// 라이브가 둘이 되기 때문이다.
func (m *Manager) StopStream(id string, providers ...string) (*Session, PlatformBroadcast, BroadcastPhase, error) {
	return m.StopStreamWithReason(id, "user_requested", providers...)
}

// StopStreamWithReason은 사유를 남기고 송출을 멈춘다. 한도 집행(#275)이 실사용
// 기록에 종료 사유를 구분해 남기려고 쓴다.
func (m *Manager) StopStreamWithReason(id, reason string, providers ...string) (*Session, PlatformBroadcast, BroadcastPhase, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, PlatformBroadcast{}, BroadcastPhaseIdle, err
	}
	s.mu.Lock()
	provider := s.targetProvider(providers)
	t := s.target(provider)
	defer s.mu.Unlock()
	if t.egress == nil || t.stopReason != nil || t.egress.Status().Phase == media.EgressPhaseStopped {
		// egress 없이 준비만 된 방송(치지직: egress는 라이브 전환에서 붙는다)은
		// 여기서 놓아준다 — 그러지 않으면 라이브 전환이나 세션 삭제 외에는
		// 준비 상태를 빠져나갈 길이 없다. 유튜브는 준비와 동시에 egress가
		// 붙으므로 이 분기에 오지 않는다.
		// 온디바이스 세션은 앱이 직접 송출해 egress가 없으므로(#438) 라이브
		// 방송도 여기서 놓아준다. 전환 왕복 중이면 전환 결과를 받은 쪽이
		// 방송을 종료시키도록 중지 요청만 남긴다.
		if s.AIProcessing == AIProcessingOnDevice && t.egress == nil && t.phase == BroadcastPhaseGoingLive {
			t.goLiveStopRequested = true
			s.UpdatedAt = time.Now().UTC()
			return s, PlatformBroadcast{}, BroadcastPhaseIdle, nil
		}
		// 이관 재개(StartStream)에 실패한 서버 처리 대상도 egress 없는 live로 남는다.
		// 놓아주지 않으면 멈출 길이 없다(P1-38).
		if t.phase == BroadcastPhasePrepared || (t.egress == nil && t.phase == BroadcastPhaseLive) {
			if s.AIProcessing == AIProcessingOnDevice && t.phase == BroadcastPhaseLive && reason != "user_requested" {
				// 사용자가 아니라 서버가 끝낸 직접 송출은 앱이 모르므로 알린다.
				if s.directStops == nil {
					s.directStops = make(map[string]string)
				}
				s.directStops[provider] = reason
			}
			m.endDirectUsageLocked(s, t, reason)
			broadcast, phase := takeBroadcastLocked(s, provider)
			s.UpdatedAt = time.Now().UTC()
			m.logger.Info("prepared broadcast released", "session_id", s.ID, "provider", broadcast.Provider)
			return s, broadcast, phase, nil
		}
		return nil, PlatformBroadcast{}, BroadcastPhaseIdle, ErrStreamNotActive
	}
	s.egressFanout.Remove(provider)
	t.egress.Stop()
	t.cancel()
	t.stopReason = &reason
	// stop은 egress만 끝내고 WebRTC 처리 파이프라인은 유지하는 기존 계약을
	// 보존한다. pause 상태에서 stop한 경우에도 이후 처리 프레임은 다시 AI로
	// 보낼 수 있게 차단을 해제한다 — 단, 남은 대상이 아직 멈춰 있으면
	// 그 일시 중지가 풀리는 셈이므로 유지한다. stopReason을 먼저 남겨
	// 방금 끝낸 대상이 이 판정에서 빠지게 한다.
	s.setAIInputPaused(allTargetsPausedLocked(s))
	// 라이브 전환 왕복 중이면 상태를 지우지 않는다 — 전환 결과를 받은 쪽이
	// 방송을 종료시켜야 하므로 중지가 요청됐다는 사실만 남긴다.
	if t.phase == BroadcastPhaseGoingLive {
		t.goLiveStopRequested = true
		s.UpdatedAt = time.Now().UTC()
		m.logger.Info("RTMP egress stopped", "session_id", s.ID, "provider", provider, "reason", reason)
		return s, PlatformBroadcast{}, BroadcastPhaseIdle, nil
	}
	broadcast, phase := takeBroadcastLocked(s, provider)
	s.UpdatedAt = time.Now().UTC()
	m.logger.Info("RTMP egress stopped", "session_id", s.ID, "provider", provider, "reason", reason)
	return s, broadcast, phase, nil
}

// PauseStream은 RTMP 연결을 유지한 채 실행 중인 egress를 일시 중단 상태로
// 표시한다. 미디어 계층은 기록된 출력 형식으로 취소 슬레이트를 공급하게 되며,
// 이 제어 동작 자체는 플랫폼 방송을 종료하지 않는다.
func (m *Manager) PauseStream(id string, providers ...string) (*Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	t := s.target(s.targetProvider(providers))
	defer s.mu.Unlock()
	if t.egress == nil || t.stopReason != nil {
		return nil, ErrStreamNotActive
	}
	if err := pauseEgress(t.egress); err != nil {
		return nil, err
	}
	m.recordUsage(UsageEvent{Kind: UsageBroadcastPaused, BroadcastID: t.usageID})
	// AI 입력은 세션에 하나뿐이라 대상 하나를 멈춘다고 끊으면 나머지 대상의
	// 화면까지 정지한다. 남은 대상이 전부 멈춘 뒤에만 차단한다.
	s.setAIInputPaused(allTargetsPausedLocked(s))
	s.UpdatedAt = time.Now().UTC()
	m.logger.Info("RTMP egress paused", "session_id", s.ID)
	return s, nil
}

// allTargetsPausedLocked는 송출 중인 대상이 전부 일시 중단 상태인지다.
// Session.mu를 가진 호출자만 쓴다.
func allTargetsPausedLocked(s *Session) bool {
	phases := make([]media.EgressPhase, 0, len(s.targets))
	for _, t := range s.targets {
		if t.egress == nil || t.stopReason != nil {
			continue
		}
		phases = append(phases, t.egress.Status().Phase)
	}
	return allTargetsPaused(phases)
}

// allTargetsPaused는 대상들의 단계로 AI 입력 차단 여부를 정한다. 하나라도
// 실제 영상을 내보내는 중이면 끊을 수 없다 — 입력은 세션에 하나뿐이라 끊는
// 순간 그 대상 시청자의 화면도 멈춘다. 이미 끝난(stopped) 대상은 세지 않는다:
// 활성으로 세면 한 대상이 스스로 끝났을 때 나머지의 일시 중지가 풀린다.
// 출력 프로필을 측정 중인(paused_reconfiguring) 대상은 처리 프레임을 받아야 측정을
// 끝내므로 차단하지 않는다 — 프레임은 측정에만 쓰고 송출하지 않는다.
func allTargetsPaused(phases []media.EgressPhase) bool {
	paused := 0
	for _, phase := range phases {
		switch {
		case phase == media.EgressPhaseStopped:
			continue
		case egressSuspendsAIInput(phase):
			paused++
		default:
			return false
		}
	}
	return paused > 0
}

// egressSuspendsAIInput은 대상이 처리 프레임 없이 버티는 일시 중지 단계인지다.
// AI 입력 차단(allTargetsPaused)과 입력 없음 판정(BroadcastActivity)이 같은
// 기준을 써야 한다 — 끊긴 동안에는 프레임이 없어 입력 없음으로 오판한다.
func egressSuspendsAIInput(phase media.EgressPhase) bool {
	return phase == media.EgressPhasePaused || phase == media.EgressPhasePausedReconnecting
}

// ResumeStream은 일시 중단된 egress를 다시 실제 영상 상태로 표시한다. 같은
// egress를 계속 사용하므로 플랫폼 방송과 측정된 출력 형식도 유지된다.
func (m *Manager) ResumeStream(id string, providers ...string) (*Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	s.mu.Lock()
	t := s.target(s.targetProvider(providers))
	defer s.mu.Unlock()
	if t.egress == nil || t.stopReason != nil {
		return nil, ErrStreamNotActive
	}
	if err := resumeEgress(t.egress); err != nil {
		return nil, err
	}
	m.recordUsage(UsageEvent{Kind: UsageBroadcastResumed, BroadcastID: t.usageID})
	s.setAIInputPaused(false)
	s.restartMediaIdleClock(time.Now())
	s.UpdatedAt = time.Now().UTC()
	m.logger.Info("RTMP egress resumed", "session_id", s.ID)
	return s, nil
}

// SetAnonymizationEnabled는 WebRTC·RTMP 송출과 독립적으로 AI 처리만 켜고 끈다.
// 꺼져 있는 동안에는 원본 프레임이 두 출력으로 그대로 나가고, 빠른 재활성화를
// 위해 기존 gRPC bidi stream은 열어 둔다.
func (m *Manager) SetAnonymizationEnabled(id string, enabled bool) (*Session, error) {
	return m.changeAISetting(id, func(s *Session) {
		s.anonymizationEnabled = enabled
	}, func(processor *media.Processor) {
		processor.SetAnonymizationEnabled(enabled)
	}, "anonymization changed", "enabled", enabled)
}

// changeAISetting은 세션의 AI 처리 설정을 바꾼다. 세션 상태는 Session.mu 안에서
// 바꾸고, processor 적용은 그 밖에서 한다. processor는 진행 중인 AI 호출이 끝나야
// 설정을 바꾸므로(최대 AI 타임아웃) 잠금을 쥔 채 기다리면 같은 세션의 조회와 다른
// API가 모두 멈춘다(P1-1). 적용 뒤에는 바뀌기 전에 처리된 프레임이 입력 공백 때
// 정지 화면으로 다시 나가지 않게 한다(#311). 그사이 새로 붙은 egress도 포함하도록
// 적용 뒤의 목록을 쓴다.
func (m *Manager) changeAISetting(id string, update func(*Session), apply func(*media.Processor), message string, attrs ...any) (*Session, error) {
	s, err := m.Get(id)
	if err != nil {
		return nil, err
	}
	s.aiSettingsMu.Lock()
	defer s.aiSettingsMu.Unlock()
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return nil, ErrNotFound
	}
	if s.AIProcessing == AIProcessingOnDevice {
		s.mu.Unlock()
		return nil, ErrOnDeviceProcessing
	}
	update(s)
	processor := s.processor
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	if processor != nil {
		apply(processor)
		s.mu.Lock()
		for _, egress := range activeEgressesLocked(s) {
			egress.InvalidateHeldFrame(processor.PrivacyGeneration())
		}
		s.mu.Unlock()
	}
	m.logger.Info(message, append([]any{"session_id", s.ID}, attrs...)...)
	return s, nil
}

// SetScreenBlurEnabled는 송출을 끊지 않고 화면 전체 블러를 켜고 끈다(#465).
// 켜져 있는 동안 두 출력 모두 AI 결과 대신 화면 전체 블러가 나간다.
func (m *Manager) SetScreenBlurEnabled(id string, enabled bool) (*Session, error) {
	return m.changeAISetting(id, func(s *Session) {
		s.screenBlurEnabled = enabled
	}, func(processor *media.Processor) {
		processor.SetScreenBlurEnabled(enabled)
	}, "screen blur changed", "enabled", enabled)
}

// SetMosaicConfig는 송출을 끊지 않고 다음 프레임부터 블러 강도·영역을 바꾼다(#483).
// 설정 전체를 바꾸며 비운 필드는 AI 기본값으로 돌아간다. 범위 밖 값은 AI에 닿기
// 전에 거절한다 — AI 오류 응답 하나가 세션을 블랙아웃으로 잠근다.
func (m *Manager) SetMosaicConfig(id string, cfg media.MosaicConfig) (*Session, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	return m.changeAISetting(id, func(s *Session) {
		s.mosaicConfig = cfg.Clone()
	}, func(processor *media.Processor) {
		processor.SetMosaicConfig(cfg)
	}, "mosaic config changed", "mosaic_config", cfg)
}

func pauseEgress(egress streamPauseController) error {
	switch egress.Status().Phase {
	case media.EgressPhaseStopped:
		return ErrStreamNotActive
	case media.EgressPhasePaused, media.EgressPhasePausedReconfiguring, media.EgressPhasePausedReconnecting:
		return ErrStreamPaused
	case media.EgressPhaseStreaming, media.EgressPhaseReconfiguring:
		// 아래 Pause 호출로 실제 상태 전이를 수행한다.
	default:
		// idle과 reconnecting은 출력 형식이 확정됐거나 RTMP가 살아 있다는
		// 보장이 없으므로 일시 중단을 허용하지 않는다.
		return ErrStreamNotActive
	}
	if !egress.Pause() {
		switch egress.Status().Phase {
		case media.EgressPhaseStopped:
			return ErrStreamNotActive
		case media.EgressPhasePaused, media.EgressPhasePausedReconfiguring, media.EgressPhasePausedReconnecting:
			return ErrStreamPaused
		default:
			return ErrStreamNotActive
		}
	}
	return nil
}

func resumeEgress(egress streamPauseController) error {
	switch egress.Status().Phase {
	case media.EgressPhaseStopped:
		return ErrStreamNotActive
	case media.EgressPhasePaused:
		// 아래 Resume 호출로 실제 상태 전이를 수행한다.
	default:
		return ErrStreamNotPaused
	}
	if !egress.Resume() {
		if egress.Status().Phase == media.EgressPhaseStopped {
			return ErrStreamNotActive
		}
		return ErrStreamNotPaused
	}
	return nil
}

// setAIInputPaused는 Session.mu를 가진 호출자만 사용한다. Processor는 내부
// 잠금으로 진행 중인 AI 호출을 기다린 뒤 stream을 닫으므로, pause API가
// 성공으로 반환된 뒤에는 새 카메라 프레임이 AI worker에 전달되지 않는다.
func (s *Session) setAIInputPaused(paused bool) {
	s.aiInputPaused = paused
	if s.processor == nil {
		return
	}
	if paused {
		s.processor.SuspendAIInput()
		return
	}
	s.processor.ResumeAIInput()
}

func (m *Manager) Delete(id, reason string) error {
	m.mu.Lock()
	s := m.sessions[id]
	if s == nil {
		m.mu.Unlock()
		return ErrNotFound
	}
	// 세션을 제거하기 전에 등록해 CloseAll 뒤 WaitForDeletes가 이미 진행 중인
	// teardown을 놓치지 않게 한다.
	m.deleting.Add(1)
	delete(m.sessions, id)
	count := len(m.sessions)
	m.mu.Unlock()
	defer m.deleting.Done()
	// 걸려 있던 화질 올리기 제안의 보류를 돌려준다(#278).
	m.egressSlots.ReleaseHold(id)
	m.metrics.SetActiveSessions(count)
	if s.handoffPending() {
		s.close(reason, m.logger)
		m.logger.Info("dropped uncommitted handed-off session", "session_id", id, "reason", reason)
		return nil
	}
	// close가 phase를 건드리지는 않지만, 정리 대상 판단은 닫기 전에 읽는다.
	m.cleanupPlatformBroadcast(s)
	s.close(reason, m.logger)
	m.recordSessionEnded(s, reason)
	if m.sessionCleanup != nil {
		m.sessionCleanup(s)
	}
	return nil
}

// WaitForDeletes는 CloseAll이 남은 세션을 제거할 때 이미 진행 중이던 teardown을
// 기다린다. graceful process shutdown에서 AI whitelist client 같은 서버 소유
// cleanup 의존성을 닫기 전에 사용한다.
func (m *Manager) WaitForDeletes(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		m.deleting.Wait()
		// 삭제가 끝나면 그 삭제가 시작한 플랫폼 방송 정리도 기다린다.
		m.platformCleanups.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
		return ctx.Err()
	}

	m.mu.RLock()
	pending := make([]*Session, 0)
	for _, sessions := range m.pendingWithdrawalSessions {
		pending = append(pending, sessions...)
	}
	m.mu.RUnlock()
	for _, s := range pending {
		if err := m.waitForEgress(ctx, s); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) CloseAll() {
	m.mu.Lock()
	sessions := make([]*Session, 0, len(m.sessions))
	for _, s := range m.sessions {
		sessions = append(sessions, s)
	}
	m.sessions = make(map[string]*Session)
	m.mu.Unlock()
	m.metrics.SetActiveSessions(0)
	for _, s := range sessions {
		if s.handoffPending() {
			s.close("application_shutdown", m.logger)
			continue
		}
		m.cleanupPlatformBroadcast(s)
		s.close("application_shutdown", m.logger)
		m.recordSessionEnded(s, "application_shutdown")
		if m.sessionCleanup != nil {
			m.sessionCleanup(s)
		}
	}
	// 종료 중인 FFmpeg 쌍이 정상적으로 끝날 때까지 기다려, shutdown 중 프로세스가
	// 자식 프로세스를 고아로 남기지 않게 한다. 대기 시간은 grace period보다 조금
	// 길게 제한한다.
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		m.mu.RLock()
		remaining := len(m.pipelines)
		m.mu.RUnlock()
		if remaining == 0 {
			return
		}
		time.Sleep(50 * time.Millisecond)
	}
	m.mu.RLock()
	remaining := len(m.pipelines)
	m.mu.RUnlock()
	if remaining > 0 {
		m.logger.Warn("media pipelines still draining at shutdown", "remaining", remaining)
	}
}

// handleAudioTrack은 송출자의 Opus 마이크를 받아 RTMP egress용 세션 audio pipe에
// 공급한다. 첫 번째 Opus 트랙만 사용하며, Opus가 아니거나 추가된 오디오 트랙은
// 무시하고 집계한다. 읽기 루프는 영상 경로의 ReadRTP 의미와 같이 EOF(트랙 또는
// PeerConnection 종료)나 세션 종료 시 끝난다. 오디오에는 PLI/keyframe RTCP를
// 보내지 않는다.
func (m *Manager) handleAudioTrack(ctx context.Context, s *Session, track *webrtc.TrackRemote) {
	codec := track.Codec()
	s.mu.Lock()
	pipe := s.audioPipe
	switch {
	case pipe == nil:
		// Audio egress를 끈 경우 기존의 무시·집계 동작을 유지한다.
		s.ignoredTracks++
		s.UpdatedAt = time.Now().UTC()
		s.mu.Unlock()
		return
	case !strings.EqualFold(codec.MimeType, webrtc.MimeTypeOpus):
		s.ignoredTracks++
		s.mu.Unlock()
		m.logger.Warn("ignoring non-Opus audio track", "session_id", s.ID, "codec", codec.MimeType)
		return
	case s.audioTrackID != "":
		s.ignoredTracks++
		s.mu.Unlock()
		m.logger.Info("ignoring additional audio track", "session_id", s.ID, "track_id", track.ID())
		return
	}
	s.audioTrackID = track.ID()
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	pipe.SetChannels(codec.Channels)
	m.logger.Info("received WebRTC audio track", "session_id", s.ID, "track_id", track.ID(),
		"codec", codec.MimeType, "clock_rate", codec.ClockRate, "channels", codec.Channels)

	go func() {
		for {
			packet, _, err := track.ReadRTP()
			if err != nil {
				if ctx.Err() == nil && !errors.Is(err, io.EOF) {
					m.logger.Error("audio RTP read failed", "session_id", s.ID, "error", err)
				}
				s.mu.Lock()
				if s.audioTrackID == track.ID() {
					s.audioTrackID = ""
				}
				s.mu.Unlock()
				return
			}
			pipe.WritePacket(packet)
		}
	}()
}

func (m *Manager) installHandlers(ctx context.Context, s *Session) {
	s.PC.OnICECandidate(func(candidate *webrtc.ICECandidate) {
		s.dispatchLocalICECandidate(candidate)
	})

	s.PC.OnTrack(func(track *webrtc.TrackRemote, receiver *webrtc.RTPReceiver) {
		// RTPReceiver.ReadRTCP는 Pion의 receiver-report interceptor를 실행한다.
		// interceptor는 들어온 Sender Report를 소비하고 LastSenderReport 값이 든
		// Receiver Report를 반환해 Pion load client가 RTCP RTT를 계산하게 한다.
		// 미디어 루프는 RTP를 따로 읽으므로 RTCP는 동시에 비운다.
		go drainReceiverRTCP(receiver)
		if track.Kind() == webrtc.RTPCodecTypeAudio {
			m.handleAudioTrack(ctx, s, track)
			return
		}
		if track.Kind() != webrtc.RTPCodecTypeVideo {
			s.mu.Lock()
			s.ignoredTracks++
			s.UpdatedAt = time.Now().UTC()
			s.mu.Unlock()
			return
		}
		codec := media.VideoCodec(track.Codec().MimeType)
		s.mu.RLock()
		expectedCodec := s.VideoCodec
		s.mu.RUnlock()
		if !codec.Valid() || codec != expectedCodec {
			s.mu.Lock()
			s.ignoredTracks++
			s.mu.Unlock()
			m.logger.Warn("ignoring video track outside negotiated codec", "session_id", s.ID, "codec", track.Codec().MimeType, "expected_codec", expectedCodec)
			return
		}
		m.startVideoPipeline(ctx, s, track, codec)
	})

	s.PC.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		m.logger.Info("PeerConnection state changed", "session_id", s.ID, "connection_state", state.String())
		s.mu.Lock()
		now := time.Now().UTC()
		s.UpdatedAt = now
		if state == webrtc.PeerConnectionStateConnected {
			if !s.offerReceivedAt.IsZero() {
				s.Timing.OfferToConnectedMS = millisecondsPtr(now.Sub(s.offerReceivedAt))
			}
			if !s.answerCreatedAt.IsZero() {
				s.Timing.AnswerToConnectedMS = millisecondsPtr(now.Sub(s.answerCreatedAt))
			}
			s.wasConnected = true
		}
		s.mu.Unlock()
		switch state {
		case webrtc.PeerConnectionStateConnected:
			m.connectedDuringRecovery(s)
		case webrtc.PeerConnectionStateDisconnected:
			m.scheduleDisconnectedRecovery(s)
		case webrtc.PeerConnectionStateFailed:
			m.metrics.IncConnectionFailures()
			s.mu.RLock()
			wasConnected := s.wasConnected
			s.mu.RUnlock()
			if wasConnected {
				m.beginRecovery(s, 0, "peer_connection_failed")
			} else {
				go func() { _ = m.Delete(s.ID, "peer_connection_failed") }()
			}
		}
		if state == webrtc.PeerConnectionStateClosed {
			// Session.close가 직접 닫은 경우에는 이미 정리 중이다. 외부에서 닫힌
			// 경우에만 세션 정리를 예약한다.
			s.mu.RLock()
			closed := s.closed
			s.mu.RUnlock()
			if !closed {
				go func() { _ = m.Delete(s.ID, "peer_connection_closed") }()
			}
		}
	})

	s.PC.OnICEConnectionStateChange(func(state webrtc.ICEConnectionState) {
		m.logger.Info("ICE connection state changed", "session_id", s.ID, "ice_connection_state", state.String())
		if state == webrtc.ICEConnectionStateConnected {
			// 끊김 원인을 경로(host/srflx/relay, udp/tcp)별로 가르려고 남긴다(#294).
			// 주소·포트는 사용자 식별 정보라 남기지 않는다. 망 전환 분석용으로
			// IP 버전과 키 해시만 남긴다(#304).
			if pair := selectedCandidatePair(s.PC); pair != nil {
				localVersion, _ := candidateNetwork(pair.Local.Address)
				remoteVersion, remoteNetwork := candidateNetwork(pair.Remote.Address)
				m.logger.Info("ICE selected candidate pair", "session_id", s.ID,
					"local_type", pair.Local.Typ.String(), "local_protocol", pair.Local.Protocol.String(),
					"local_ip_version", localVersion,
					"remote_type", pair.Remote.Typ.String(), "remote_protocol", pair.Remote.Protocol.String(),
					"remote_ip_version", remoteVersion, "remote_network", remoteNetwork)
			}
		}
		if state != webrtc.ICEConnectionStateCompleted {
			return
		}
		s.mu.Lock()
		now := time.Now().UTC()
		if !s.offerReceivedAt.IsZero() {
			s.Timing.OfferToICECompletedMS = millisecondsPtr(now.Sub(s.offerReceivedAt))
		}
		if !s.answerCreatedAt.IsZero() {
			s.Timing.AnswerToICECompletedMS = millisecondsPtr(now.Sub(s.answerCreatedAt))
		}
		s.mu.Unlock()
	})
}

// selectedCandidatePair는 PeerConnection이 미디어에 쓰는 후보 쌍을 돌려준다.
// 아직 선택된 쌍이 없으면 nil이다.
func selectedCandidatePair(pc *webrtc.PeerConnection) *webrtc.ICECandidatePair {
	for _, receiver := range pc.GetReceivers() {
		transport := receiver.Transport()
		if transport == nil {
			continue
		}
		if pair, err := transport.ICETransport().GetSelectedCandidatePair(); err == nil && pair != nil {
			return pair
		}
	}
	return nil
}

// startVideoPipeline은 영상 트랙의 처리 파이프라인(디코더·AI·미리보기 인코더)을
// 띄운다. 트랙 도착과 해상도 변경(#283)이 같은 경로를 쓴다. 이미 파이프라인이
// 있으면 그것을 멈추고 교체한다.
func (m *Manager) startVideoPipeline(ctx context.Context, s *Session, track *webrtc.TrackRemote, codec media.VideoCodec) {
	s.mu.Lock()
	if s.rawTrackID != "" && s.trackCancel != nil {
		// 교체 트랙(예: 카메라 전환)이면 기존 파이프라인을 중지하고 새 트랙을
		// 같은 출력 트랙으로 다시 감싼다. 무시하지 않고 Python의 실시간 영상
		// 트랙 교체 동작과 맞춘다.
		m.logger.Info("replacing video track", "session_id", s.ID, "previous_track_id", s.rawTrackID, "new_track_id", track.ID())
		s.trackCancel()
	}
	trackCtx, trackCancel := context.WithCancel(ctx)
	s.trackCancel = trackCancel
	s.rawTrackID = track.ID()
	if s.Output != nil {
		s.processedTrackID = s.Output.ID()
	}
	s.videoTrack = track
	pipelineDone := make(chan struct{})
	s.pipelineDone = pipelineDone
	pinLongEdge := s.pinLongEdge
	disableReturnVideo := s.Sender == nil
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()

	var aiStream media.AIStream
	var switchable *ai.SwitchableStream
	// releaseAI는 이 파이프라인의 AI 워커 배정을 돌려준다. 파이프라인이 끝나거나
	// 시작에 실패하면 반드시 불린다 — 그래야 다음 세션이 덜 붐비는 워커로 간다.
	// 워커를 옮긴 뒤에도 그때 워커의 배정을 돌려준다.
	releaseAI := func() {}
	aiTarget := ""
	if s.privacyMode == config.PrivacyModeReal {
		faceSwap := s.FaceAnonymization == FaceAnonymizationFaceSwap
		client, release := m.ai.Acquire(faceSwap)
		aiTarget = client.Address()
		m.metrics.IncAITargetSession(aiTarget)
		// AI 서버는 비어 있지 않은 세션 scope를 요구한다. 서버가 계산한 AI
		// client ID를 사용해 요청 metadata로 사용자별 reference-face bucket과
		// 스트림 식별자를 선택할 수 없게 한다.
		switchable = ai.NewSwitchableStream(trackCtx, client, release, s.AIClientID, faceSwap)
		aiStream = switchable
		releaseAI = switchable.Release
	}
	transcoder := media.NewFFmpegTranscoder(m.cfg.FFmpegPath, m.logger.With("session_id", s.ID), m.metrics, media.TranscoderOptions{
		Gate:               m.spawnGate,
		DisableReturnVideo: disableReturnVideo,
		EncoderThreads:     m.cfg.FFmpegEncoderThreads,
		WireFormat:         m.cfg.AIWireFormat,
		VideoCodec:         codec,
		PinLongEdge:        uint16(pinLongEdge),
	})
	processor, err := media.NewProcessor(s.privacyMode, m.cfg.PrivacyFixedDelay, aiStream, m.metrics, m.logger.With("session_id", s.ID), m.cfg.AIWireFormat, m.cfg.AIFailurePolicy, m.cfg.AITimeoutLatchThreshold)
	if err != nil {
		m.logger.Error("create video processor failed", "session_id", s.ID, "error", err)
		releaseAI()
		close(pipelineDone)
		return
	}
	s.mu.Lock()
	// 새 Processor를 세션에 공개하기 전에 현재 제어 상태를 먼저 적용한다.
	// 그렇지 않으면 토글 요청이 이 새 Processor를 갱신한 직후, 여기서 읽은
	// 오래된 상태가 다시 덮어쓰는 경합이 생길 수 있다.
	if s.aiInputPaused {
		processor.SuspendAIInput()
	}
	processor.SetAnonymizationEnabled(s.anonymizationEnabled)
	processor.SetScreenBlurEnabled(s.screenBlurEnabled)
	processor.SetEgressVideoSize(m.cfg.EgressVideoSize)
	processor.SetMosaicConfig(s.mosaicConfig)
	processor.SetMosaicTally(s.mosaic)
	s.processor = processor
	s.aiTarget = aiTarget
	s.aiStream = switchable
	// egress는 직접 들지 않고 세션의 슬롯을 통한다(#83): 트랙 교체로
	// 파이프라인이 재생성돼도, 방송 중 start/stop으로 egress가 갈려도
	// Enqueue 경로가 끊기지 않는다.
	egressFanout := s.egressFanout
	s.mu.Unlock()
	m.logger.Info("received WebRTC video track", "session_id", s.ID, "track_id", track.ID(), "codec", track.Codec().MimeType, "mode", s.privacyMode, "ai_target", aiTarget)
	// 넘겨받은 세션이면 클라이언트 영상이 다시 들어왔으니 송출을 다시 붙인다(#517).
	go m.resumeHandoffEgress(s)
	trackID := track.ID()
	// sample builder가 gap 복구를 포기하면 파이프라인은 keyframe을 요청한다.
	// decoder가 참조 프레임을 잃었으므로 송출자가 새 참조를 보낼 때까지 그
	// 이후 재인코딩 프레임마다 손상이 이어지기 때문이다. 파이프라인이 GOP
	// 중간에서 떠 decoder가 첫 keyframe을 기다릴 때도 요청한다(#493).
	requestKeyframe := func() {
		if err := s.PC.WriteRTCP([]rtcp.Packet{
			&rtcp.PictureLossIndication{MediaSSRC: uint32(track.SSRC())},
		}); err != nil {
			m.logger.Warn("keyframe request failed", "session_id", s.ID, "error", err)
		}
	}
	go func() {
		defer close(pipelineDone)
		defer releaseAI()
		m.pipelineStarted(s.ID)
		defer m.pipelineDone(s.ID)
		media.RunTrack(
			trackCtx,
			m.logger.With("session_id", s.ID),
			track,
			s.Output,
			processor,
			transcoder,
			egressFanout,
			m.metrics,
			s.privacyMode,
			m.cfg.FrameQueueSize,
			requestKeyframe,
			func() {
				s.lastMediaFrameNano.Store(time.Now().UnixNano())
				m.noteProcessedMediaFrame(s)
			},
		)
		s.mu.Lock()
		// 아직 활성 트랙일 때만 비운다. 이전 파이프라인을 비우는 사이 새
		// 교체 트랙이 활성화됐을 수 있다.
		if s.rawTrackID == trackID {
			s.rawTrackID = ""
			s.processedTrackID = ""
			s.UpdatedAt = time.Now().UTC()
		}
		// 새 파이프라인이 이미 자기 워커를 적었으면 건드리지 않는다.
		if s.pipelineDone == pipelineDone {
			s.aiTarget = ""
			s.aiStream = nil
		}
		s.mu.Unlock()
	}()
}

func (s *Session) Response() Response {
	s.mu.RLock()
	t := s.readTarget(s.Provider)
	defer s.mu.RUnlock()
	response := Response{
		AIProcessing:      s.AIProcessing,
		FaceAnonymization: s.FaceAnonymization,
		SessionID:         s.ID,
		Provider:          s.Provider,
		Status:            s.Status,
		CreatedAt:         s.CreatedAt,
		UpdatedAt:         s.UpdatedAt,
		Metadata:          copyMetadata(s.Metadata),
		Timing:            s.Timing,
		Stream:            s.Stream,
	}
	response.BroadcastResolution = s.BroadcastResolution
	response.ResolutionSwitch = s.resolutionSwitchSnapshotLocked()
	if s.upgradeOffer != nil {
		offer := *s.upgradeOffer
		response.UpgradeOffer = &offer
	}
	response.Notices = append([]Notice{}, s.notices...)
	if s.broadcastRemaining != nil {
		remaining := *s.broadcastRemaining
		response.BroadcastRemainingSeconds = &remaining
	}
	response.Peer.ConnectionState = s.PC.ConnectionState().String()
	response.Peer.ICEConnectionState = s.PC.ICEConnectionState().String()
	response.Peer.SignalingState = s.PC.SignalingState().String()
	response.Peer.RecoveryStatus = s.recovery.status
	response.Peer.ReconnectAttempts = s.recovery.attempts
	if s.recovery.deadline != nil {
		deadline := *s.recovery.deadline
		response.Peer.RecoveryDeadline = &deadline
	}
	if s.recovery.lastError != nil {
		lastError := *s.recovery.lastError
		response.Peer.LastConnectionError = &lastError
	}
	if s.rawTrackID != "" {
		response.Media.RawVideoTrack = &TrackState{ID: s.rawTrackID, Kind: "video", ReadyState: "live"}
	}
	if s.processedTrackID != "" {
		response.Media.ProcessedVideoTrack = &TrackState{ID: s.processedTrackID, Kind: "video", ReadyState: "live"}
	}
	response.Media.VideoSenderActive = s.Sender != nil
	response.Media.IgnoredTrackCount = s.ignoredTracks
	response.Media.UnsupportedTrackPolicy = "ignore_and_stop"
	if s.processor != nil {
		response.Media.AIFallbackActive = s.processor.FallbackActive()
	}
	response.Media.AnonymizationEnabled = s.anonymizationEnabled
	response.Media.ScreenBlurEnabled = s.screenBlurEnabled
	response.Media.MosaicConfig = s.mosaicConfig.Clone()
	if s.broadcast != nil {
		broadcast := s.broadcast.response()
		response.Broadcast = &broadcast
	}
	if s.chzzkBroadcast != nil {
		broadcast := s.chzzkBroadcast.response()
		response.ChzzkBroadcast = &broadcast
	}
	if t.egress != nil {
		response.Stream = streamStateFromEgress(t.egress.Status(), s.rawTrackID != "", t.stopReason)
	}
	response.Stream.BroadcastPhase = t.phase
	response.Targets = targetStatesLocked(s)
	return response
}

// TargetStream은 대상 하나의 송출 상태다. 대상을 생략하면 기본 대상이다.
// 개별 제어(pause·resume·stop)가 조작한 대상의 상태만 돌려줄 때 쓴다.
func (s *Session) TargetStream(providers ...string) StreamState {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return targetStreamLocked(s, s.readTarget(s.targetProvider(providers)))
}

// targetStreamLocked는 대상 스냅샷을 API 응답 계약으로 옮긴다. egress가 아직
// 없으면 idle이다. Session.mu를 읽기 잠금 이상으로 가진 호출자만 쓴다.
func targetStreamLocked(s *Session, t streamTarget) StreamState {
	stream := StreamState{Status: "idle", UpdatedAt: s.UpdatedAt}
	if t.egress != nil {
		stream = streamStateFromEgress(t.egress.Status(), s.rawTrackID != "", t.stopReason)
	}
	stream.BroadcastPhase = t.phase
	return stream
}

// targetStatesLocked는 대상별 송출 상태를 provider 정렬 순으로 모은다.
// Session.mu를 읽기 잠금 이상으로 가진 호출자만 쓴다.
func targetStatesLocked(s *Session) []TargetState {
	if len(s.targets) == 0 {
		return nil
	}
	providers := make([]string, 0, len(s.targets))
	for provider := range s.targets {
		providers = append(providers, provider)
	}
	sort.Strings(providers)
	states := make([]TargetState, 0, len(providers))
	for _, provider := range providers {
		state := TargetState{Provider: provider, Stream: targetStreamLocked(s, *s.targets[provider])}
		if broadcast := s.targets[provider].platformBroadcast; broadcast != nil && broadcast.AccountID != uuid.Nil {
			accountID := broadcast.AccountID
			state.AccountID = &accountID
			state.ChannelTitle = broadcast.ChannelTitle
		}
		if broadcast := s.targets[provider].platformBroadcast; broadcast != nil && provider == youtubeProvider {
			state.VideoID = broadcast.BroadcastID
		}
		states = append(states, state)
	}
	return states
}

// streamStateFromEgress는 egress 상태 스냅샷을 API 응답 계약(StreamState)으로
// 옮긴다.
func streamStateFromEgress(status media.EgressStatus, publisherActive bool, stopReason *string) StreamState {
	effectiveStopReason := stopReason
	if effectiveStopReason == nil && status.StopReason != nil {
		reason := string(*status.StopReason)
		effectiveStopReason = &reason
	}
	state := StreamState{
		Status:            string(status.Phase),
		StartedAt:         status.StartedAt,
		StoppedAt:         status.StoppedAt,
		UpdatedAt:         status.UpdatedAt,
		PublisherActive:   publisherActive,
		LastError:         status.LastError,
		StopReason:        effectiveStopReason,
		ReconnectAttempts: status.ReconnectAttempts,
		VideoWidth:        status.Width,
		VideoHeight:       status.Height,
		VideoFPS:          status.FPS,
		PausedAt:          status.PausedAt,
	}
	if status.TargetURL != "" {
		target := status.TargetURL
		state.TargetURL = &target
	}
	return state
}

func (s *Session) close(reason string, logger *slog.Logger) {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	s.Status = "closing"
	s.cancelRecoveryLocked()
	// 세션 ctx 취소로도 전파되지만, egress 종료가 세션 teardown의 일부임을
	// 명시하기 위해 상태를 먼저 stopped로 전이하고 전용 cancel을 직접 호출한다.
	// 이 순서로 WebRTC 종료·세션 삭제·로그아웃 모두 재구성 완료를 기다리지
	// 않고 같은 stop 전이와 RTMP 종료 경로를 사용한다.
	// 세션이 끝나면 대상이 몇 개든 전부 끝낸다(#232).
	for _, target := range s.targets {
		if target.cancel == nil {
			continue
		}
		target.egress.Stop()
		target.cancel()
	}
	s.egressFanout.RemoveAll()
	viewer := s.detachViewerLocked()
	s.cancel()
	s.mu.Unlock()
	viewer.close()
	if err := s.PC.Close(); err != nil {
		logger.Error("close PeerConnection failed", "session_id", s.ID, "reason", reason, "error", err)
	}
	s.mu.Lock()
	s.Status = "closed"
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()
	logMosaicSummary(logger, s.ID, s.mosaic)
	logger.Info("closed live session", "session_id", s.ID, "reason", reason)
}

// logMosaicSummary는 방송 1회의 얼굴·번호판 블러 누계를 남긴다(#412).
// Prometheus 카운터는 세션 구분이 없어 동시 방송이 섞이므로 방송 단위 분석은
// 이 로그로 한다. 프레임 수는 AI 처리에 성공한 프레임만 센다.
func logMosaicSummary(logger *slog.Logger, sessionID string, tally *media.MosaicTally) {
	if tally == nil {
		return
	}
	summary := tally.Summary()
	logger.Info("session mosaic summary",
		"session_id", sessionID,
		"frames_face_only", summary.FaceOnlyFrames,
		"frames_plate_only", summary.PlateOnlyFrames,
		"frames_both", summary.BothFrames,
		"frames_none", summary.NoneFrames,
		"face_objects", summary.FaceObjects,
		"number_plate_objects", summary.PlateObjects,
		"whitelisted_face_objects", summary.WhitelistedFaceObjects,
		"swapped_face_objects", summary.SwappedFaceObjects,
		"blur_fallback_face_objects", summary.BlurFallbackFaceObjects)
}

func buildICEServers(cfg config.Config) []webrtc.ICEServer {
	servers := make([]webrtc.ICEServer, 0, 2)
	if len(cfg.STUNURLs) > 0 {
		servers = append(servers, webrtc.ICEServer{URLs: cfg.STUNURLs})
	}
	if len(cfg.TURNURLs) > 0 {
		servers = append(servers, webrtc.ICEServer{URLs: cfg.TURNURLs, Username: cfg.TURNUsername, Credential: cfg.TURNCredential})
	}
	return servers
}

func copyMetadata(input map[string]string) map[string]string {
	result := make(map[string]string, len(input))
	for key, value := range input {
		result[key] = value
	}
	return result
}

func millisecondsPtr(duration time.Duration) *int64 {
	value := duration.Milliseconds()
	return &value
}
