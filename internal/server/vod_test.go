package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"inno-live-server/internal/config"
	"inno-live-server/internal/database"
)

func TestVODDisabledNoRoutesOrBackgroundLifecycle(t *testing.T) {
	app, manager := newTestApplication(t)
	defer manager.CloseAll()
	if app.vod != nil {
		t.Fatal("disabled runtime allocated")
	}
	stop := app.startVOD(context.Background())
	stop()
	if app.vod != nil {
		t.Fatal("disabled background started")
	}
	for _, path := range []string{"/vod/jobs", "/api/v1/vod/jobs"} {
		w := httptest.NewRecorder()
		app.Handler().ServeHTTP(w, httptest.NewRequest(http.MethodGet, path, nil))
		if w.Code != 404 {
			t.Fatal(path, w.Code)
		}
	}
}
func TestVODEnabledUsesExistingUserMiddleware(t *testing.T) {
	app, manager := newTestApplication(t)
	defer manager.CloseAll()
	app.cfg.VOD = config.DefaultVOD()
	app.cfg.VOD.Enabled = true
	app.configureVOD()
	w := httptest.NewRecorder()
	app.Handler().ServeHTTP(w, httptest.NewRequest("GET", "/vod/jobs", nil))
	if w.Code != 401 {
		t.Fatal(w.Code)
	}
}
func TestRecoverMiddlewarePropagatesStreamAbort(t *testing.T) {
	defer func() {
		if v := recover(); v != http.ErrAbortHandler {
			t.Fatalf("abort swallowed: %v", v)
		}
	}()
	h := recoverMiddleware(nil, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) }))
	h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/", nil))
}

// VOD DB 연결이 기동 때 한 번 실패해도 재시작 없이 다시 붙는다(V-13). 전에는 그 뒤
// VOD API 전체가 503으로 남았다.
func TestOpenVODDatabaseRetriesUntilConnected(t *testing.T) {
	attempts := 0
	connection := &database.Connection{}
	got, err := openVODDatabase(context.Background(), slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context) (*database.Connection, error) {
		attempts++
		if attempts < 3 {
			return nil, errors.New("connection refused")
		}
		return connection, nil
	}, func(int) time.Duration { return 0 })
	if err != nil || got != connection || attempts != 3 {
		t.Fatalf("openVODDatabase = %v, %v after %d attempts, want the connection on attempt 3", got, err, attempts)
	}
}

func TestOpenVODDatabaseStopsWhenServerStops(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	attempts := 0
	_, err := openVODDatabase(ctx, slog.New(slog.NewTextHandler(io.Discard, nil)), func(context.Context) (*database.Connection, error) {
		attempts++
		cancel()
		return nil, errors.New("connection refused")
	}, func(int) time.Duration { return time.Hour })
	if !errors.Is(err, context.Canceled) || attempts != 1 {
		t.Fatalf("openVODDatabase = %v after %d attempts, want context.Canceled after 1", err, attempts)
	}
}

// 진행 중인 VOD 전송 수는 배포 드레인이 읽는 지표로 나간다(V-9).
func TestVODTransfersExportedAsMetric(t *testing.T) {
	app, manager := newTestApplication(t)
	defer manager.CloseAll()
	app.cfg.VOD = config.DefaultVOD()
	app.cfg.VOD.Enabled = true
	app.configureVOD()
	app.vod.service.TrackTransfer(2)
	app.vod.service.TrackTransfer(-1)
	var output bytes.Buffer
	app.metrics.WritePrometheus(&output)
	if !strings.Contains(output.String(), "innolive_vod_transfers_active 1\n") {
		t.Fatalf("metrics missing innolive_vod_transfers_active 1:\n%s", output.String())
	}
}
