package server

import (
	"bufio"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	_ "net/http/pprof"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"

	"inno-live-server/internal/ai"
	"inno-live-server/internal/analytics"
	"inno-live-server/internal/auth"
	"inno-live-server/internal/clientip"
	"inno-live-server/internal/config"
	"inno-live-server/internal/experiencequality"
	"inno-live-server/internal/media"
	"inno-live-server/internal/metrics"
	"inno-live-server/internal/origin"
	"inno-live-server/internal/session"
	"inno-live-server/internal/streaming"
)

const maxJSONBody = 1 << 20

// 방송 설정은 2MB 썸네일을 base64로 싣는다(약 1.34배 팽창) — 그 경로만
// 본문 한계를 따로 둔다.
const maxBroadcastBody = 4 << 20

// platformCleanupTimeout은 요청 컨텍스트가 끝난 뒤 하는 플랫폼 정리 호출의
// 한계다 — 요청이 취소·완료돼도 만들어둔 방송은 지워야 한다.
const platformCleanupTimeout = 10 * time.Second

type Server struct {
	vod               *vodRuntime
	cfg               config.Config
	logger            *slog.Logger
	metrics           *metrics.Registry
	sessions          *session.Manager
	ai                *ai.Pool
	references        *referenceStore
	referenceDecode   *decodeGate
	referenceClients  referenceClientLocks
	origins           origin.Config
	streaming         map[auth.StreamingProvider]streaming.Provider
	authenticateUser  func(context.Context, string) (uuid.UUID, error)
	requireUser       func(http.Handler) http.Handler
	plans             PlanStore
	admins            map[uuid.UUID]struct{}
	usageLedger       UsageLedger
	heartbeats        HeartbeatStore
	platformTimes     PlatformTimesRecorder
	guestQueue        *GuestQueue
	guestReference    *guestReferenceGate
	guestCleanup      sync.WaitGroup
	userOperationGate interface {
		BeginOperation(uuid.UUID) (func(), bool)
	}
	signalingClientResolver clientip.Resolver
	signalingConns          signalingConnLimiter
	ownBroadcasts           ownedBroadcasts
	quotaLogMu              sync.Mutex
	quotaLoggedLevel        int
	mux                     *http.ServeMux
	handler                 http.Handler
	platformEnds            platformEndChecks
	// referenceCheckRequests는 기준 얼굴 대조를 주기 밖에서 한 번 더 돌리라는 요청이다.
	// 버퍼 1칸이라 밀린 요청은 하나로 합쳐진다.
	referenceCheckRequests chan struct{}
}

func New(
	cfg config.Config,
	logger *slog.Logger,
	registry *metrics.Registry,
	sessions *session.Manager,
	aiPool *ai.Pool,
	origins origin.Config,
	requireUser func(http.Handler) http.Handler,
	streamingProviders map[auth.StreamingProvider]streaming.Provider,
	userAuthenticators ...func(context.Context, string) (uuid.UUID, error),
) *Server {
	if requireUser == nil {
		requireUser = func(next http.Handler) http.Handler { return next }
	}
	s := &Server{
		cfg:                     cfg,
		logger:                  logger,
		metrics:                 registry,
		sessions:                sessions,
		ai:                      aiPool,
		references:              newReferenceStore(cfg.ReferenceStorePath, cfg.AIMeImagePath != ""),
		referenceDecode:         newDecodeGate(cfg.ReferenceDecodeConcurrency),
		referenceCheckRequests:  make(chan struct{}, 1),
		origins:                 origins,
		streaming:               streamingProviders,
		guestReference:          newGuestReferenceGate(),
		signalingClientResolver: clientip.NewResolver(cfg.GuestQueueTrustedProxies),
		requireUser:             requireUser,
	}
	if len(userAuthenticators) > 0 {
		s.authenticateUser = userAuthenticators[0]
	}
	mux := http.NewServeMux()
	s.mux = mux
	s.configureVOD()
	mux.HandleFunc("GET /{$}", s.handleRoot)
	mux.HandleFunc("GET /health", s.handleHealth)
	mux.HandleFunc("GET /metrics", s.handleMetrics)
	mux.Handle("GET /webrtc/config", requireUser(http.HandlerFunc(s.handleWebRTCConfig)))
	mux.Handle("POST /sessions", requireUser(http.HandlerFunc(s.handleCreateSession)))
	// 세션 범위 경로는 모두 requireSessionOwner를 거쳐 소유권을 구조적으로 강제한다.
	// 목록 엔드포인트는 일부러 없앴다 — 활성 session_id를 전부 흘려 토큰 모델을
	// 무력화했다.
	mux.Handle("GET /sessions/{session_id}", requireUser(s.requireSessionOwner(s.handleGetSession)))
	mux.Handle("DELETE /sessions/{session_id}", requireUser(s.requireSessionOwner(s.handleDeleteSession)))
	mux.Handle("POST /sessions/{session_id}/stream/prepare", requireUser(s.requireSessionOwner(s.handlePrepareStream)))
	mux.Handle("POST /sessions/{session_id}/stream/golive", requireUser(s.requireSessionOwner(s.handleGoLive)))
	mux.Handle("POST /sessions/{session_id}/stream/pause", requireUser(s.requireSessionOwner(s.handlePauseStream)))
	mux.Handle("POST /sessions/{session_id}/stream/resume", requireUser(s.requireSessionOwner(s.handleResumeStream)))
	mux.Handle("POST /sessions/{session_id}/stream/stop", requireUser(s.requireSessionOwner(s.handleStopStream)))
	mux.Handle("PUT /sessions/{session_id}/broadcast", requireUser(s.requireSessionOwner(s.handlePutBroadcast)))
	mux.Handle("PATCH /sessions/{session_id}/broadcast/live", requireUser(s.requireSessionOwner(s.handlePatchLiveBroadcast)))
	mux.Handle("GET /sessions/{session_id}/broadcast/defaults", requireUser(s.requireSessionOwner(s.handleGetBroadcastDefaults)))
	mux.Handle("PUT /sessions/{session_id}/broadcast-resolution", requireUser(s.requireSessionOwner(s.handlePutBroadcastResolution)))
	mux.Handle("GET /auth/youtube/categories", requireUser(http.HandlerFunc(s.handleGetYouTubeCategories)))
	mux.Handle("PUT /sessions/{session_id}/broadcast-mode", requireUser(s.requireSessionOwner(s.handlePutBroadcastMode)))
	mux.Handle("DELETE /sessions/{session_id}/upgrade-offer", requireUser(s.requireSessionOwner(s.handleDeleteUpgradeOffer)))
	mux.Handle("POST /sessions/{session_id}/upgrade-offer/select", requireUser(s.requireSessionOwner(s.handleSelectUpgradeOption)))
	mux.Handle("PATCH /sessions/{session_id}/anonymization", requireUser(s.requireSessionOwner(s.handlePatchAnonymization)))
	mux.Handle("PATCH /sessions/{session_id}/screen-blur", requireUser(s.requireSessionOwner(s.handlePatchScreenBlur)))
	mux.Handle("PUT /sessions/{session_id}/mosaic-config", requireUser(s.requireSessionOwner(s.handlePutMosaicConfig)))
	mux.Handle("GET /reference-face", requireUser(s.withUserOperation(http.HandlerFunc(s.handleGetReferenceFace))))
	mux.Handle("POST /reference-face", requireUser(s.withUserOperation(http.HandlerFunc(s.handlePostReferenceFace))))
	mux.Handle("DELETE /reference-face", requireUser(s.withUserOperation(http.HandlerFunc(s.handleDeleteReferenceFace))))
	mux.Handle("DELETE /reference-face/{face_id}", requireUser(s.withUserOperation(http.HandlerFunc(s.handleDeleteReferenceFaceByID))))
	mux.Handle("POST /sessions/{session_id}/viewer-token", requireUser(s.requireSessionOwner(s.handleIssueViewerToken)))
	mux.Handle("DELETE /sessions/{session_id}/viewer", requireUser(s.requireSessionOwner(s.handleRevokeViewer)))
	mux.HandleFunc("POST /viewer/sessions/{session_id}/offer", s.handleViewerOffer)
	mux.HandleFunc("GET /signaling", s.handleSignaling)
	mux.Handle("/client/", s.clientHandler())
	// pprof는 힙·고루틴 덤프와 프로세스 argv를 그대로 노출하므로 기본값은 꺼짐이다.
	// 인증 래퍼를 씌우지 않고 등록 자체를 막는다 — 라우트가 없으면 404로 떨어진다.
	// 프로파일링이 필요할 때만 PPROF_ENABLED=true로 켠다.
	if cfg.PprofEnabled {
		mux.Handle("/debug/pprof/", http.DefaultServeMux)
	}
	// 세션이 어떤 이유로 끝나든(WebRTC 실패·유예 시간 초과·로그아웃·명시적
	// 삭제) 라이브까지 가지 못한 방송은 채널에 남으므로 여기서 치운다.
	// 세션 매니저 없이 조립되는 경로(일부 테스트)도 있어 nil을 확인한다.
	if sessions != nil {
		sessions.SetBroadcastCleanup(s.disposeBroadcast)
		sessions.SetBroadcastCleanupWithContext(s.disposeBroadcastWithContext)
	}
	// requestIDMiddleware가 corsMiddleware보다 바깥이어야 CORS 거절 응답에도
	// request_id가 실린다 — 그래야 사용자가 보여준 에러와 로그를 묶을 수 있다.
	s.handler = recoverMiddleware(logger, requestIDMiddleware(corsMiddleware(logger, origins, mux, cfg.GuestQueueEnabled)))
	return s
}

