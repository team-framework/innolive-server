package session

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"inno-live-server/internal/media"

	"github.com/google/uuid"
	"github.com/pion/webrtc/v4"
)

// newViewerClient는 영상을 받기만 하는 시청 기기(TV 브라우저 흉내)다. fmtps가 비면
// pion 기본 코덱(High·Main·Baseline H.264 포함)을 그대로 제안한다.
func newViewerClient(t *testing.T, fmtps ...string) *webrtc.PeerConnection {
	t.Helper()
	engine := &webrtc.MediaEngine{}
	if len(fmtps) == 0 {
		if err := engine.RegisterDefaultCodecs(); err != nil {
			t.Fatal(err)
		}
	}
	for index, fmtp := range fmtps {
		if err := engine.RegisterCodec(webrtc.RTPCodecParameters{
			RTPCodecCapability: webrtc.RTPCodecCapability{MimeType: webrtc.MimeTypeH264, ClockRate: 90000, SDPFmtpLine: fmtp},
			PayloadType:        webrtc.PayloadType(102 + index),
		}, webrtc.RTPCodecTypeVideo); err != nil {
			t.Fatal(err)
		}
	}
	client, err := webrtc.NewAPI(webrtc.WithMediaEngine(engine)).NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
	return client
}

func viewerOffer(t *testing.T, client *webrtc.PeerConnection) string {
	t.Helper()
	offer, err := client.CreateOffer(nil)
	if err != nil {
		t.Fatal(err)
	}
	gathered := webrtc.GatheringCompletePromise(client)
	if err := client.SetLocalDescription(offer); err != nil {
		t.Fatal(err)
	}
	<-gathered
	return client.LocalDescription().SDP
}

// connectViewerClient는 시청 기기를 붙이고 ICE·DTLS 연결까지 기다린다.
func connectViewerClient(t *testing.T, manager *Manager, sessionID, token string, client *webrtc.PeerConnection) Answer {
	t.Helper()
	connected := make(chan struct{})
	var once sync.Once
	client.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		if state == webrtc.PeerConnectionStateConnected {
			once.Do(func() { close(connected) })
		}
	})
	answer, err := manager.ConnectViewer(sessionID, token, viewerOffer(t, client))
	if err != nil {
		t.Fatalf("ConnectViewer() error = %v", err)
	}
	if err := client.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeAnswer, SDP: answer.SDP}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-connected:
	case <-time.After(10 * time.Second):
		t.Fatal("viewer client did not connect")
	}
	return answer
}

