package ai

import (
	"context"
	"io"
	"sync"
	"testing"
	"time"

	aiv1 "inno-live-server/api/gen/aiv1"

	"google.golang.org/grpc"
)

// modeAIServer는 받은 프레임의 합성 모드를 기록한다. swapFails면 합성 모드
// 프레임에만 실패를 보고한다 — 블러 경로는 살아 있고 합성 경로만 막힌 워커다.
type modeAIServer struct {
	aiv1.UnimplementedAiProcessorServer
	swapFails bool

	mu    sync.Mutex
	modes []aiv1.FaceAnonymizationMode
}

func (s *modeAIServer) ProcessVideo(stream grpc.BidiStreamingServer[aiv1.VideoChunk, aiv1.ProcessedVideoChunk]) error {
	for {
		request, err := stream.Recv()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.modes = append(s.modes, request.GetAnonymizationMode())
		s.mu.Unlock()
		response := &aiv1.ProcessedVideoChunk{Timestamp: request.Timestamp, Data: request.Data, StatusMessage: "success"}
		if s.swapFails && request.GetAnonymizationMode() == aiv1.FaceAnonymizationMode_FACE_ANONYMIZATION_MODE_FACE_SWAP {
			response = &aiv1.ProcessedVideoChunk{Timestamp: request.Timestamp, ErrorCode: "MOSAIC_FAILED", ErrorMessage: "server-side mosaic composition failed"}
		}
		if err := stream.Send(response); err != nil {
			return err
		}
	}
}

func (s *modeAIServer) receivedModes() []aiv1.FaceAnonymizationMode {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]aiv1.FaceAnonymizationMode(nil), s.modes...)
}

func modeClient(t *testing.T, server *modeAIServer, address string) *Client {
	t.Helper()
	client := preflightClient(t, server)
	client.address = address
	return client
}

// 합성 전용 워커는 합성 모드로, 블러 워커는 블러 모드로 프로브한다(P1-28). 블러
// 워커에 합성 모드를 보내면 합성 모델을 CPU로 지연 로드한다.
func TestPoolPreflightProbesFaceSwapTargetsInFaceSwapMode(t *testing.T) {
	blur, swap := &modeAIServer{}, &modeAIServer{}
	pool := &Pool{clients: []*Client{modeClient(t, blur, "blur:1"), modeClient(t, swap, "swap:1")}}
	if err := pool.SetFaceSwapTargets([]string{"swap:1"}); err != nil {
		t.Fatal(err)
	}

	if err := pool.Preflight(context.Background(), "jpeg", time.Second, 0); err != nil {
		t.Fatalf("Pool.Preflight() error = %v", err)
	}
	if got := blur.receivedModes(); len(got) != 1 || got[0] != aiv1.FaceAnonymizationMode_FACE_ANONYMIZATION_MODE_BLUR {
		t.Fatalf("blur target probe modes = %v, want [BLUR]", got)
	}
	if got := swap.receivedModes(); len(got) != 1 || got[0] != aiv1.FaceAnonymizationMode_FACE_ANONYMIZATION_MODE_FACE_SWAP {
		t.Fatalf("face swap target probe modes = %v, want [FACE_SWAP]", got)
	}
}

// 합성 전용 워커를 정하지 않은 배포는 모든 워커를 기존처럼 블러 모드로 프로브한다.
func TestPoolPreflightProbesBlurWithoutFaceSwapTargets(t *testing.T) {
	first, second := &modeAIServer{swapFails: true}, &modeAIServer{swapFails: true}
	pool := &Pool{clients: []*Client{modeClient(t, first, "a:1"), modeClient(t, second, "b:1")}}

	if err := pool.Preflight(context.Background(), "jpeg", time.Second, 0); err != nil {
		t.Fatalf("Pool.Preflight() error = %v, want blur probes to pass", err)
	}
	for _, server := range []*modeAIServer{first, second} {
		if got := server.receivedModes(); len(got) != 1 || got[0] != aiv1.FaceAnonymizationMode_FACE_ANONYMIZATION_MODE_BLUR {
			t.Fatalf("probe modes = %v, want [BLUR]", got)
		}
	}
}

// 블러는 되고 합성만 막힌 합성 워커는 준비 상태에서 빠진다. 블러 모드로만 보면
// 준비로 남아 합성 세션이 그 워커로 배정된다.
func TestReadinessMonitorMarksFaceSwapTargetUnreadyWhenSwapFails(t *testing.T) {
	blur, swap := &modeAIServer{swapFails: true}, &modeAIServer{swapFails: true}
	pool := &Pool{clients: []*Client{modeClient(t, blur, "blur:1"), modeClient(t, swap, "swap:1")}}
	if err := pool.SetFaceSwapTargets([]string{"swap:1"}); err != nil {
		t.Fatal(err)
	}

	spy := newReadySpy()
	testMonitor(pool, spy, time.Hour).probe(context.Background())

	states, _ := spy.snapshot()
	if !states["blur:1"] {
		t.Error("blur target ready = false, want true")
	}
	if states["swap:1"] {
		t.Error("face swap target ready = true, want false while its face swap path fails")
	}
	if pool.HasReadyTarget(true) {
		t.Error("HasReadyTarget(face swap) = true, want false")
	}
}
