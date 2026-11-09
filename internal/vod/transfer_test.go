package vod

import (
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"inno-live-server/internal/config"
)

// 끊긴 다운로드는 받은 곳부터 이어 받는다(V-9). 배포마다 2 GiB를 처음부터 다시
// 받지 않게 한다.
func TestResultRangeResumesDownload(t *testing.T) {
	s := testService(t)
	j := createJob(t, s, "processing")
	s.Finish(&j, "done")
	saveJob(t, s, &j)
	writeFile(t, s.Path(j, "result"))
	h := handler(s)
	path := "/vod/jobs/" + j.ID.String() + "/result"

	r := httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+token(t, j.UserID))
	r.Header.Set("Range", "bytes=2-")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 206 || w.Body.String() != "deo" || w.Header().Get("Content-Range") != "bytes 2-4/5" {
		t.Fatalf("range = %d %q Content-Range=%q", w.Code, w.Body.String(), w.Header().Get("Content-Range"))
	}
	if w.Header().Get("Accept-Ranges") != "bytes" {
		t.Fatalf("Accept-Ranges = %q, want bytes", w.Header().Get("Accept-Ranges"))
	}

	r = httptest.NewRequest("GET", path, nil)
	r.Header.Set("Authorization", "Bearer "+token(t, j.UserID))
	r.Header.Set("Range", "bytes=9-")
	w = httptest.NewRecorder()
	h.ServeHTTP(w, r)
	if w.Code != 416 {
		t.Fatalf("unsatisfiable range = %d, want 416", w.Code)
	}
}

// 배포 드레인은 진행 중인 업로드·다운로드 수를 보고 옛 슬롯을 남겨 둔다(V-9).
func TestTransfersCountActiveUploadAndDownload(t *testing.T) {
	s := testService(t)
	s.Probe = fakeProbe{60, nil}
	var active atomic.Int64
	s.TrackTransfer = func(delta int64) { active.Add(delta) }
	server := httptest.NewServer(handler(s))
	defer server.Close()
	client := &http.Client{Timeout: 10 * time.Second}

	body, contentType := uploadBody(t, 1<<20, 1)
	reader, writer := io.Pipe()
	user := uuid.New()
	req, _ := http.NewRequest("POST", server.URL+"/vod/jobs", reader)
	req.Header.Set("Authorization", "Bearer "+token(t, user))
	req.Header.Set("Content-Type", contentType)
	uploaded := make(chan int, 1)
	go func() {
		response, err := client.Do(req)
		if err != nil {
			uploaded <- 0
			return
		}
		_ = response.Body.Close()
		uploaded <- response.StatusCode
	}()
	payload := body.Bytes()
	if _, err := writer.Write(payload[:len(payload)/2]); err != nil {
		t.Fatal(err)
	}
	waitActive(t, &active, 1)
	if _, err := writer.Write(payload[len(payload)/2:]); err != nil {
		t.Fatal(err)
	}
	_ = writer.Close()
	if code := <-uploaded; code != 201 {
		t.Fatalf("upload = %d, want 201", code)
	}
	waitActive(t, &active, 0)

	j := createJob(t, s, "processing")
	s.Finish(&j, "done")
	saveJob(t, s, &j)
	writeFile(t, s.Path(j, "result"))
	if err := os.Truncate(s.Path(j, "result"), 64<<20); err != nil {
		t.Fatal(err)
	}
	req, _ = http.NewRequest("GET", server.URL+"/vod/jobs/"+j.ID.String()+"/result", nil)
	req.Header.Set("Authorization", "Bearer "+token(t, j.UserID))
	response, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	waitActive(t, &active, 1)
	_ = response.Body.Close()
	waitActive(t, &active, 0)
}

func waitActive(t *testing.T, active *atomic.Int64, want int64) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for active.Load() != want {
		if time.Now().After(deadline) {
			t.Fatalf("active transfers = %d, want %d", active.Load(), want)
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// 재생 목록 형식 파일이 외부 주소를 가리켜도 검사에서 요청이 나가지 않는다(V-10).
// 로컬 파일로 연 입력의 하위 요청은 ffmpeg 기본 화이트리스트(file,crypto,data)가 막는다.
// 그 기본값이나 실행 인자가 바뀌면 이 테스트가 잡는다.
func TestFFProbeDoesNotFetchRemoteInputs(t *testing.T) {
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("ffprobe not installed")
	}
	var hits atomic.Int64
	remote := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		http.NotFound(w, r)
	}))
	defer remote.Close()
	path := filepath.Join(t.TempDir(), "playlist.m3u8")
	playlist := "#EXTM3U\n#EXT-X-TARGETDURATION:1\n#EXTINF:1,\n" + remote.URL + "/segment.ts\n#EXT-X-ENDLIST\n"
	if err := os.WriteFile(path, []byte(playlist), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := (FFProbe{}).Probe(ctx, path); err == nil {
		t.Fatal("remote playlist accepted")
	}
	if hits.Load() != 0 {
		t.Fatalf("ffprobe made %d remote request(s)", hits.Load())
	}
}

// 방향 제어 문자는 화면에서 파일명을 뒤집어 확장자를 속인다(V-13).
func TestSanitizeOriginalFilenameRemovesBidiControls(t *testing.T) {
	got := sanitizeOriginalFilename("invoice‮gpj.mp4⁦‏")
	if got == nil || *got != "invoicegpj.mp4" {
		t.Fatalf("sanitize = %v, want invoicegpj.mp4", got)
	}
}

// 계약은 done 작업의 eta_sec를 0으로 정한다(V-13).
func TestViewDoneETAIsZero(t *testing.T) {
	s := New(config.DefaultVOD(), nil, slog.New(slog.NewTextHandler(io.Discard, nil)))
	now := s.Now()
	j := Job{ID: uuid.New(), Status: "processing", CreatedAt: now, UpdatedAt: now}
	s.Finish(&j, "done")
	v := s.View(j, nil)
	if v.ETA == nil || *v.ETA != 0 {
		t.Fatalf("done eta = %v, want 0", v.ETA)
	}
	s.Now = func() time.Time { return j.ResultExpiresAt.Add(time.Second) }
	expired := s.View(j, nil)
	if expired.Status != "expired" || expired.ETA != nil {
		t.Fatalf("expired view = %s eta=%v, want expired with null eta", expired.Status, expired.ETA)
	}
}
