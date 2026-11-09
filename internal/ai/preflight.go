package ai

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"strings"
	"sync"
	"time"

	aiv1 "inno-live-server/api/gen/aiv1"
)

// preflightDim은 합성 프로브 프레임의 기본 한 변 길이다. 내용은 상관없지만
// 크기는 AI 서버가 받아들이는 값이어야 한다 — innolive-ai는 들어온 프레임을
// B1-640 파이프라인 기준으로 검증하고 너무 작은 이미지는 DECODE_FAILED로
// 거부하므로, 프로브도 640으로 맞춘다.
//
// 디코더 핀이 켜져 있으면 프로브는 그 대신 핀 장변만큼 커진다 —
// probeDimension을 보라. 핀이 AI의 MAX_LONG_EDGE보다 크면 AI가 모든 세션의
// 모든 프레임을 거부하고, fail-closed가 그것을 영구 블랙아웃으로 바꾼다.
// 640으로만 프로브하면 그 조합이 조용히 부팅된다(#122).
const preflightDim = 640

// probeDimension은 프로브 한 변의 길이를 고른다. 핀 장변짜리 정사각형은
// 파이프라인이 만들어낼 수 있는 최악의 경우이므로(실제 프레임은 한 변만 그
// 길이다), 이 값으로 보내면 장변 제한과 픽셀 수 제한을 동시에 최대로 시험한다.
func probeDimension(pinLongEdge int) int {
	if pinLongEdge > 0 {
		return pinLongEdge
	}
	return preflightDim
}

// Preflight는 사용자 세션이 하나라도 돌기 전에 모든 AI worker를 상대로
// ProcessVideo 왕복 전체를 검증한다. 각 target에 wireFormat에 맞는 합성 프레임을
// 하나씩 보내고, worker가 timestamp를 되돌려주고 status_message=="success"(대소문자
// 무시)를 반환하며 비어 있지 않은 data를 보낼 것을 요구한다 — Processor.ProcessImage가
// 프레임마다 강제하는 것과 같은 계약이다. 이로써 조용하고 영구적인 세션별 블랙아웃
// (예: raw 기본값에 JPEG만 받는 PIL/OpenCV AI 서버가 물린 경우)이 시끄러운 부팅
// 실패로 바뀐다. 겸해서 실제 모델의 첫 추론 JIT 비용을 미리 치르는 warmup 호출
// 역할도 한다. target별 deadline은 timeout에서 가져오며, 첫 추론 warmup을 흡수할 수
// 있도록 정상 상태의 AI_GRPC_TIMEOUT과 의도적으로 분리했다.
// 합성 전용 워커는 합성 모드로 확인한다. 합성은 블러와 다른 경로로 처리되어
// 블러 프로브만으로는 합성 경로가 막힌 워커를 걸러내지 못한다(P1-28).
//
// 워커는 서로 독립이라 함께 확인한다. 하나씩 기다리면 워커 수만큼 기동과 배포
// 헬스 대기가 길어진다(P1-27). 오류는 target 순서대로 모은다.
func (p *Pool) Preflight(ctx context.Context, wireFormat string, timeout time.Duration, pinLongEdge int) error {
	clients := p.Clients()
	results := make([]error, len(clients))
	var wg sync.WaitGroup
	for index, client := range clients {
		wg.Add(1)
		go func() {
			defer wg.Done()
			callCtx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			if err := client.Preflight(callCtx, wireFormat, pinLongEdge, p.ServesFaceSwap(client.Address())); err != nil {
				results[index] = fmt.Errorf("%s: %w", client.Address(), err)
			}
		}()
	}
	wg.Wait()
	var errs []error
	for _, err := range results {
		if err != nil {
			errs = append(errs, err)
		}
	}
	if len(errs) > 0 {
		return fmt.Errorf("AI preflight failed on %d/%d target(s): %w", len(errs), len(clients), errors.Join(errs...))
	}
	return nil
}

// Preflight는 이 worker를 상대로 합성 ProcessVideo 왕복을 한 번 수행한다.
// deadline은 호출자가 ctx로 정한다. faceSwap이면 얼굴 합성 모드로 보낸다 —
// 합성 전용 워커만 그렇게 확인한다. 블러 워커에 보내면 합성 모델을 CPU로
// 지연 로드한다.
func (c *Client) Preflight(ctx context.Context, wireFormat string, pinLongEdge int, faceSwap bool) error {
	// 프로브의 실패는 프로브가 직접 판정한다. 고장 신호로 다시 알리지 않는다.
	ctx = withProbe(ctx)
	dim := probeDimension(pinLongEdge)
	const timestamp int64 = 1
	request := &aiv1.VideoChunk{
		Timestamp: timestamp,
		SessionId: "preflight",
	}
	if faceSwap {
		request.AnonymizationMode = aiv1.FaceAnonymizationMode_FACE_ANONYMIZATION_MODE_FACE_SWAP
	}
	switch wireFormat {
	case "raw":
		request.Data = syntheticRawFrame(dim)
		request.Width = uint32(dim)
		request.Height = uint32(dim)
		request.PixFmt = "yuv420p"
	default:
		data, err := syntheticFrame(dim)
		if err != nil {
			return err
		}
		request.Data = data
	}
	stream, err := c.client.ProcessVideo(ctx)
	if err != nil {
		return fmt.Errorf("open preflight stream: %w", err)
	}
	if err := stream.Send(request); err != nil {
		return fmt.Errorf("send preflight frame: %w", err)
	}
	response, err := stream.Recv()
	if err != nil {
		return fmt.Errorf("receive preflight response: %w", err)
	}
	_ = stream.CloseSend()
	if response.GetTimestamp() != timestamp {
		return fmt.Errorf("preflight timestamp not echoed: sent=%d received=%d (the AI server must echo the request timestamp unmodified)", timestamp, response.GetTimestamp())
	}
	if response.GetErrorCode() != "" {
		return fmt.Errorf("preflight failed: error_code=%s error_message=%q", response.GetErrorCode(), response.GetErrorMessage())
	}
	if !strings.EqualFold(response.GetStatusMessage(), "success") {
		return fmt.Errorf("preflight status=%q, want \"success\"", response.GetStatusMessage())
	}
	if len(response.GetData()) == 0 {
		return errors.New("preflight response returned an empty frame")
	}
	return nil
}

// syntheticFrame은 최소한의 회색조 JPEG 프로브 프레임을 만든다.
func syntheticFrame(dim int) ([]byte, error) {
	var encoded bytes.Buffer
	if err := jpeg.Encode(&encoded, image.NewGray(image.Rect(0, 0, dim, dim)), &jpeg.Options{Quality: 75}); err != nil {
		return nil, fmt.Errorf("encode preflight jpeg: %w", err)
	}
	return encoded.Bytes(), nil
}

// syntheticRawFrame은 raw wire 포맷용 회색조 yuv420p 프로브 프레임을 만든다.
// Y 평면은 0x10, 크로마(U·V)는 0x80으로 채운 중립 회색이다. dim은 config가
// 짝수 해상도만 허용하므로 항상 짝수라 크로마 평면이 딱 맞아떨어진다.
func syntheticRawFrame(dim int) []byte {
	size := dim*dim + 2*((dim+1)/2)*((dim+1)/2)
	buffer := make([]byte, size)
	luma := dim * dim
	for i := 0; i < luma; i++ {
		buffer[i] = 0x10
	}
	for i := luma; i < size; i++ {
		buffer[i] = 0x80
	}
	return buffer
}
