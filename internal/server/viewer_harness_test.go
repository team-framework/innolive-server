//go:build viewer_harness

// TV 시청 송출(#576)의 실 브라우저 검증용 하니스. 로컬 서버를 띄우고 합성 카메라
// (ffmpeg testsrc2 H.264)를 발행한 뒤 시청 링크를 출력한다. 그 링크를 브라우저로
// 열어 영상이 재생되는지 본다. 블러는 bypass 모드라 원본이 그대로 지나간다.
//
//	VIEWER_HARNESS_SECONDS=120 go test -tags viewer_harness -run TestViewerHarness ./internal/server -v
package server

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"testing"
	"time"

	"inno-live-server/internal/metrics"
	"inno-live-server/internal/origin"
	"inno-live-server/internal/session"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
	"github.com/pion/webrtc/v4/pkg/media/h264reader"
)

func TestViewerHarness(t *testing.T) {
	seconds, _ := strconv.Atoi(os.Getenv("VIEWER_HARNESS_SECONDS"))
	if seconds <= 0 {
		seconds = 60
	}
	cfg := testServerConfig()
	cfg.HTTPAddr = "127.0.0.1:18576"
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	registry := metrics.New()
	manager, err := session.NewManager(cfg, logger, registry, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer manager.CloseAll()
	origins, err := origin.NewConfig(false, []string{"http://127.0.0.1:18576"})
	if err != nil {
		t.Fatal(err)
	}
	application := New(cfg, logger, registry, manager, nil, origins, nil, nil)
	listener, err := net.Listen("tcp", cfg.HTTPAddr)
	if err != nil {
		t.Fatal(err)
	}
	httpServer := &http.Server{Handler: application.Handler()}
	go func() { _ = httpServer.Serve(listener) }()
	defer httpServer.Close()

	live, ownerToken, err := manager.Create(nil)
	if err != nil {
		t.Fatal(err)
	}
	publish(t, manager, live.ID, ownerToken, time.Duration(seconds)*time.Second, func() {
		viewerToken, err := manager.IssueViewerToken(live.ID)
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("WATCH URL: http://127.0.0.1:18576/client/watch.html#session=%s&token=%s", live.ID, viewerToken)
	})
}

// publish는 testsrc2 H.264를 발행자 트랙으로 보내며 duration 동안 반복한다.
func publish(t *testing.T, manager *session.Manager, sessionID, ownerToken string, duration time.Duration, ready func()) {
	t.Helper()
	stream, err := exec.Command("ffmpeg", "-hide_banner", "-loglevel", "error",
		"-f", "lavfi", "-i", "testsrc2=s=1280x720:r=30", "-t", "10",
		"-c:v", "libx264", "-preset", "veryfast", "-profile:v", "baseline", "-g", "30", "-bf", "0",
		"-x264-params", "repeat-headers=1", "-f", "h264", "pipe:1").Output()
	if err != nil {
		t.Fatalf("generate camera stream: %v", err)
	}
	capability := webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}
	track, err := webrtc.NewTrackLocalStaticSample(capability, "camera", "harness")
	if err != nil {
		t.Fatal(err)
	}
	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	transceiver, err := client.AddTransceiverFromTrack(track, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionSendrecv})
	if err != nil {
		t.Fatal(err)
	}
	if err := transceiver.SetCodecPreferences([]webrtc.RTPCodecParameters{{RTPCodecCapability: capability, PayloadType: 102}}); err != nil {
		t.Fatal(err)
	}
	connected := make(chan struct{})
	var once sync.Once
	client.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(client)
	if err := client.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	answer, err := manager.CreateAnswer(sessionID, ownerToken, client.LocalDescription().SDP)
	if err != nil {
		t.Fatal(err)
	}
	if err := client.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("publisher did not connect")
	}
	ready()

	ctx, cancel := context.WithTimeout(context.Background(), duration)
	defer cancel()
	ticker := time.NewTicker(time.Second / 30)
	defer ticker.Stop()
	for ctx.Err() == nil {
		reader, err := h264reader.NewReader(bytes.NewReader(stream))
		if err != nil {
			t.Fatal(err)
		}
		var access []byte
		for ctx.Err() == nil {
			nal, err := reader.NextNAL()
			if errors.Is(err, io.EOF) {
				break
			}
			if err != nil {
				t.Fatal(err)
			}
			access = append(access, 0, 0, 0, 1)
			access = append(access, nal.Data...)
			// 슬라이스(1·5)가 오면 그 액세스 유닛을 한 프레임으로 보낸다.
			if nal.UnitType == h264reader.NalUnitTypeCodedSliceNonIdr || nal.UnitType == h264reader.NalUnitTypeCodedSliceIdr {
				<-ticker.C
				if err := track.WriteSample(media.Sample{Data: access, Duration: time.Second / 30}); err != nil {
					t.Fatal(err)
				}
				access = nil
			}
		}
	}
}
