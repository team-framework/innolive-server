package server

import (
	"context"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"inno-live-server/internal/database"
	"inno-live-server/internal/vod"
)

// This lifecycle joins the existing server background context and shutdown hook
// without changing the deployment/session-handoff entrypoint from PR #519.
type vodRuntime struct {
	service *vod.Service
	mu      sync.Mutex
	cancel  context.CancelFunc
	done    chan struct{}
	stopped bool
}

func (s *Server) configureVOD() {
	if !s.cfg.VOD.Enabled {
		return
	}
	service := vod.New(s.cfg.VOD, nil, s.logger)
	if s.metrics != nil {
		service.TrackTransfer = s.metrics.AddVODTransfers
	}
	s.vod = &vodRuntime{service: service}
	service.Register(s.mux, func(h http.Handler) http.Handler { return s.requireUser(s.withCancellableUserOperation(h)) })
}
func (s *Server) startVOD(ctx context.Context) func() {
	if !s.cfg.VOD.Enabled || s.vod == nil {
		return func() {}
	}
	runtime := s.vod
	runtime.mu.Lock()
	if runtime.stopped || runtime.done != nil {
		runtime.mu.Unlock()
		return func() {}
	}
	child, cancel := context.WithCancel(ctx)
	runtime.cancel = cancel
	runtime.done = make(chan struct{})
	done := runtime.done
	runtime.mu.Unlock()
	go func() {
		defer close(done)
		options := database.Options{URL: s.cfg.DatabaseURL, MaxOpenConns: s.cfg.DatabaseMaxOpenConns, MaxIdleConns: s.cfg.DatabaseMaxIdleConns, ConnMaxLifetime: s.cfg.DatabaseConnMaxLifetime, ConnMaxIdleTime: s.cfg.DatabaseConnMaxIdleTime}
		conn, err := openVODDatabase(child, s.logger, func(ctx context.Context) (*database.Connection, error) {
			return database.Open(ctx, options)
		}, vodDatabaseBackoff)
		if err != nil {
			return
		}
		defer conn.Close()
		runtime.service.SetStore(vod.NewStore(conn.DB))
		defer runtime.service.SetStore(nil)
		var memory vod.MemoryProbe = vod.NvidiaMemory{}
		if s.cfg.VOD.StaticFreeMiB != nil {
			memory = vod.StaticMemory{Free: *s.cfg.VOD.StaticFreeMiB, GPUs: s.cfg.VOD.WorkerGPUs}
		}
		engine := vod.NewEngine(runtime.service, s.ai, vod.GRPCWorker{Pool: s.ai}, memory)
		engine.Run(child)
	}()
	return cancel
}
func (s *Server) stopVOD(ctx context.Context) error {
	if s.vod == nil {
		return nil
	}
	s.vod.mu.Lock()
	s.vod.stopped = true
	cancel, done := s.vod.cancel, s.vod.done
	s.vod.mu.Unlock()
	if cancel == nil {
		return nil
	}
	cancel()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// openVODDatabase는 연결될 때까지 다시 시도한다(V-13). 기동 때 한 번 실패로 끝내면
// 서버를 다시 띄울 때까지 VOD API 전체가 503으로 남는다. ctx가 끝나면 멈춘다.
func openVODDatabase(ctx context.Context, logger *slog.Logger, open func(context.Context) (*database.Connection, error), wait func(attempt int) time.Duration) (*database.Connection, error) {
	for attempt := 1; ; attempt++ {
		conn, err := open(ctx)
		if err == nil {
			return conn, nil
		}
		// 연결 문자열이 섞일 수 있어 오류 원문은 남기지 않는다.
		logger.Error("vod database unavailable; retrying", "attempt", attempt)
		timer := time.NewTimer(wait(attempt))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

// vodDatabaseBackoff는 1초에서 시작해 두 배씩, 최대 30초 간격으로 다시 시도한다.
func vodDatabaseBackoff(attempt int) time.Duration {
	return min(time.Second<<min(attempt-1, 5), 30*time.Second)
}