// SetGuestQueue는 Handler가 요청을 받기 전 서버 조립 단계에서 호출한다.
// integration test가 사용하는 기존 New 시그니처를 유지한다.
func (s *Server) SetGuestQueue(queue *GuestQueue) {
	if queue == nil || s.mux == nil {
		return
	}
	s.guestQueue = queue
	s.mux.HandleFunc("POST /guest-queue", s.handleGuestQueueCreate)
	s.mux.HandleFunc("GET /guest-queue/{ticket_id}", s.handleGuestQueueStatus)
	s.mux.HandleFunc("POST /guest-queue/{ticket_id}/heartbeat", s.handleGuestQueueHeartbeat)
	s.mux.HandleFunc("DELETE /guest-queue/{ticket_id}", s.handleGuestQueueCancel)
	s.mux.HandleFunc("GET /guest-queue/{ticket_id}/events", s.handleGuestQueueEvents)
	s.mux.HandleFunc("POST /guest-sessions", s.handleGuestSessionCreate)
	s.mux.HandleFunc("GET /guest/sessions/{session_id}", s.handleGuestGetSession)
	s.mux.HandleFunc("DELETE /guest/sessions/{session_id}", s.handleGuestDeleteSession)
	s.mux.HandleFunc("PATCH /guest/sessions/{session_id}/anonymization", s.handleGuestPatchAnonymization)
	s.mux.HandleFunc("PATCH /guest/sessions/{session_id}/screen-blur", s.handleGuestPatchScreenBlur)
	s.mux.HandleFunc("PUT /guest/sessions/{session_id}/mosaic-config", s.handleGuestPutMosaicConfig)
	s.mux.HandleFunc("GET /guest/sessions/{session_id}/reference-face", s.handleGuestGetReferenceFace)
	s.mux.HandleFunc("POST /guest/sessions/{session_id}/reference-face", s.handleGuestPostReferenceFace)
	s.mux.HandleFunc("DELETE /guest/sessions/{session_id}/reference-face", s.handleGuestDeleteReferenceFace)
	if s.sessions != nil {
		s.sessions.SetSessionCleanup(func(live *session.Session) {
			go func() {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := queue.SessionClosed(ctx); err != nil {
					s.logger.Warn("wake guest queue after session close failed", "error", err)
				}
			}()
			if live.GuestID == "" {
				return
			}
			go func(guestID, sessionID string) {
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				if err := queue.GuestSessionClosed(ctx, guestID, sessionID); err != nil {
					s.logger.Warn("clear guest queue session index failed", "session_id", sessionID, "error", err)
				}
			}(live.GuestID, live.ID)
			releaseClosing := s.guestReference.Close(live.ID)
			s.guestCleanup.Add(1)
			go func(sessionID, clientID string) {
				defer s.guestCleanup.Done()
				defer releaseClosing()
				unlock, _ := s.guestReference.Lock(sessionID)
				defer unlock()
				s.references.deleteClient(clientID)
				if s.ai != nil {
					ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
					defer cancel()
					if err := s.ai.ClearWhitelist(ctx, clientID); err != nil {
						s.logger.Warn("clear guest whitelist failed", "client_id", clientID, "error", err)
					}
				}
			}(live.ID, live.AIClientID)
		})
	}
}

// WaitGuestCleanup은 graceful shutdown 중 AI client pool을 닫기 전에 terminal
// guest 얼굴 정리가 끝날 때까지 기다린다. 세션별 작업에는 자체 10초 제한이 있고,
// 전달받은 context는 shutdown 대기 시간만 제한한다.
func (s *Server) WaitGuestCleanup(ctx context.Context) error {
	if err := s.stopVOD(ctx); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		s.guestCleanup.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Server) Handler() http.Handler { return s.handler }

// SetUserOperationGate는 사용자 범위 HTTP 작업을 계정 탈퇴와 직렬화한다. 인증
// 서비스를 조립한 뒤 기동 단계에서 부른다.
func (s *Server) SetUserOperationGate(gate interface {
	BeginOperation(uuid.UUID) (func(), bool)
}) {
	if s == nil {
		return
	}
	s.userOperationGate = gate
	if s.sessions != nil {
		s.sessions.SetUserOperationGate(gate)
	}
}

func (s *Server) withUserOperation(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodOptions || s.userOperationGate == nil {
			next.ServeHTTP(w, r)
			return
		}
		userID, authenticated := auth.UserIDFromContext(r.Context())
		if !authenticated {
			next.ServeHTTP(w, r)
			return
		}
		release, admitted := s.userOperationGate.BeginOperation(userID)
		if !admitted {
			writeError(w, apiError{Status: http.StatusConflict, Code: "withdrawal_in_progress", Message: "Account deletion is already in progress. Retry shortly."})
			return
		}
		defer release()
		next.ServeHTTP(w, r)
	})
}

// withCancellableUserOperation은 withUserOperation과 같지만, 계정 탈퇴가 시작되면
// 요청 컨텍스트를 끊는다. 수십 분 걸리는 VOD 업로드·다운로드가 탈퇴를 붙잡아
// 탈퇴 요청이 타임아웃되지 않게 한다(V-12).
func (s *Server) withCancellableUserOperation(next http.Handler) http.Handler {
	type cancellableGate interface {
		BeginCancellableOperation(context.Context, uuid.UUID) (context.Context, func(), bool)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gate, cancellable := s.userOperationGate.(cancellableGate)
		if !cancellable || r.Method == http.MethodOptions {
			s.withUserOperation(next).ServeHTTP(w, r)
			return
		}
		userID, authenticated := auth.UserIDFromContext(r.Context())
		if !authenticated {
			next.ServeHTTP(w, r)
			return
		}
		ctx, release, admitted := gate.BeginCancellableOperation(r.Context(), userID)
		if !admitted {
			writeError(w, apiError{Status: http.StatusConflict, Code: "withdrawal_in_progress", Message: "Account deletion is already in progress. Retry shortly."})
			return
		}
		defer release()
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

// ClearUserReferenceData는 인증된 사용자의 워커 화이트리스트와 저장된 얼굴
// 메타데이터를 지운다. 워커 정리를 먼저 해, 메모리 임베딩이 살아 있는데 성공으로
// 알리는 일이 없게 한다.
func (s *Server) ClearUserReferenceData(ctx context.Context, userID uuid.UUID) error {
	clientID := session.AIClientIDForUser(userID)
	unlock := s.referenceClients.Lock(clientID)
	defer unlock()
	if s.ai != nil {
		if err := s.ai.ClearWhitelist(ctx, clientID); err != nil {
			return fmt.Errorf("clear AI whitelist: %w", err)
		}
	}
	if err := s.references.deleteClient(clientID); err != nil {
		return fmt.Errorf("delete reference metadata: %w", err)
	}
	return nil
}

func (s *Server) handleRoot(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"service": "inno-live-server", "status": "running"})
}

func (s *Server) handleHealth(w http.ResponseWriter, _ *http.Request) {
	runtimes := make([]map[string]any, 0, 1)
	if s.ai != nil {
		for _, client := range s.ai.Clients() {
			runtimes = append(runtimes, map[string]any{
				"kind":    "external_grpc",
				"address": client.Address(),
				"mode":    s.cfg.PrivacyMode,
				"state":   client.State(),
				"ready":   client.Ready(),
			})
		}
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"service":     "inno-live-server",
		"status":      "ready",
		"ai_runtimes": runtimes,
	})
}

func (s *Server) handleMetrics(w http.ResponseWriter, _ *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	s.metrics.WritePrometheus(w)
}

func (s *Server) handleWebRTCConfig(w http.ResponseWriter, _ *http.Request) {
	type iceServer struct {
		URLs       []string `json:"urls"`
		Username   string   `json:"username,omitempty"`
		Credential any      `json:"credential,omitempty"`
	}
	items := make([]iceServer, 0)
	for _, server := range s.sessions.ICEServers() {
		items = append(items, iceServer{URLs: server.URLs, Username: server.Username, Credential: server.Credential})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"iceServers": items,
		"recovery":   s.sessions.WebRTCRecoveryPolicy(),
		"features":   map[string]bool{"send_only_video": true},
	})
}

func (s *Server) handleCreateSession(w http.ResponseWriter, r *http.Request) {
	request := struct {
		AIProcessing string            `json:"ai_processing"`
		Metadata     map[string]string `json:"metadata"`
		Provider     string            `json:"provider"`
		// 송출 해상도(720p·fhd)는 세션 생성에서만 받는다 — 디코더가 트랙
		// 도착 즉시 이 해상도로 뜨므로 prepare에서는 늦다(#271).
		BroadcastResolution string `json:"broadcast_resolution"`
		// 얼굴 가림 방식(blur·face_swap)도 세션 생성에서만 받는다 — AI 스트림
		// 수명 동안 고정이다.
		FaceAnonymization string `json:"face_anonymization"`
	}{Metadata: map[string]string{}}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil {
		writeError(w, badRequest("Invalid session request.", map[string]any{"error": err.Error()}))
		return
	}
	// provider를 보내지 않는 기존 클라이언트는 종전대로 유튜브 세션을 만든다.
	providerName := auth.StreamingProvider(strings.TrimSpace(request.Provider))
	if providerName == "" {
		providerName = auth.StreamingProviderYouTube
	}
	// 여기서는 식별자 자체만 본다. 그 플랫폼 송출이 이 배포에 조립돼 있는지는
	// prepare가 501로 답하는 종전 계약을 유지한다 — 자격증명 없는 배포에서
	// 세션 생성까지 막으면 회귀다.
	if !providerName.Valid() {
		writeError(w, badRequest("Unknown streaming provider.", map[string]any{"provider": request.Provider}))
		return
	}
	// 메타데이터 선택은 이전 서버와 협상해야 하는 클라이언트에서도 동작한다.
	if request.AIProcessing == "" {
		request.AIProcessing = request.Metadata["ai_processing"]
	}
	userID, _ := auth.UserIDFromContext(r.Context())
	// 얼굴 합성은 개발 중인 기능이라 관리자(ADMIN_USER_IDS)에게만 연다.
	if strings.TrimSpace(request.FaceAnonymization) == session.FaceAnonymizationFaceSwap {
		if _, ok := s.adminUser(r); !ok {
			writeError(w, apiError{
				Status:  http.StatusForbidden,
				Code:    "face_swap_not_allowed",
				Message: "Face swap is only available to administrators.",
			})
			return
		}
	}
	// FHD를 허용하지 않는 플랜은 세션을 만들기 전에 거절한다(#273) — 해상도는
	// 여기서만 고르므로 prepare까지 가서 알리면 늦다.
	if strings.TrimSpace(request.BroadcastResolution) == session.ResolutionFHD && s.plans != nil && userID != uuid.Nil {
		owner, err := s.plans.UserPlan(r.Context(), userID)
		if err != nil {
			s.logger.Error("read user plan failed", "user_id", userID, "error", err)
			writeError(w, internalError())
			return
		}
		if gate := planGateError(owner, strings.TrimSpace(request.AIProcessing) == session.AIProcessingOnDevice, true, 1); gate != nil {
			s.logger.Info("session creation rejected by plan", "user_id", userID, "code", gate.Code, "details", gate.Details)
			writeError(w, *gate)
			return
		}
	}
	liveSession, ownerToken, err := s.sessions.CreateForUserWithFaceAnonymization(userID, string(providerName), request.AIProcessing, strings.TrimSpace(request.BroadcastResolution), strings.TrimSpace(request.FaceAnonymization), request.Metadata)
	if errors.Is(err, session.ErrInvalidResolution) {
		writeError(w, badRequest("broadcast_resolution must be 720p or fhd.", map[string]any{"field": "broadcast_resolution"}))
		return
	}
	if errors.Is(err, session.ErrInvalidAIProcessing) {
		writeError(w, badRequest("ai_processing must be server or on_device.", map[string]any{"field": "ai_processing"}))
		return
	}
	if errors.Is(err, session.ErrInvalidFaceAnonymization) {
		writeError(w, badRequest("face_anonymization must be blur, or face_swap for server processing.", map[string]any{"field": "face_anonymization"}))
		return
	}
	if errors.Is(err, session.ErrFaceSwapUnavailable) {
		writeError(w, apiError{
			Status:  http.StatusServiceUnavailable,
			Code:    "face_swap_unavailable",
			Message: "Face swap is not available on this server.",
		})
		return
	}
	if errors.Is(err, session.ErrFaceSwapWorkerUnavailable) {
		s.logger.Warn("face swap session rejected: no face swap AI worker is ready", "user_id", userID)
		writeError(w, apiError{
			Status:  http.StatusServiceUnavailable,
			Code:    "face_swap_unavailable",
			Message: "No face swap worker is ready. Try again later.",
		})
		return
	}
	if errors.Is(err, session.ErrCapacityExceeded) {
		active, limit := s.sessions.Capacity()
		s.logger.Info("session rejected at capacity", "active_sessions", active, "max_sessions", limit)
		writeError(w, apiError{
			Status:  http.StatusServiceUnavailable,
			Code:    "capacity_exceeded",
			Message: "The server has reached its maximum number of concurrent sessions.",
			Details: map[string]any{"active_sessions": active, "max_sessions": limit},
		})
		return
	}
	if errors.Is(err, session.ErrUserSessionExists) {
		s.logger.Info("session rejected: user already has an active session", "user_id", userID)
		writeError(w, apiError{
			Status:  http.StatusConflict,
			Code:    "session_already_exists",
			Message: "This account already has an active session.",
		})
		return
	}
	if errors.Is(err, session.ErrUserSignedOut) {
		s.logger.Info("session creation aborted: owner signed out", "user_id", userID)
		writeError(w, apiError{
			Status:  http.StatusUnauthorized,
			Code:    "unauthorized",
			Message: "The account was signed out while the session was being created.",
		})
		return
	}
	if errors.Is(err, session.ErrUserWithdrawalInProgress) {
		writeError(w, apiError{Status: http.StatusConflict, Code: "withdrawal_in_progress", Message: "Account deletion is already in progress. Retry shortly."})
		return
	}
	if err != nil {
		s.logger.Error("create session failed", "error", err)
		writeError(w, internalError())
		return
	}
	// 첫 응답부터 남은 시간을 싣는다(#394) — 한도 점검 주기를 기다리면 null이 나간다.
	s.fillIdleBroadcastRemaining(r.Context(), liveSession, time.Now())
	// owner_token은 여기서 정확히 한 번만 돌려주고 다시 노출하지 않는다.
	writeJSON(w, http.StatusCreated, struct {
		session.Response
		OwnerToken string `json:"owner_token"`
	}{Response: liveSession.Response(), OwnerToken: ownerToken})
}