func waitEgressSlotsUsed(t *testing.T, manager *Manager, want int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for manager.egressSlots.Used() != want {
		if time.Now().After(deadline) {
			t.Fatalf("egress slots used = %d, want %d", manager.egressSlots.Used(), want)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// TestViewerConnectsWithHighProfileAndReleasesSlotOnClose: 시청 토큰으로 붙은 기기는
// High 프로파일로 협상하고 송출 슬롯 하나를 점유하며, 세션이 끝나면 연결·인코더·
// 슬롯이 함께 정리된다.
func TestViewerConnectsWithHighProfileAndReleasesSlotOnClose(t *testing.T) {
	manager := newTestManager(t, 0)
	manager.egressSlots = media.NewEgressSlotBudget(2, 0)
	liveSession, _, err := manager.Create(nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.IssueViewerToken(liveSession.ID)
	if err != nil {
		t.Fatal(err)
	}

	answer := connectViewerClient(t, manager, liveSession.ID, token, newViewerClient(t))
	if !strings.Contains(answer.SDP, "profile-level-id=64001f") || strings.Contains(answer.SDP, "profile-level-id=42e01f") {
		t.Fatalf("answer did not pick only High profile:\n%s", answer.SDP)
	}
	if !strings.Contains(answer.SDP, "a=sendonly") {
		t.Fatalf("answer should send video only:\n%s", answer.SDP)
	}
	waitEgressSlotsUsed(t, manager, 1)
	if viewers := liveSession.egressFanout.Viewers(); len(viewers) != 1 {
		t.Fatalf("fanout viewers = %d, want 1", len(viewers))
	}

	if err := manager.Delete(liveSession.ID, "test"); err != nil {
		t.Fatal(err)
	}
	waitEgressSlotsUsed(t, manager, 0)
	if viewers := liveSession.egressFanout.Viewers(); len(viewers) != 0 {
		t.Fatalf("fanout viewers after close = %d, want 0", len(viewers))
	}
}

// TestViewerReplacesPreviousConnection: TV를 새로고침하면 새 연결이 이전 연결을
// 대신한다. 자리는 하나만 쓴다.
func TestViewerReplacesPreviousConnection(t *testing.T) {
	manager := newTestManager(t, 0)
	manager.egressSlots = media.NewEgressSlotBudget(1, 0)
	liveSession, _, err := manager.Create(nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.IssueViewerToken(liveSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	connectViewerClient(t, manager, liveSession.ID, token, newViewerClient(t))
	first := liveSession.egressFanout.Viewers()[0]

	connectViewerClient(t, manager, liveSession.ID, token, newViewerClient(t))
	waitEgressSlotsUsed(t, manager, 1)
	viewers := liveSession.egressFanout.Viewers()
	if len(viewers) != 1 || viewers[0] == first {
		t.Fatalf("viewers = %v, want only the replacing encoder", viewers)
	}
}

// TestViewerRejectsMissingOrRevokedToken: 토큰이 없거나 틀리거나 회수됐으면 붙지
// 못하고 자리도 잡지 않는다. 회수하면 연결된 기기도 끊긴다.
func TestViewerRejectsMissingOrRevokedToken(t *testing.T) {
	manager := newTestManager(t, 0)
	manager.egressSlots = media.NewEgressSlotBudget(1, 0)
	liveSession, ownerToken, err := manager.Create(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ConnectViewer(liveSession.ID, "", viewerOffer(t, newViewerClient(t))); !errors.Is(err, ErrViewerTokenRequired) {
		t.Fatalf("ConnectViewer() before issue error = %v, want ErrViewerTokenRequired", err)
	}
	token, err := manager.IssueViewerToken(liveSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	// 소유자 토큰은 시청 토큰을 대신하지 않는다.
	if _, err := manager.ConnectViewer(liveSession.ID, ownerToken, viewerOffer(t, newViewerClient(t))); !errors.Is(err, ErrViewerTokenRequired) {
		t.Fatalf("ConnectViewer() with owner token error = %v, want ErrViewerTokenRequired", err)
	}
	waitEgressSlotsUsed(t, manager, 0)

	connectViewerClient(t, manager, liveSession.ID, token, newViewerClient(t))
	waitEgressSlotsUsed(t, manager, 1)
	if err := manager.RevokeViewer(liveSession.ID); err != nil {
		t.Fatal(err)
	}
	waitEgressSlotsUsed(t, manager, 0)
	if _, err := manager.ConnectViewer(liveSession.ID, token, viewerOffer(t, newViewerClient(t))); !errors.Is(err, ErrViewerTokenRequired) {
		t.Fatalf("ConnectViewer() after revoke error = %v, want ErrViewerTokenRequired", err)
	}
}

// TestViewerRejectedWhenSlotsFull: 송출 자리가 없으면 시청 연결도 만석으로 거절된다.
func TestViewerRejectedWhenSlotsFull(t *testing.T) {
	manager := newTestManager(t, 0)
	manager.egressSlots = media.NewEgressSlotBudget(1, 0)
	held, err := manager.egressSlots.AcquireClaim(t.Context(), media.EgressClaim{Owner: "other-session"})
	if err != nil {
		t.Fatal(err)
	}
	defer held.Release()
	liveSession, _, err := manager.Create(nil)
	if err != nil {
		t.Fatal(err)
	}
	token, err := manager.IssueViewerToken(liveSession.ID)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.ConnectViewer(liveSession.ID, token, viewerOffer(t, newViewerClient(t))); !errors.Is(err, media.ErrEgressSlotsExhausted) {
		t.Fatalf("ConnectViewer() error = %v, want ErrEgressSlotsExhausted", err)
	}
	if viewers := liveSession.egressFanout.Viewers(); len(viewers) != 0 {
		t.Fatalf("fanout viewers = %d, want 0", len(viewers))
	}
}

// TestViewerTokenRejectedForOnDeviceSession: 온디바이스 세션은 서버에 영상이 없다.
func TestViewerTokenRejectedForOnDeviceSession(t *testing.T) {
	manager := newTestManager(t, 0)
	liveSession, _, err := manager.CreateForUserWithAIProcessing(uuid.New(), DefaultProvider, AIProcessingOnDevice, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := manager.IssueViewerToken(liveSession.ID); !errors.Is(err, ErrOnDeviceProcessing) {
		t.Fatalf("IssueViewerToken() error = %v, want ErrOnDeviceProcessing", err)
	}
}

// TestViewerCodecPreference: High > Main > Baseline 순으로 고르고, pion이 부분
// 일치로 받아 RTP를 버리는 Constrained High(640c)는 고르지 않는다.
func TestViewerCodecPreference(t *testing.T) {
	cases := []struct {
		name    string
		fmtps   []string
		want    media.ViewerProfile
		wantErr bool
	}{
		{"high over baseline", []string{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=64001f"}, media.ViewerProfileHigh, false},
		{"main over baseline", []string{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f", "level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=4d001f"}, media.ViewerProfileMain, false},
		{"baseline only", []string{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=42e01f"}, media.ViewerProfileBaseline, false},
		{"constrained high only", []string{"level-asymmetry-allowed=1;packetization-mode=1;profile-level-id=640c1f"}, "", true},
		{"packetization mode 0 only", []string{"level-asymmetry-allowed=1;packetization-mode=0;profile-level-id=64001f"}, "", true},
	}
	for _, testCase := range cases {
		t.Run(testCase.name, func(t *testing.T) {
			profile, _, err := viewerCodecFor(viewerOffer(t, newViewerClient(t, testCase.fmtps...)))
			if testCase.wantErr {
				if !errors.Is(err, ErrViewerCodecUnsupported) {
					t.Fatalf("viewerCodecFor() error = %v, want ErrViewerCodecUnsupported", err)
				}
				return
			}
			if err != nil || profile != testCase.want {
				t.Fatalf("viewerCodecFor() = %q, %v; want %q", profile, err, testCase.want)
			}
		})
	}
}

// TestHandoffKeepsViewerToken: 서버 교체 배포(#517)로 넘겨받은 세션에서도 같은 시청
// 링크로 다시 붙는다. 토큰을 발급하지 않은 세션은 넘겨받아도 시청을 받지 않는다.
func TestHandoffKeepsViewerToken(t *testing.T) {
	old, _, _ := newHandoffTestManager(t, time.Minute)
	fresh, _, _ := newHandoffTestManager(t, time.Minute)
	s, _ := liveSessionForHandoff(t, old)
	token, err := old.IssueViewerToken(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	snapshot, err := old.ExportSession(s.ID)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(snapshot.ViewerHash, token) || snapshot.ViewerHash == "" {
		t.Fatal("snapshot must carry the viewer token digest, not the token")
	}
	if err := fresh.ImportSession(snapshot, true); err != nil {
		t.Fatal(err)
	}
	connectViewerClient(t, fresh, s.ID, token, newViewerClient(t))

	plain, _ := liveSessionForHandoff(t, old)
	snapshot, err = old.ExportSession(plain.ID)
	if err != nil {
		t.Fatal(err)
	}
	if err := fresh.ImportSession(snapshot, true); err != nil {
		t.Fatal(err)
	}
	if _, err := fresh.ConnectViewer(plain.ID, token, viewerOffer(t, newViewerClient(t))); !errors.Is(err, ErrViewerTokenRequired) {
		t.Fatalf("ConnectViewer() without issued token error = %v, want ErrViewerTokenRequired", err)
	}
}
