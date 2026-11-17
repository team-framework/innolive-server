package media

import (
	"slices"
	"strings"
	"testing"

	"inno-live-server/internal/config"
	"inno-live-server/internal/metrics"
)

// 처리 프레임은 송출 대상과 시청 인코더 모두로 간다(#576). 시청 인코더를 떼면 더는
// 받지 않고, 송출 대상은 그대로 받는다.
func TestEgressFanoutDeliversToViewer(t *testing.T) {
	registry := metrics.New()
	fanout := NewEgressFanout()
	youtube := newFanoutSink(registry)
	fanout.Add("youtube", youtube)
	viewer := NewViewerEncoder("ffmpeg", testLogger(), registry, TranscoderOptions{}, ViewerProfileHigh, -1, nil)
	fanout.AddViewer("viewer", viewer)

	runOneFrame(t, fanout, registry)
	if len(viewer.input) != 1 || len(youtube.input) != 1 {
		t.Fatalf("viewer=%d youtube=%d frames, want 1 each", len(viewer.input), len(youtube.input))
	}

	if fanout.RemoveViewerIf("viewer", NewViewerEncoder("ffmpeg", testLogger(), registry, TranscoderOptions{}, ViewerProfileHigh, -1, nil)) {
		t.Fatal("RemoveViewerIf removed a viewer it did not expect")
	}
	if !fanout.RemoveViewerIf("viewer", viewer) {
		t.Fatal("RemoveViewerIf did not remove the installed viewer")
	}
	runOneFrame(t, fanout, registry)
	if len(viewer.input) != 1 || len(youtube.input) != 2 {
		t.Fatalf("after removal viewer=%d youtube=%d frames, want 1 and 2", len(viewer.input), len(youtube.input))
	}
}

// 시청 인코더 큐는 막히지 않고 가장 오래된 프레임을 버린다 — AI 경로를 붙잡으면 안 된다.
func TestViewerEnqueueKeepsLatestFrames(t *testing.T) {
	viewer := NewViewerEncoder("ffmpeg", testLogger(), metrics.New(), TranscoderOptions{}, ViewerProfileHigh, -1, nil)
	for timestamp := range uint32(5) {
		viewer.Enqueue(frame{timestamp: timestamp})
	}
	var got []uint32
	for len(viewer.input) > 0 {
		got = append(got, (<-viewer.input).timestamp)
	}
	if !slices.Equal(got, []uint32{3, 4}) {
		t.Fatalf("queued timestamps = %v, want [3 4]", got)
	}
}

// 시청 인코더 인자: 협상 프로파일·해상도별 bitrate·카드 지정. 반환 인코더 인자는
// 시청 설정이 없으면 바뀌지 않는다.
func TestViewerEncoderArguments(t *testing.T) {
	x264 := NewViewerEncoder("ffmpeg", testLogger(), metrics.New(), TranscoderOptions{}, ViewerProfileMain, 1, nil).transcoder
	arguments := strings.Join(x264.viewerEncoderArguments(1080, 1920), " ")
	for _, want := range []string{"-c:v libx264", "-profile:v main", "-b:v 8M", "-maxrate 8M", "-g 30", "-bf 0", "aud=1"} {
		if !strings.Contains(arguments, want) {
			t.Fatalf("x264 viewer arguments %q missing %q", arguments, want)
		}
	}
	if strings.Contains(arguments, "-gpu") {
		t.Fatalf("x264 viewer arguments must not pick a GPU: %q", arguments)
	}

	nvenc := NewViewerEncoder("ffmpeg", testLogger(), metrics.New(), TranscoderOptions{EgressVideoEncoder: config.EgressVideoEncoderNVENC}, ViewerProfileHigh, 1, nil).transcoder
	arguments = strings.Join(nvenc.viewerEncoderArguments(720, 1280), " ")
	for _, want := range []string{"-c:v h264_nvenc", "-gpu 1", "-profile:v high", "-b:v 4M", "-aud 1", "-g 30", "-bf 0"} {
		if !strings.Contains(arguments, want) {
			t.Fatalf("NVENC viewer arguments %q missing %q", arguments, want)
		}
	}
	unassigned := NewViewerEncoder("ffmpeg", testLogger(), metrics.New(), TranscoderOptions{EgressVideoEncoder: config.EgressVideoEncoderNVENC}, ViewerProfileHigh, -1, nil).transcoder
	if arguments := strings.Join(unassigned.viewerEncoderArguments(720, 1280), " "); strings.Contains(arguments, "-gpu") {
		t.Fatalf("NVENC without a card must not pass -gpu: %q", arguments)
	}
}