func (s *Server) handleGetSession(w http.ResponseWriter, _ *http.Request, liveSession *session.Session) {
	writeJSON(w, http.StatusOK, liveSession.Response())
}

// 준비된 방송 정리는 세션 삭제 훅(SetBroadcastCleanup)이 맡는다 — 명시적
// 삭제뿐 아니라 WebRTC 실패·유예 시간 초과·로그아웃도 같은 경로로 모인다.
func (s *Server) handleDeleteSession(w http.ResponseWriter, _ *http.Request, liveSession *session.Session) {
	if err := s.sessions.Delete(liveSession.ID, "delete_session"); err != nil {
		writeSessionError(w, err, liveSession.ID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handlePrepareStream은 송출 준비다(#142): 요청 사용자의 연결된 플랫폼 계정으로
// 방송을 만들고(시청자에게 노출되지 않는 상태) egress를 붙인다. 시청자에게
// 공개되는 전환은 golive가 따로 한다.
//
// 준비 옵션은 저장된 방송 설정(PUT /sessions/{id}/broadcast)이 단일 출처다 —
// 요청 바디로 덮어쓰는 경로를 두면 설정 화면과 실제 방송이 어긋난다.
// platformChangeTimeout은 플랫폼 방송을 만들거나 바꾸는 왕복의 상한이다. 호출
// 하나는 15초에 끊기고, 준비는 생성·스트림·바인드 등 여러 호출로 이뤄진다.
const platformChangeTimeout = 2 * time.Minute

// platformChangeContext는 플랫폼 상태를 바꾸는 왕복에 쓴다. 클라이언트가 중간에
// 끊어도 왕복을 끝까지 마쳐, 만들다 만 방송이 플랫폼에 고아로 남지 않게 한다(P1-10).
// 요청에 실린 값(송출 연결 등)은 그대로 물려받는다.
func platformChangeContext(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), platformChangeTimeout)
}

func (s *Server) handlePrepareStream(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	request := struct {
		Provider string `json:"provider"`
		// AllowConcurrent는 YouTube 외 플랫폼의 동시 방송 확인값이다.
		// 기존 YouTube 클라이언트의 요청도 계속 허용한다.
		AllowConcurrent bool `json:"allow_concurrent"`
		// AccountID는 송출할 유튜브 채널의 연결 ID다(#390). 연결이 하나면 생략한다.
		AccountID string `json:"account_id"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil {
		writeError(w, badRequest("Invalid stream prepare request.", map[string]any{"error": err.Error()}))
		return
	}
	requestedAccount, invalid := parseAccountID(request.AccountID)
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	// 요청의 provider는 이 호출이 준비할 대상이다(#233). 생략하면 세션이
	// 생성 시 받은 기본 대상이다(#227). 동시 송출은 대상마다 이 엔드포인트를
	// 한 번씩 불러 대상을 쌓는 것으로 표현한다 — 단독 송출은 한 번만 부르는
	// 경우로 그대로 성립한다.
	providerName := auth.StreamingProvider(strings.TrimSpace(request.Provider))
	if providerName == "" {
		providerName = auth.StreamingProvider(liveSession.Provider)
	}
	platformCtx, cancel := platformChangeContext(r.Context())
	defer cancel()
	// 송출 채널을 먼저 확정한다. 이후 확인·준비는 모두 이 채널로 간다.
	ctx, failure := s.streamingAccountContext(platformCtx, liveSession.UserID, providerName, requestedAccount)
	if failure != nil {
		writeError(w, *failure)
		return
	}
	if providerName != auth.StreamingProviderYouTube && !request.AllowConcurrent {
		if conflict := s.channelAlreadyLive(ctx, liveSession, providerName); conflict != nil {
			writeError(w, *conflict)
			return
		}
	}
	warnings, failure := s.prepareTarget(ctx, liveSession, providerName)
	if failure != nil {
		writeError(w, *failure)
		return
	}
	if providerName == auth.StreamingProviderYouTube && s.youtubeQuotaLow() {
		warnings = append(warnings, youtubeQuotaLowWarning())
	}
	// 카테고리·썸네일 반영 실패는 방송을 막지 않고 경고로만 알린다.
	writeJSON(w, http.StatusOK, struct {
		session.Response
		Warnings  []streaming.Warning `json:"warnings,omitempty"`
		IngestURL string              `json:"ingest_url,omitempty"`
	}{Response: liveSession.Response(), Warnings: warnings, IngestURL: directIngestURL(liveSession, providerName, false)})
}

// channelAlreadyLive는 YouTube 외 플랫폼의 기존 라이브 방송을 확인한다.
// 확인에 실패하면 방송을 막지 않는다.
func (s *Server) channelAlreadyLive(ctx context.Context, liveSession *session.Session, providerName auth.StreamingProvider) *apiError {
	checker, ok := s.streaming[providerName].(streaming.ActiveBroadcastChecker)
	if !ok {
		return nil
	}
	ids, err := checker.ActiveBroadcasts(ctx, liveSession.UserID)
	if errors.Is(err, auth.ErrStreamingAccountSelectionRequired) {
		// 채널을 고르지 않은 요청이다 — 준비가 youtube_channel_required로 답한다.
		return nil
	}
	if err != nil {
		s.logger.Warn("active broadcast check failed", "session_id", liveSession.ID, "provider", providerName, "error", err)
		return nil
	}
	// InnoLive가 만든 방송은 뺀다 — 방금 끝낸 방송은 autoStop이 닫기까지 1분가량
	// active로 남는다.
	active := 0
	for _, id := range ids {
		if !s.ownBroadcasts.contains(id) {
			active++
		}
	}
	if active == 0 {
		return nil
	}
	s.logger.Info("stream prepare needs concurrent confirmation", "session_id", liveSession.ID, "provider", providerName, "active_broadcasts", active)
	return &apiError{Status: http.StatusConflict, Code: "channel_already_live",
		Message: "The channel already has a live broadcast. Confirm to start another one.",
		Details: map[string]any{"provider": providerName, "active_broadcasts": active}}
}

// prepareTarget은 대상 하나의 방송을 준비한다. 성공하면 플랫폼 경고를, 실패하면
// 그 대상의 사유를 돌려준다. 방송 준비 요청과 방송 중 해상도 전환(#283)이 같은
// 경로를 쓴다.
func (s *Server) prepareTarget(ctx context.Context, liveSession *session.Session, providerName auth.StreamingProvider) ([]streaming.Warning, *apiError) {
	provider := s.streaming[providerName]
	if provider == nil {
		// 플랫폼 송출이 조립되지 않은 배포(자격증명 미설정·벤치)에서는 종전
		// 계약(501)을 유지한다.
		return nil, &apiError{Status: http.StatusNotImplemented, Code: "not_supported", Message: "Streaming to this platform is not configured on the server.", Details: map[string]any{"provider": providerName}}
	}
	// 플랫폼을 부르기 전에 준비 구간을 선점한다. 방송을 만든 뒤 거절하면
	// 채널에 빈 방송이 남고, 선점하지 않으면 플랫폼 왕복 중에 들어온
	// PUT /broadcast가 통과해 저장값과 실제 방송이 갈린다.
	// 한 유튜브 채널은 동시에 한 InnoLive 계정만 송출한다(#406). 채널 선점은 준비
	// 선점과 같은 잠금에서 판정해, 두 계정이 동시에 준비해도 하나만 통과한다.
	channel, failure := s.broadcastChannel(ctx, liveSession.UserID, providerName)
	if failure != nil {
		return nil, failure
	}
	_, busyTargets, err := s.sessions.BeginBroadcastPrepareOnChannel(liveSession.ID, channel, string(providerName))
	if errors.Is(err, session.ErrChannelInUseByOtherAccount) {
		s.logger.Info("stream prepare rejected: channel in use by another account", "session_id", liveSession.ID, "provider", providerName)
		return nil, channelInUseError(providerName)
	}
	if err != nil {
		return nil, broadcastBeginError(err, liveSession.ID)
	}
	// 플랜 게이팅(#273)은 선점 뒤·플랫폼 호출 전에 한다. 선점 뒤라야 같은 대상
	// 재요청이 기존 409를 받고, 동시에 들어온 두 대상이 서로를 센다(선점 전에
	// 판정하면 둘 다 "다른 대상 0"으로 통과한다). 플랫폼 호출 전이라 거절돼도
	// 채널에 빈 방송이 남지 않는다. 대상 수는 선점한 이 대상을 포함하고, 선점과
	// 같은 잠금에서 센 값이라 동시 요청 중 먼저 선점한 쪽만 통과한다(#308).
	if gate := planGateError(liveSession.Plan, liveSession.AIProcessing == session.AIProcessingOnDevice, liveSession.Resolution() == session.ResolutionFHD, busyTargets); gate != nil {
		s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
		s.logger.Info("stream prepare rejected by plan", "session_id", liveSession.ID, "provider", providerName, "code", gate.Code, "details", gate.Details)
		return nil, gate
	}
	// 한도에 닿으면 다음 방송을 막는다(#275): 이 세션의 1회 최대, 이번 달 방송 시간.
	// 진행 중 방송은 끊지 않지만 대상 추가는 새 송출이라 여기서 함께 막힌다.
	exhausted, err := s.broadcastLimitError(ctx, liveSession.Plan, liveSession.UserID, liveSession.ID, liveSession.CreatedAt)
	if err == nil && exhausted == nil {
		exhausted, err = s.monthlyLimitError(ctx, liveSession.Plan, liveSession.AIProcessing == session.AIProcessingOnDevice, liveSession.UserID)
	}
	if err != nil || exhausted != nil {
		s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
		if err != nil {
			s.logger.Error("read monthly usage failed", "session_id", liveSession.ID, "error", err)
			internal := internalError()
			return nil, &internal
		}
		s.logger.Info("stream prepare rejected by broadcast limit", "session_id", liveSession.ID, "provider", providerName, "code", exhausted.Code, "details", exhausted.Details)
		return nil, exhausted
	}
	// 설정은 선점 이후에 읽는다 — 이 시점부터 저장값은 바뀌지 않는다.
	// 방송 설정 모델이 플랫폼별이므로(#229) 읽는 곳도 갈린다.
	var options streaming.PrepareOptions
	if providerName == auth.StreamingProviderChzzk {
		// 치지직 설정은 채널 전역값이라 송출이 받아들여진 뒤에 적용한다(#361) —
		// 준비에서는 스트림 키만 받는다.
		options = streaming.PrepareOptions{}
	} else {
		options = prepareOptionsFrom(liveSession.BroadcastSettings(), liveSession.FaceAnonymization)
		// 시청자층 신고는 플랫폼이 법적으로 요구하는 사용자 선택 항목이라
		// 서버가 기본값으로 대신 신고하지 않는다. 치지직에는 없는 개념이라
		// 이 검사는 유튜브 분기 안에 둔다.
		//
		// 이 검사를 프로바이더로 내리지 않은 이유: 현행 계약은 "잘못된 설정은
		// 플랫폼에 닿지 않는다"이고(TestPrepareStreamMadeForKidsComesFromStoredSettings가
		// prepare 호출 0을 단언한다), Prepare 안으로 옮기면 플랫폼 호출이 곧
		// 검증이 되어 그 계약이 깨진다.
		if options.MadeForKids == nil {
			s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
			invalid := badRequest("made_for_kids must be specified in the broadcast settings.", map[string]any{"field": "made_for_kids"})
			return nil, &invalid
		}
	}
	prepared, err := provider.Prepare(ctx, liveSession.UserID, options)
	if err == nil && prepared.BroadcastID != "" {
		s.ownBroadcasts.add(prepared.BroadcastID)
	}
	preparedRecord := session.PlatformBroadcast{
		Provider:     string(prepared.Provider),
		BroadcastID:  prepared.BroadcastID,
		StreamID:     prepared.StreamID,
		AccountID:    prepared.AccountID,
		ChannelTitle: prepared.ChannelTitle,
	}
	if err != nil {
		s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
		return nil, s.prepareError(ctx, err, liveSession.ID, providerName)
	}
	if egressAttachesAtGoLive(providerName) || liveSession.AIProcessing == session.AIProcessingOnDevice {
		// 치지직은 RTMP 연결이 곧 공개 방송이다(D1). 준비 단계에서 egress를
		// 붙이면 "방송 준비"가 곧 라이브가 되므로 ingest URL만 들고 있다가
		// 라이브 전환에서 붙인다. 온디바이스 세션은 앱이 직접 송출하므로(#438)
		// egress를 붙이지 않고 ingest URL을 앱에 넘긴다.
		preparedRecord.IngestURL = prepared.IngestURL
	} else if _, err := s.sessions.StartStream(liveSession.ID, prepared.IngestURL, streamOptionsFor(providerName)); err != nil {
		// egress를 못 붙이면 방금 만든 방송은 쓸 데가 없으므로 되돌린다.
		s.discardPreparedBroadcast(liveSession, preparedRecord)
		s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
		return nil, startStreamError(err, liveSession.ID)
	}
	if _, err := s.sessions.MarkBroadcastPrepared(liveSession.ID, preparedRecord, string(providerName)); err != nil {
		// 세션이 방금 닫힌 경우 등 — 기록하지 못한 방송은 남겨두지 않는다.
		s.discardPreparedBroadcast(liveSession, preparedRecord)
		s.sessions.ResetBroadcastPreparation(liveSession.ID, string(providerName))
		s.logger.Error("record prepared broadcast failed", "session_id", liveSession.ID, "error", err)
		return nil, sessionError(err, liveSession.ID)
	}
	return prepared.Warnings, nil
}

// handleGoLive는 준비된 방송을 시청자에게 공개되는 라이브로 전환한다.
// 전환 요청은 플랫폼에 나가고 나면 취소할 수 없으므로, 그 사이에 들어온
// 중지가 이기도록 정한다(PR #146 리뷰) — 중지가 요청됐으면 전환 결과를 받은
// 이 핸들러가 방송을 즉시 종료시키고 요청은 409로 끝낸다.
func (s *Server) handleGoLive(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	// 준비된 대상을 모두 발사한다(#233). 대상이 하나뿐이면 종전과 같은
	// 한 번의 전환이다. 준비된 대상이 없으면 기본 대상으로 시도해 종전과
	// 같은 오류(409 broadcast_not_prepared)를 그대로 낸다.
	providers := liveSession.PreparedTargets()
	if len(providers) == 0 {
		providers = []string{liveSession.Provider}
	}
	failures := make([]goLiveFailure, 0, len(providers))
	var firstFailure *apiError
	platformCtx, cancel := platformChangeContext(r.Context())
	defer cancel()
	for _, name := range providers {
		providerName := auth.StreamingProvider(name)
		failure := s.goLiveTarget(platformCtx, liveSession, providerName)
		if failure == nil {
			continue
		}
		failures = append(failures, goLiveFailure{Provider: name, Code: failure.Code, Message: failure.Message})
		if firstFailure == nil {
			firstFailure = failure
		}
	}
	// 한쪽이 실패해도 나머지는 그대로 간다(사용자 결정). 전부 실패한
	// 경우에만 요청 자체가 실패다 — 대상이 하나면 종전 동작과 같다.
	if len(failures) == len(providers) {
		writeError(w, *firstFailure)
		return
	}
	// 실제로 라이브가 된 대상 수로 남은 시간을 곧바로 맞춘다(#394) — 다음 한도
	// 점검까지 방송 전 1배 값이 보이지 않게 한다.
	targets, _ := liveSession.BroadcastActivity()
	if direct := liveSession.DirectLiveTargets(); len(direct) > 0 {
		targets = direct
	}
	if len(targets) > 0 {
		s.refreshBroadcastRemaining(r.Context(), liveSession, time.Now(), len(targets))
	}
	response := liveSession.Response()
	var ingest []directIngest
	for _, name := range providers {
		if url := directIngestURL(liveSession, auth.StreamingProvider(name), true); url != "" {
			ingest = append(ingest, directIngest{Provider: name, IngestURL: url})
		}
	}
	writeJSON(w, http.StatusOK, struct {
		session.StreamState
		Targets []session.TargetState `json:"targets,omitempty"`
		Failed  []goLiveFailure       `json:"failed_targets,omitempty"`
		Ingest  []directIngest        `json:"direct_ingest,omitempty"`
	}{StreamState: response.Stream, Targets: response.Targets, Failed: failures, Ingest: ingest})
}

// directIngest는 온디바이스 세션의 앱이 직접 송출할 대상 주소다(#438).
type directIngest struct {
	Provider  string `json:"provider"`
	IngestURL string `json:"ingest_url"`
}

// directIngestURL은 온디바이스 세션의 앱이 직접 송출할 ingest URL이다(#438).
// 스트림 키가 들어 있으므로 세션 소유자 응답에만 싣고 로그에 남기지 않는다.
// 유튜브는 준비 응답(라이브 전환 전에 송출이 도착해야 한다), 치지직은 연결이
// 곧 공개 방송이므로(D1) 라이브 전환 응답에서만 넘긴다.
func directIngestURL(liveSession *session.Session, provider auth.StreamingProvider, atGoLive bool) string {
	if liveSession.AIProcessing != session.AIProcessingOnDevice || egressAttachesAtGoLive(provider) != atGoLive {
		return ""
	}
	broadcast, phase := liveSession.PlatformBroadcast(string(provider))
	want := session.BroadcastPhasePrepared
	if atGoLive {
		want = session.BroadcastPhaseLive
	}
	if phase != want {
		return ""
	}
	return broadcast.IngestURL
}

// goLiveFailure는 동시 발사에서 한 대상만 실패했을 때 응답에 싣는 사유다.
// 나머지 대상은 라이브로 남으므로 요청 전체를 실패로 돌리지 않는다.
type goLiveFailure struct {
	Provider string `json:"provider"`
	Code     string `json:"code"`
	Message  string `json:"message"`
}

// goLiveTarget은 대상 하나를 라이브로 전환한다. 성공하면 nil, 실패하면
// 그 대상의 사유를 돌려준다 — 호출자가 대상 전체의 결과를 모아 판단한다.
func (s *Server) goLiveTarget(ctx context.Context, liveSession *session.Session, providerName auth.StreamingProvider) *apiError {
	broadcast, _ := liveSession.PlatformBroadcast(string(providerName))
	if _, err := s.sessions.BeginGoLive(liveSession.ID, string(providerName)); err != nil {
		return goLiveBeginError(err, liveSession.ID)
	}
	provider := s.streaming[providerName]
	if provider == nil {
		s.sessions.AbortGoLive(liveSession.ID, string(providerName))
		return &apiError{Status: http.StatusNotImplemented, Code: "not_supported", Message: "Streaming to this platform is not configured on the server.", Details: map[string]any{"provider": providerName}}
	}
	prepared := streaming.PreparedBroadcast{
		Provider:    providerName,
		BroadcastID: broadcast.BroadcastID,
		StreamID:    broadcast.StreamID,
		AccountID:   broadcast.AccountID,
	}
	if err := provider.GoLive(ctx, liveSession.UserID, prepared); err != nil {
		// 전환에 실패했으면 준비 상태로 되돌린다. 그 사이 중지가 들어왔다면
		// 되돌릴 곳이 없으므로 방송을 지운다.
		if stopped, abandoned := s.sessions.AbortGoLive(liveSession.ID, string(providerName)); stopped {
			if abandoned.BroadcastID == "" {
				abandoned = broadcast
			}
			s.discardBroadcast(liveSession.UserID, abandoned)
		}
		switch {
		case errors.Is(err, streaming.ErrBroadcastNotReady):
			// 송출 프레임이 플랫폼에 아직 도착하지 않은 상태 — 잠시 후 재시도로
			// 풀리므로 준비 실패(502)와 구분한다.
			return &apiError{Status: http.StatusConflict, Code: "broadcast_not_ready", Message: "The broadcast is not ready to go live yet. Retry once the stream is being received.", Details: map[string]any{"session_id": liveSession.ID}}
		case errors.Is(err, auth.ErrStreamingReconnectRequired):
			return &apiError{Status: http.StatusConflict, Code: "streaming_reconnect_required", Message: "The streaming account needs to be reconnected.", Details: map[string]any{"provider": providerName}}
		case errors.Is(err, streaming.ErrQuotaExceeded), errors.Is(err, streaming.ErrPlatformRateLimited):
			// 요청 한도는 준비와 같은 코드로 알린다. 일반 전환 실패로 내리면
			// 클라이언트가 "잠시 뒤·다른 채널" 안내를 할 수 없다.
			return s.prepareError(auth.WithStreamingAccount(ctx, broadcast.AccountID), err, liveSession.ID, providerName)
		default:
			s.logger.Error("go live failed", "session_id", liveSession.ID, "provider", providerName, "error", err)
			return &apiError{Status: http.StatusBadGateway, Code: "streaming_golive_failed", Message: "The streaming platform could not switch the broadcast to live."}
		}
	}
	if egressAttachesAtGoLive(providerName) && liveSession.AIProcessing != session.AIProcessingOnDevice {
		// 치지직의 라이브 전환은 곧 egress 부착이다(D1). 붙이지 못하면
		// 플랫폼에 되돌릴 것은 없고 준비 상태로만 돌아간다.
		if _, err := s.sessions.StartStream(liveSession.ID, broadcast.IngestURL, streamOptionsFor(providerName)); err != nil {
			s.sessions.AbortGoLive(liveSession.ID, string(providerName))
			return startStreamError(err, liveSession.ID)
		}
	}
	aborted, live, err := s.sessions.CompleteGoLive(liveSession.ID, string(providerName))
	if live.BroadcastID == "" {
		// 세션이 이미 사라졌으면 매니저가 방송 정보를 돌려줄 수 없다.
		// 전환을 시작할 때 들고 있던 값으로 마무리한다.
		live = broadcast
	}
	if aborted {
		// 전환은 성공했지만 중지가 이겼다 — autoStop(약 1분)을 기다리면 그동안
		// 시청자에게 노출되므로 직접 끝낸다.
		s.endLiveBroadcast(liveSession.UserID, live)
		s.logger.Info("go live superseded by stop", "session_id", liveSession.ID, "provider", providerName, "error", err)
		return &apiError{Status: http.StatusConflict, Code: "broadcast_stopped", Message: "The stream was stopped while the broadcast was switching to live.", Details: map[string]any{"session_id": liveSession.ID}}
	}
	if err != nil {
		s.logger.Error("record live broadcast failed", "session_id", liveSession.ID, "provider", providerName, "error", err)
		return sessionError(err, liveSession.ID)
	}
	if providerName == auth.StreamingProviderChzzk {
		go s.applyChzzkSettingsWhenAccepted(liveSession, liveSession.ChzzkBroadcastSettings())
	}
	return nil
}

// chzzkEgressReconnectMaxElapsed는 치지직 세션의 재연결 예산이다.
//
// 치지직은 방송 객체가 없어 **RTMP 재연결이 곧 새 방송**이다. 2026-09-19 실측
// 결과 RTMP가 끊긴 뒤 치지직이 방송을 닫기까지의 유예는 13~14초였다(3회, 편차
// 1초). 기본 예산 90초를 그대로 쓰면 유예가 지난 뒤 재연결에 성공해 시청자에게
// 방송이 하나 더 생긴다.
//
// 10초인 이유: 실측 최솟값 13초에서 3초를 뺐다. 예산 시계는 네트워크가 끊긴
// 순간이 아니라 egress가 실패를 감지한 순간부터 돌기 때문에 그만큼 여유가
// 필요하다. 10초면 backoff 1·2·4초로 세 번 재시도해 순간적 끊김은 흡수한다.
//
// 유튜브는 같은 방송 객체에 다시 붙으므로 이 문제가 없다 — 기본 90초를 쓴다.
const chzzkEgressReconnectMaxElapsed = 10 * time.Second

// streamOptionsFor는 플랫폼별 egress 옵션이다. 치지직만 재연결 예산을 줄인다.
func streamOptionsFor(provider auth.StreamingProvider) session.StreamOptions {
	options := session.StreamOptions{Provider: string(provider)}
	if provider == auth.StreamingProviderChzzk {
		options.ReconnectMaxElapsed = chzzkEgressReconnectMaxElapsed
	}
	return options
}

// targetProviderFrom은 요청이 고른 송출 대상이다. 대상을 body가 아니라
// 쿼리 파라미터로 받는 이유는, 제어 엔드포인트(pause·resume·stop)에는 body가
// 없고 방송 설정은 플랫폼마다 body 모양이 달라 어느 쪽으로 해석할지 정하기
// 전에 대상을 알아야 하기 때문이다. 생략하면 세션의 기본 대상이다.
//
// 식별자는 세션에 닿기 전에 검증한다. 세션의 대상 맵은 요청한 이름으로
// 대상을 만들어 주므로, 거르지 않으면 임의의 문자열이 그대로 세션에 남아
// 응답의 targets[]에 실리고 맵이 무한히 자란다.
// POST /sessions와 같은 계약이다 — 식별자 자체만 보고, 그 플랫폼이 이
// 배포에 조립돼 있는지는 prepare가 501로 답한다.
func targetProviderFrom(r *http.Request, liveSession *session.Session) (auth.StreamingProvider, *apiError) {
	requested := strings.TrimSpace(r.URL.Query().Get("provider"))
	if requested == "" {
		return auth.StreamingProvider(liveSession.Provider), nil
	}
	providerName := auth.StreamingProvider(requested)
	if !providerName.Valid() {
		invalid := badRequest("Unknown streaming provider.", map[string]any{"provider": requested})
		return "", &invalid
	}
	return providerName, nil
}

// egressAttachesAtGoLive는 egress를 준비가 아니라 라이브 전환에서 붙이는
// 플랫폼인지다. 방송 객체가 없어 RTMP 연결이 곧 공개인 치지직이 해당한다.
func egressAttachesAtGoLive(provider auth.StreamingProvider) bool {
	return provider == auth.StreamingProviderChzzk
}

// endLiveBroadcast는 중지에 밀린 라이브 방송을 플랫폼에서 즉시 끝낸다.
// 실패해도 autoStop이 뒤늦게 정리하므로 로그만 남긴다.
func (s *Server) endLiveBroadcast(userID uuid.UUID, broadcast session.PlatformBroadcast) {
	providerName := auth.StreamingProvider(broadcast.Provider)
	provider := s.streaming[providerName]
	if provider == nil || broadcast.BroadcastID == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), platformCleanupTimeout)
	defer cancel()
	err := provider.EndLive(ctx, userID, streaming.PreparedBroadcast{
		Provider:    providerName,
		BroadcastID: broadcast.BroadcastID,
		StreamID:    broadcast.StreamID,
		AccountID:   broadcast.AccountID,
	})
	if err != nil {
		s.logger.Warn("end superseded live broadcast failed", "user_id", userID, "broadcast_id", broadcast.BroadcastID, "error", err)
	}
}

// goLiveBeginError는 라이브 전환 선점 실패를 응답 오류로 옮긴다. 동시 발사는
// 대상별 실패를 모아 판단하므로 쓰지 않고 값으로 돌려준다.
func goLiveBeginError(err error, sessionID string) *apiError {
	switch {
	case errors.Is(err, session.ErrBroadcastLive):
		return broadcastPhaseError(session.BroadcastPhaseLive, sessionID)
	case errors.Is(err, session.ErrBroadcastGoingLive):
		return &apiError{Status: http.StatusConflict, Code: "broadcast_going_live", Message: "The broadcast is already switching to live.", Details: map[string]any{"session_id": sessionID}}
	case errors.Is(err, session.ErrBroadcastNotPrepared):
		return broadcastPhaseError(session.BroadcastPhaseIdle, sessionID)
	default:
		return sessionError(err, sessionID)
	}
}

// disposeBroadcast는 세션이 놓아준 방송을 단계에 맞게 치운다. 라이브까지 가지
// 못한 방송은 삭제하고, 라이브였던 방송은 즉시 종료시킨다 — autoStop을
// 기다리면 다음 방송과 겹쳐 라이브가 둘이 된다.
func (s *Server) disposeBroadcast(userID uuid.UUID, broadcast session.PlatformBroadcast, phase session.BroadcastPhase) {
	switch phase {
	case session.BroadcastPhaseLive:
		s.endLiveBroadcast(userID, broadcast)
	case session.BroadcastPhasePrepared:
		s.discardBroadcast(userID, broadcast)
	}
}

// disposeBroadcastWithContext는 탈퇴 중 플랫폼 정리를 기다린다. 일시적 실패는
// 재시도가 필요하다. 권한이 취소돼 원격 정리를 못 해도 사용자의 로컬 계정 데이터
// 삭제는 막지 않는다.
func (s *Server) disposeBroadcastWithContext(parent context.Context, userID uuid.UUID, broadcast session.PlatformBroadcast, phase session.BroadcastPhase) error {
	if phase == session.BroadcastPhaseIdle || broadcast.BroadcastID == "" {
		return nil
	}
	providerName := auth.StreamingProvider(broadcast.Provider)
	provider := s.streaming[providerName]
	if provider == nil {
		return fmt.Errorf("streaming provider %q is not configured", providerName)
	}
	ctx, cancel := context.WithTimeout(parent, platformCleanupTimeout)
	defer cancel()
	prepared := streaming.PreparedBroadcast{
		Provider:    providerName,
		BroadcastID: broadcast.BroadcastID,
		StreamID:    broadcast.StreamID,
		AccountID:   broadcast.AccountID,
	}
	var err error
	switch phase {
	case session.BroadcastPhaseLive:
		err = provider.EndLive(ctx, userID, prepared)
	case session.BroadcastPhasePrepared:
		err = provider.Stop(ctx, userID, prepared)
	default:
		return nil
	}
	if err != nil {
		if errors.Is(err, auth.ErrStreamingReconnectRequired) {
			// 저장한 refresh token으로 더는 이 리소스를 인증할 수 없다. 이 서버가 부를
			// 수 있는 인가된 삭제 호출이 남아 있지 않으므로, 탈퇴는 계속해 로컬 계정
			// 데이터를 지운다. 일시적 플랫폼 실패는 오류로 남겨 이후 탈퇴가 외부 정리를
			// 다시 시도하게 한다.
			s.logger.Warn("broadcast cleanup skipped because provider token is invalid",
				"user_id", userID, "provider", providerName, "broadcast_id", broadcast.BroadcastID,
				"phase", phase)
			return nil
		}
		return fmt.Errorf("provider %s broadcast %s cleanup: %w", providerName, broadcast.BroadcastID, err)
	}
	return nil
}

// discardPreparedBroadcast는 준비까지 끝냈지만 쓰이지 못한 방송을 플랫폼에서
// 정리한다. autoStart를 끈 뒤로는 이런 방송을 아무도 치워주지 않는다.
// 실패해도 요청 처리에는 영향이 없으므로 로그만 남긴다.
func (s *Server) discardPreparedBroadcast(liveSession *session.Session, broadcast session.PlatformBroadcast) {
	s.discardBroadcast(liveSession.UserID, broadcast)
}

// discardBroadcast는 세션 객체 없이도 방송을 치운다 — 세션 종료 훅은 이미
// 사라진 세션에 대해 호출되기 때문이다.
func (s *Server) discardBroadcast(userID uuid.UUID, broadcast session.PlatformBroadcast) {
	providerName := auth.StreamingProvider(broadcast.Provider)
	provider := s.streaming[providerName]
	if provider == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), platformCleanupTimeout)
	defer cancel()
	err := provider.Stop(ctx, userID, streaming.PreparedBroadcast{
		Provider:    providerName,
		BroadcastID: broadcast.BroadcastID,
		StreamID:    broadcast.StreamID,
		AccountID:   broadcast.AccountID,
	})
	if err != nil {
		s.logger.Warn("discard prepared broadcast failed", "user_id", userID, "provider", providerName, "broadcast_id", broadcast.BroadcastID, "error", err)
	}
}

// broadcastBeginError는 준비 선점 실패를 응답 오류로 옮긴다. 세션이 사라진
// 경우와 단계 위반을 구분한다.
func broadcastBeginError(err error, sessionID string) *apiError {
	switch {
	case errors.Is(err, session.ErrBroadcastLive):
		return broadcastPhaseError(session.BroadcastPhaseLive, sessionID)
	case errors.Is(err, session.ErrBroadcastPrepared):
		return broadcastPhaseError(session.BroadcastPhasePrepared, sessionID)
	default:
		return sessionError(err, sessionID)
	}
}

// writeBroadcastPhaseError는 방송 단계 위반을 409로 옮긴다.
func writeBroadcastPhaseError(w http.ResponseWriter, phase session.BroadcastPhase, sessionID string) {
	writeError(w, *broadcastPhaseError(phase, sessionID))
}

func broadcastPhaseError(phase session.BroadcastPhase, sessionID string) *apiError {
	switch phase {
	case session.BroadcastPhaseLive:
		return &apiError{Status: http.StatusConflict, Code: "broadcast_live", Message: "The broadcast is already live.", Details: map[string]any{"session_id": sessionID}}
	case session.BroadcastPhasePreparing, session.BroadcastPhasePrepared:
		return &apiError{Status: http.StatusConflict, Code: "broadcast_prepared", Message: "The broadcast is already prepared.", Details: map[string]any{"session_id": sessionID}}
	default:
		return &apiError{Status: http.StatusConflict, Code: "broadcast_not_prepared", Message: "Prepare the broadcast before going live.", Details: map[string]any{"session_id": sessionID}}
	}
}

// prepareError는 플랫폼 준비 실패를 응답 오류로 옮긴다. 요청 한도는 채널(송출
// 연결) 단위라, ctx에 연결 ID가 실려 있으면 응답과 로그에 그 ID를 함께 싣는다 —
// 클라이언트는 막힌 채널을 안내하고, 운영은 어느 채널이 막혔는지 추적한다.
func (s *Server) prepareError(ctx context.Context, err error, sessionID string, providerName auth.StreamingProvider) *apiError {
	switch {
	case errors.Is(err, auth.ErrStreamingAccountSelectionRequired):
		return youtubeChannelRequiredError(providerName)
	case errors.Is(err, auth.ErrStreamingNotConnected):
		return &apiError{Status: http.StatusConflict, Code: "streaming_not_connected", Message: "Connect a streaming account before starting a stream.", Details: map[string]any{"provider": providerName}}
	case errors.Is(err, auth.ErrStreamingReconnectRequired):
		// 재시도로 복구되지 않는 상태 — "잠시 후 재시도"가 아니라
		// "재연결"을 안내해야 하므로 일반 준비 실패(502)와 구분한다.
		return &apiError{Status: http.StatusConflict, Code: "streaming_reconnect_required", Message: "The streaming account needs to be reconnected.", Details: map[string]any{"provider": providerName}}
	case errors.Is(err, streaming.ErrPlatformRateLimited):
		// 재시도로 곧바로 풀리지 않는다 — 일반 준비 실패(502)와 구분해 "잠시 뒤"를 안내한다.
		details := map[string]any{"provider": providerName}
		attrs := []any{"session_id", sessionID, "provider", providerName}
		if accountID, ok := auth.StreamingAccountFromContext(ctx); ok {
			details["account_id"] = accountID.String()
			attrs = append(attrs, "account_id", accountID.String())
		}
		s.logger.Warn("streaming platform rate limited", attrs...)
		return &apiError{Status: http.StatusTooManyRequests, Code: "streaming_rate_limited", Message: "The streaming platform is limiting requests from this account. Try again later.", Details: details}
	case errors.Is(err, streaming.ErrQuotaExceeded):
		// 오늘은 재시도해도 풀리지 않는다 — 일반 준비 실패(502)와 구분해 알린다.
		s.logger.Error("streaming API quota exhausted", "session_id", sessionID, "provider", providerName)
		return &apiError{Status: http.StatusServiceUnavailable, Code: "streaming_quota_exceeded", Message: "The streaming platform's daily API limit for this service is used up. It resets at midnight Pacific Time.", Details: map[string]any{"provider": providerName}}
	case errors.Is(err, streaming.ErrLiveStreamingBlocked):
		return &apiError{Status: http.StatusForbidden, Code: "live_streaming_blocked", Message: "The channel is not enabled for live streaming. Enabling can take up to 24 hours.", Details: map[string]any{"help_url": streaming.LiveStreamingHelpURL}}
	default:
		s.logger.Error("prepare platform broadcast failed", "session_id", sessionID, "provider", providerName, "error", err)
		return &apiError{Status: http.StatusBadGateway, Code: "streaming_prepare_failed", Message: "The streaming platform could not prepare the broadcast."}
	}
}

// writeStartStreamError는 egress 부착 실패를 응답으로 옮긴다.
func (s *Server) writeStartStreamError(w http.ResponseWriter, err error, sessionID string) {
	writeError(w, *startStreamError(err, sessionID))
}

func startStreamError(err error, sessionID string) *apiError {
	switch {
	case errors.Is(err, session.ErrNoVideoTrack):
		return &apiError{Status: http.StatusConflict, Code: "conflict", Message: "Cannot start stream before a video track is available.", Details: map[string]any{"session_id": sessionID}}
	case errors.Is(err, session.ErrStreamActive):
		return &apiError{Status: http.StatusConflict, Code: "stream_already_active", Message: "The stream is already active.", Details: map[string]any{"session_id": sessionID}}
	case errors.Is(err, media.ErrEgressTierUnitsExhausted):
		// 계약은 기존 만석과 같다(503 egress_slots_exhausted). 남은 자리가 상위
		// 플랜 전용이라 못 쓰는 경우를 클라이언트가 구분할 수 있게 사유를 싣는다(#272).
		return &apiError{Status: http.StatusServiceUnavailable, Code: "egress_slots_exhausted", Message: "No streaming slot is available. Try again after another broadcast ends.", Details: map[string]any{"session_id": sessionID, "reason": "plan_slots_full"}}
	case errors.Is(err, media.ErrEgressSlotsExhausted):
		// 자리는 다른 방송이 끝나야 난다 — 즉시 재시도해도 풀리지 않으므로
		// 사용자에게 알릴 실패로 내린다.
		return &apiError{Status: http.StatusServiceUnavailable, Code: "egress_slots_exhausted", Message: "No streaming slot is available. Try again after another broadcast ends.", Details: map[string]any{"session_id": sessionID}}
	default:
		return sessionError(err, sessionID)
	}
}

// prepareOptionsFrom은 저장된 방송 설정을 플랫폼 준비 옵션으로 옮긴다. 얼굴 합성
// 세션이면 설명 앞에 합성 안내문을 붙인다.
func prepareOptionsFrom(settings session.YouTubeBroadcastSettings, faceAnonymization string) streaming.PrepareOptions {
	options := streaming.PrepareOptions{
		Title:       settings.Title,
		Description: session.PlatformDescription(faceAnonymization, settings.Description),
		Privacy:     settings.Privacy,
		MadeForKids: settings.MadeForKids,
		CategoryID:  settings.CategoryID,
	}
	if settings.Thumbnail != nil {
		options.Thumbnail = &streaming.Thumbnail{MIME: settings.Thumbnail.MIME, Data: settings.Thumbnail.Data}
	}
	return options
}

// handlePutBroadcast는 방송 설정을 저장·검증만 한다. 플랫폼 호출은 송출
// 시작(prepare) 시점으로 미룬다 — 설정 도중 방송이 만들어지지 않게 하려는 것.
// PUT이므로 생략한 필드는 비워지는 전체 교체다.
func (s *Server) handlePutBroadcast(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	// 방송 설정은 플랫폼별 모델이다(#229, D3). 어느 모델로 읽을지는 요청이
	// 고른 대상이 정한다(#233) — 동시 송출 세션은 두 플랫폼의 설정을 함께
	// 들고 있으므로 세션 하나로는 가를 수 없다. 교차 바디는
	// decodeOptionalJSON의 DisallowUnknownFields가 400으로 막는다.
	providerName, invalid := targetProviderFrom(r, liveSession)
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	if providerName == auth.StreamingProviderChzzk {
		s.handlePutChzzkBroadcast(w, r, liveSession, providerName)
		return
	}
	request := struct {
		Title       string `json:"title"`
		Description string `json:"description"`
		Privacy     string `json:"privacy"`
		MadeForKids *bool  `json:"made_for_kids"`
		CategoryID  string `json:"category_id"`
		Thumbnail   *struct {
			MIME       string `json:"mime"`
			DataBase64 string `json:"data_base64"`
		} `json:"thumbnail"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxBroadcastBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil {
		writeError(w, badRequest("Invalid broadcast settings request.", map[string]any{"error": err.Error()}))
		return
	}
	settings := session.YouTubeBroadcastSettings{
		Title:       strings.TrimSpace(request.Title),
		Description: request.Description,
		Privacy:     strings.TrimSpace(request.Privacy),
		MadeForKids: request.MadeForKids,
		CategoryID:  strings.TrimSpace(request.CategoryID),
	}
	if request.Thumbnail != nil {
		data, err := base64.StdEncoding.DecodeString(request.Thumbnail.DataBase64)
		if err != nil {
			writeError(w, badRequest("Invalid broadcast settings request.", map[string]any{"field": "thumbnail.data_base64", "error": err.Error()}))
			return
		}
		settings.Thumbnail = &session.YouTubeThumbnail{MIME: strings.TrimSpace(request.Thumbnail.MIME), Data: data}
	}
	if _, err := s.sessions.SetBroadcastSettings(liveSession.ID, settings, string(providerName)); err != nil {
		var invalid session.InvalidBroadcastSettingsError
		switch {
		case errors.As(err, &invalid):
			writeError(w, badRequest("Invalid broadcast settings request.", map[string]any{"field": invalid.Field, "reason": invalid.Reason}))
		case errors.Is(err, session.ErrBroadcastPrepared):
			writeBroadcastPhaseError(w, session.BroadcastPhasePrepared, liveSession.ID)
		case errors.Is(err, session.ErrBroadcastLive):
			writeBroadcastPhaseError(w, session.BroadcastPhaseLive, liveSession.ID)
		default:
			writeSessionError(w, err, liveSession.ID)
		}
		return
	}
	writeJSON(w, http.StatusOK, liveSession.Response())
}

// handlePutChzzkBroadcast는 치지직 세션의 방송 설정을 저장한다. 유튜브 경로와
// 같은 원칙이다 — 저장·검증만 하고 플랫폼 호출은 prepare로 미룬다.
func (s *Server) handlePutChzzkBroadcast(w http.ResponseWriter, r *http.Request, liveSession *session.Session, providerName auth.StreamingProvider) {
	request := struct {
		Title        string   `json:"title"`
		CategoryType string   `json:"category_type"`
		CategoryID   string   `json:"category_id"`
		Tags         []string `json:"tags"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxBroadcastBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil {
		writeError(w, badRequest("Invalid broadcast settings request.", map[string]any{"error": err.Error()}))
		return
	}
	settings := session.ChzzkBroadcastSettings{
		Title:        strings.TrimSpace(request.Title),
		CategoryType: strings.TrimSpace(request.CategoryType),
		CategoryID:   strings.TrimSpace(request.CategoryID),
	}
	for _, tag := range request.Tags {
		// 태그 자체의 공백은 Validate가 거절한다. 여기서 다듬는 것은 목록
		// 양끝 공백뿐이다 — 사용자가 의도한 태그를 바꾸지 않는다.
		settings.Tags = append(settings.Tags, strings.TrimSpace(tag))
	}
	if _, err := s.sessions.SetChzzkBroadcastSettings(liveSession.ID, settings, string(providerName)); err != nil {
		var invalid session.InvalidBroadcastSettingsError
		switch {
		case errors.As(err, &invalid):
			writeError(w, badRequest("Invalid broadcast settings request.", map[string]any{"field": invalid.Field, "reason": invalid.Reason}))
		case errors.Is(err, session.ErrBroadcastPrepared):
			writeBroadcastPhaseError(w, session.BroadcastPhasePrepared, liveSession.ID)
		case errors.Is(err, session.ErrBroadcastLive):
			writeBroadcastPhaseError(w, session.BroadcastPhaseLive, liveSession.ID)
		default:
			writeSessionError(w, err, liveSession.ID)
		}
		return
	}
	writeJSON(w, http.StatusOK, liveSession.Response())
}

// handleGetBroadcastDefaults는 설정 폼의 초기값을 돌려준다(#143). 직전 방송이
// 있으면 그 값을, 없거나 조회에 실패하면 폴백값을 준다 — 폼은 어떤 경우에도
// 열려야 하므로 조회 실패를 에러로 올리지 않는다.
func (s *Server) handleGetBroadcastDefaults(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	providerName := auth.StreamingProvider(strings.TrimSpace(r.URL.Query().Get("provider")))
	if providerName == "" {
		providerName = auth.StreamingProviderYouTube
	}
	defaults := streaming.FallbackDefaults()
	// 직전 방송 값은 채널마다 다르다 — account_id로 고른 채널의 값을 읽는다(#390).
	requestedAccount, invalid := parseAccountID(r.URL.Query().Get("account_id"))
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	ctx := auth.WithStreamingAccount(r.Context(), requestedAccount)
	if provider := s.streaming[providerName]; provider != nil {
		if loaded, err := provider.Defaults(ctx, liveSession.UserID); err != nil {
			// 계정 미연결·권한·네트워크 어느 쪽이든 사용자가 할 일은 같다:
			// 폴백값으로 폼을 열고 직접 채운다.
			s.logger.Info("load broadcast defaults failed", "session_id", liveSession.ID, "provider", providerName, "error", err)
		} else {
			defaults = loaded
		}
	}
	// category_type·tags는 치지직 전용이라 비면 생략한다 — 유튜브 응답은
	// 바이트 단위로 종전과 같다.
	writeJSON(w, http.StatusOK, struct {
		Title        string   `json:"title"`
		Description  string   `json:"description"`
		Privacy      string   `json:"privacy"`
		MadeForKids  *bool    `json:"made_for_kids"`
		CategoryID   string   `json:"category_id"`
		CategoryType string   `json:"category_type,omitempty"`
		Tags         []string `json:"tags,omitempty"`
	}{
		Title:        defaults.Title,
		Description:  session.StripFaceSwapNotice(defaults.Description),
		Privacy:      defaults.Privacy,
		MadeForKids:  defaults.MadeForKids,
		CategoryID:   defaults.CategoryID,
		CategoryType: defaults.CategoryType,
		Tags:         defaults.Tags,
	})
}

// handleStopStream은 egress만 종료한다(뷰어 송출·세션은 유지). 플랫폼 방송은
// 단계에 따라 삭제하거나(준비까지만 간 방송, #142) 즉시 종료한다(라이브였던
// 방송) — autoStop을 기다리면 다음 방송과 겹친다.
func (s *Server) handleStopStream(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	providerName, invalid := targetProviderFrom(r, liveSession)
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	// 진행 중인 해상도 전환(#283)이 있으면 새 방송을 열지 않게 한다 — 사용자가
	// 끝내려는 방송을 서버가 다시 여는 일이 없어야 한다.
	liveSession.CancelResolutionSwitch()
	_, broadcast, phase, err := s.sessions.StopStream(liveSession.ID, string(providerName))
	if err != nil {
		if errors.Is(err, session.ErrStreamNotActive) {
			writeError(w, apiError{Status: http.StatusConflict, Code: "stream_not_active", Message: "The stream is not active.", Details: map[string]any{"session_id": liveSession.ID}})
			return
		}
		writeSessionError(w, err, liveSession.ID)
		return
	}
	// 라이브 전환 왕복 중이었다면 여기서 지우지 않는다 — 전환 결과를 받은
	// golive 핸들러가 방송을 종료시킨다.
	s.disposeBroadcast(liveSession.UserID, broadcast, phase)
	writeJSON(w, http.StatusOK, liveSession.TargetStream(string(providerName)))
}

// handlePauseStream은 RTMP·플랫폼 방송을 유지하고 소스 일시 중단을 기록한다.
// 미디어 egress는 이 상태를 보고 취소 슬레이트로 전환하며, 최종 송출 중지와는
// 의도적으로 다른 동작이다.
func (s *Server) handlePauseStream(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	providerName, invalid := targetProviderFrom(r, liveSession)
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	if liveSession.AIProcessing == session.AIProcessingOnDevice {
		// 온디바이스 세션은 앱이 직접 송출하므로(#438) 일시 중지도 앱이 한다.
		writeSessionError(w, session.ErrOnDeviceProcessing, liveSession.ID)
		return
	}
	if _, err := s.sessions.PauseStream(liveSession.ID, string(providerName)); err != nil {
		switch {
		case errors.Is(err, session.ErrStreamNotActive):
			writeError(w, apiError{Status: http.StatusConflict, Code: "stream_not_active", Message: "The stream is not active.", Details: map[string]any{"session_id": liveSession.ID}})
		case errors.Is(err, session.ErrStreamPaused):
			writeError(w, apiError{Status: http.StatusConflict, Code: "stream_already_paused", Message: "The stream is already paused.", Details: map[string]any{"session_id": liveSession.ID}})
		default:
			writeSessionError(w, err, liveSession.ID)
		}
		return
	}
	writeJSON(w, http.StatusOK, liveSession.TargetStream(string(providerName)))
}

func (s *Server) handleResumeStream(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	providerName, invalid := targetProviderFrom(r, liveSession)
	if invalid != nil {
		writeError(w, *invalid)
		return
	}
	if liveSession.AIProcessing == session.AIProcessingOnDevice {
		// 온디바이스 세션은 앱이 직접 송출하므로(#438) 일시 중지도 앱이 한다.
		writeSessionError(w, session.ErrOnDeviceProcessing, liveSession.ID)
		return
	}
	if _, err := s.sessions.ResumeStream(liveSession.ID, string(providerName)); err != nil {
		switch {
		case errors.Is(err, session.ErrStreamNotActive):
			writeError(w, apiError{Status: http.StatusConflict, Code: "stream_not_active", Message: "The stream is not active.", Details: map[string]any{"session_id": liveSession.ID}})
		case errors.Is(err, session.ErrStreamNotPaused):
			writeError(w, apiError{Status: http.StatusConflict, Code: "stream_not_paused", Message: "The stream is not paused.", Details: map[string]any{"session_id": liveSession.ID}})
		default:
			writeSessionError(w, err, liveSession.ID)
		}
		return
	}
	writeJSON(w, http.StatusOK, liveSession.TargetStream(string(providerName)))
}

// handlePatchAnonymization은 WebRTC 세션이나 진행 중인 RTMP/유튜브 방송을 바꾸지
// 않고 AI 프라이버시 처리를 켜고 끈다.
func (s *Server) handlePatchAnonymization(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	request := struct {
		Enabled *bool `json:"enabled"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil || request.Enabled == nil {
		if err == nil {
			err = errors.New("enabled is required")
		}
		writeError(w, badRequest("Invalid anonymization request.", map[string]any{"error": err.Error()}))
		return
	}
	if _, err := s.sessions.SetAnonymizationEnabled(liveSession.ID, *request.Enabled); err != nil {
		writeSessionError(w, err, liveSession.ID)
		return
	}
	writeJSON(w, http.StatusOK, liveSession.Response())
}

// handlePatchScreenBlur는 송출을 끊지 않고 화면 전체 블러를 켜고 끈다(#465).
func (s *Server) handlePatchScreenBlur(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	request := struct {
		Enabled *bool `json:"enabled"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil || request.Enabled == nil {
		if err == nil {
			err = errors.New("enabled is required")
		}
		writeError(w, badRequest("Invalid screen blur request.", map[string]any{"error": err.Error()}))
		return
	}
	if _, err := s.sessions.SetScreenBlurEnabled(liveSession.ID, *request.Enabled); err != nil {
		writeSessionError(w, err, liveSession.ID)
		return
	}
	writeJSON(w, http.StatusOK, liveSession.Response())
}

func decodeOptionalJSON(body io.Reader, target any) error {
	decoder := json.NewDecoder(body)
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		if errors.Is(err, io.EOF) {
			return nil
		}
		return err
	}
	if decoder.Decode(&struct{}{}) != io.EOF {
		return errors.New("request body must contain one JSON object")
	}
	return nil
}

func recoverMiddleware(logger *slog.Logger, next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if recovered := recover(); recovered != nil {
				if recovered == http.ErrAbortHandler {
					panic(recovered)
				}
				logger.Error("HTTP handler panicked", "method", r.Method, "path", r.URL.Path, "panic", recovered)
				writeError(w, internalError())
			}
		}()
		next.ServeHTTP(w, r)
	})
}

// reqWriter는 요청 id를 들고 다녀, 모든 핸들러 시그니처에 넘기지 않고도
// writeError가 본문에 되돌려 줄 수 있게 한다.
type reqWriter struct {
	http.ResponseWriter
	requestID string
}

// Unwrap은 아래 writer를 드러내 http.ResponseController가 실제 연결에 닿게 한다.
// 없으면 감싼 writer의 SetReadDeadline/SetWriteDeadline 호출이 모두 ErrNotSupported로
// 실패한다 — 최선 노력 호출이라 조용히 — 그래서 게스트 SSE 쓰기 타임아웃과 기준
// 얼굴 업로드의 본문 읽기 기한이 꺼져 있었다.
func (w *reqWriter) Unwrap() http.ResponseWriter {
	return w.ResponseWriter
}

// Hijack은 아래 writer로 넘겨 WebSocket 업그레이드(/signaling)가 동작하게 한다.
// gorilla/websocket은 http.Hijacker를 요구하는데 감싸면 가려진다.
func (w *reqWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	hj, ok := w.ResponseWriter.(http.Hijacker)
	if !ok {
		return nil, nil, fmt.Errorf("response writer does not support hijacking")
	}
	return hj.Hijack()
}

// Flush는 아래 writer가 스트리밍 응답을 지원하면 넘긴다.
func (w *reqWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

// requestIDMiddleware는 X-Request-ID(클라이언트가 준 값 또는 생성값)를 전파해 응답
// 헤더에 싣고, 오류에 포함되도록 writer를 감싼다.
func requestIDMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		id := strings.TrimSpace(r.Header.Get("X-Request-ID"))
		if !safeRequestID(id) {
			id = uuid.NewString()
		}
		w.Header().Set("X-Request-ID", id)
		next.ServeHTTP(&reqWriter{ResponseWriter: w, requestID: id}, r)
	})
}

// maxRequestIDLength는 클라이언트가 보낸 X-Request-ID를 그대로 쓰는 최대 길이다.
const maxRequestIDLength = 128

// safeRequestID는 클라이언트가 보낸 요청 ID를 응답·로그에 그대로 실어도 되는지다.
// 길이 제한 없이 받으면 로그를 부풀리고, 제어 문자는 로그를 위조한다(P2-9). 영문·숫자와
// "-_.:"만 받고 나머지는 새로 만든다.
func safeRequestID(id string) bool {
	if id == "" || len(id) > maxRequestIDLength {
		return false
	}
	for _, char := range id {
		switch {
		case char >= 'a' && char <= 'z', char >= 'A' && char <= 'Z', char >= '0' && char <= '9':
		case char == '-', char == '_', char == '.', char == ':':
		default:
			return false
		}
	}
	return true
}

// truncateOrigin은 로그에 남길 Origin 길이를 제한한다. Origin은 인증 전
// 단계에서 거절되는 클라이언트 제어 헤더라, 자르지 않으면 누구나 반복
// 호출로 로그를 부풀릴 수 있다.
func truncateOrigin(value string) string {
	const limit = 512
	value = strings.ToValidUTF8(value, "")
	if len(value) <= limit {
		return value
	}
	value = value[:limit]
	for !utf8.ValidString(value) {
		value = value[:len(value)-1]
	}
	return value
}

func corsMiddleware(logger *slog.Logger, origins origin.Config, next http.Handler, credentialed ...bool) http.Handler {
	allowCredentials := len(credentialed) > 0 && credentialed[0]
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestOrigin := strings.TrimSpace(r.Header.Get("Origin"))
		if requestOrigin != "" {
			allowedOrigin, ok := origins.AllowedOrigin(requestOrigin)
			if !ok {
				// 거절된 Origin을 남기지 않으면 CORS 실패를 서버 쪽에서
				// 진단할 방법이 없다 — 브라우저는 요청 헤더를 숨긴다.
				logger.Warn("origin rejected", "origin", truncateOrigin(requestOrigin), "method", r.Method, "path", r.URL.Path, "request_id", w.Header().Get("X-Request-ID"))
				writeError(w, apiError{Status: http.StatusForbidden, Code: "origin_not_allowed", Message: "Origin is not allowed."})
				return
			}
			w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
			if allowCredentials && allowedOrigin != "*" {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Access-Control-Expose-Headers", "X-Request-ID, Location, Content-Disposition, Content-Length, Retry-After")
			if allowedOrigin != "*" {
				w.Header().Add("Vary", "Origin")
			}
		}
		if r.Method == http.MethodOptions {
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
			requestedHeaders := r.Header.Get("Access-Control-Request-Headers")
			if strings.TrimSpace(requestedHeaders) == "" {
				requestedHeaders = "Content-Type, X-Client-ID, X-Request-ID"
			}
			w.Header().Set("Access-Control-Allow-Headers", requestedHeaders)
			w.WriteHeader(http.StatusOK)
			return
		}
		next.ServeHTTP(w, r)
	})
}

type apiError struct {
	Status  int
	Code    string
	Message string
	Details map[string]any
}

func badRequest(message string, details map[string]any) apiError {
	return apiError{Status: http.StatusBadRequest, Code: "bad_request", Message: message, Details: details}
}

func internalError() apiError {
	return apiError{Status: http.StatusInternalServerError, Code: "internal_error", Message: "An unexpected server error occurred."}
}

func writeSessionError(w http.ResponseWriter, err error, id string) {
	writeError(w, *sessionError(err, id))
}

func sessionError(err error, id string) *apiError {
	if errors.Is(err, session.ErrOnDeviceProcessing) {
		return &apiError{Status: http.StatusConflict, Code: "on_device_processing", Message: "Control anonymization on the sending device."}
	}
	if errors.Is(err, session.ErrNotFound) {
		notFound := sessionNotFound(id)
		return &notFound
	}
	internal := internalError()
	return &internal
}

// sessionNotFound는 세션을 찾지 못했을 때의 응답이다. HTTP 핸들러와 시그널링이 같은
// 본문을 쓴다(P2-7).
func sessionNotFound(id string) apiError {
	return apiError{Status: http.StatusNotFound, Code: "not_found", Message: "Session not found.", Details: map[string]any{"session_id": id}}
}

func writeError(w http.ResponseWriter, err apiError) {
	payload := map[string]any{"code": err.Code, "message": err.Message}
	if len(err.Details) > 0 {
		payload["details"] = err.Details
	}
	body := map[string]any{"error": payload}
	if rw, ok := w.(*reqWriter); ok && rw.requestID != "" {
		body["request_id"] = rw.requestID
	}
	writeJSON(w, err.Status, body)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(value); err != nil {
		fmt.Fprintln(w, `{}`)
	}
}

// SetExperienceQuality registers only the server-to-server collector, before serving requests.
func (s *Server) SetExperienceQuality(store experiencequality.EventStore) {
	if store == nil || s.cfg.ExperienceQualityIngestKey == "" {
		return
	}
	s.mux.Handle("POST /experience-quality", experiencequality.NewHandler(store, s.cfg.ExperienceQualityIngestKey))
}

// SetAnalytics registers the service-only generic event collector.
func (s *Server) SetAnalytics(store analytics.EventStore) {
	if store == nil || s.cfg.ExperienceQualityIngestKey == "" {
		return
	}
	s.mux.Handle("POST /analytics/events", analytics.NewHandler(store, s.cfg.ExperienceQualityIngestKey))
}
