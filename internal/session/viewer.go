package session

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"inno-live-server/internal/media"

	"github.com/pion/webrtc/v4"
)

// 시청 기기(TV) 송출(#576): 세션 소유자가 시청 전용 토큰을 받아 링크로 넘기면,
// 그 링크를 연 기기가 받기 전용 WebRTC로 블러 처리된 영상을 받는다. 시청 기기는
// 자기 H.264 인코더를 가지며 송출 대상 하나로 슬롯을 점유한다. 세션당 한 대이고,
// 새 시청 연결은 이전 연결을 대신한다(TV 새로고침 때 끊긴 연결이 자리를 쥐지 않게).

// ErrViewerTokenRequired는 시청 토큰이 발급되지 않았거나 틀린 경우다.
var ErrViewerTokenRequired = errors.New("viewer token is missing or invalid")

// ErrViewerCodecUnsupported는 시청 기기 offer에 받을 수 있는 H.264가 없는 경우다.
var ErrViewerCodecUnsupported = errors.New("viewer offer has no supported H.264 codec")

// viewerKey는 EgressFanout 안의 시청 인코더 키다. 세션당 한 대라 고정이다.
const viewerKey = "viewer"

// viewerConnectTimeout은 answer를 낸 뒤 연결되기까지 기다리는 시간이다. 그 안에
// 연결되지 않으면 슬롯과 인코더를 돌려준다.
var viewerConnectTimeout = 30 * time.Second

type viewerConn struct {
	pc      *webrtc.PeerConnection
	encoder *media.ViewerEncoder
	cancel  context.CancelFunc
	done    chan struct{}
}

// IssueViewerToken은 시청 전용 토큰을 새로 발급한다. 평문은 이 응답에서 한 번만
// 나가고 세션에는 다이제스트만 둔다. 다시 발급하면 이전 토큰은 무효가 되지만 이미
// 연결된 시청 기기는 끊지 않는다.
func (m *Manager) IssueViewerToken(id string) (string, error) {
	s, err := m.Get(id)
	if err != nil {
		return "", err
	}
	token, digest, err := newOwnerToken()
	if err != nil {
		return "", fmt.Errorf("generate viewer token: %w", err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return "", ErrNotFound
	}
	if s.AIProcessing == AIProcessingOnDevice {
		return "", ErrOnDeviceProcessing
	}
	s.viewerHash = digest
	s.hasViewerToken = true
	s.UpdatedAt = time.Now().UTC()
	return token, nil
}

// RevokeViewer는 시청 토큰을 무효로 하고 연결된 시청 기기를 끊는다.
func (m *Manager) RevokeViewer(id string) error {
	s, err := m.Get(id)
	if err != nil {
		return err
	}
	s.mu.Lock()
	s.viewerHash = [32]byte{}
	s.hasViewerToken = false
	viewer := s.detachViewerLocked()
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()
	viewer.close()
	return nil
}

// ConnectViewer는 시청 기기의 offer에 answer를 낸다. answer는 후보 수집을 마친 완성
// SDP라 시청 기기는 ICE 후보를 따로 주고받지 않는다.
func (m *Manager) ConnectViewer(id, token, offerSDP string) (Answer, error) {
	s, err := m.Get(id)
	if err != nil {
		return Answer{}, err
	}
	s.mu.Lock()
	switch {
	case s.closed:
		s.mu.Unlock()
		return Answer{}, ErrNotFound
	case !s.verifyViewerTokenLocked(token):
		s.mu.Unlock()
		return Answer{}, ErrViewerTokenRequired
	case s.AIProcessing == AIProcessingOnDevice:
		s.mu.Unlock()
		return Answer{}, ErrOnDeviceProcessing
	}
	// 이전 연결을 먼저 정리해 그 슬롯을 돌려받는다 — 교체에 자리가 하나 더 필요하지 않게.
	previous := s.detachViewerLocked()
	s.mu.Unlock()
	previous.close()

	profile, codec, err := viewerCodecFor(offerSDP)
	if err != nil {
		return Answer{}, err
	}
	lease, err := m.egressSlots.AcquireClaim(context.Background(), egressClaimFor(s))
	if err != nil {
		return Answer{}, err
	}
	m.publishEgressSlots()
	started := false
	defer func() {
		if !started {
			lease.Release()
			m.publishEgressSlots()
		}
	}()

	var serverICE []webrtc.ICEServer
	if m.cfg.AnnouncedIP == "" {
		serverICE = m.ice
	}
	pc, err := m.api.NewPeerConnection(webrtc.Configuration{ICEServers: serverICE})
	if err != nil {
		return Answer{}, fmt.Errorf("create viewer PeerConnection: %w", err)
	}
	defer func() {
		if !started {
			_ = pc.Close()
		}
	}()
	local, err := attachViewerTrack(pc, s.ID, offerSDP, codec)
	if err != nil {
		return Answer{}, err
	}
	answer, err := pc.CreateAnswer(nil)
	if err != nil {
		return Answer{}, fmt.Errorf("create viewer answer: %w", err)
	}
	gathered := webrtc.GatheringCompletePromise(pc)
	if err := pc.SetLocalDescription(answer); err != nil {
		return Answer{}, fmt.Errorf("set viewer local answer: %w", err)
	}
	<-gathered
	description := pc.LocalDescription()
	if description == nil {
		return Answer{}, errors.New("viewer local answer is missing")
	}

	encoder := media.NewViewerEncoder(m.cfg.FFmpegPath, m.logger.With("session_id", id, "role", "viewer"), m.metrics, media.TranscoderOptions{
		Gate:               m.spawnGate,
		EncoderThreads:     m.cfg.FFmpegEncoderThreads,
		WireFormat:         m.cfg.AIWireFormat,
		EgressVideoEncoder: m.cfg.EgressVideoEncoder,
	}, profile, lease.Device(), local)

	s.mu.Lock()
	if s.closed || !s.verifyViewerTokenLocked(token) {
		s.mu.Unlock()
		return Answer{}, ErrNotFound
	}
	// 잠금을 놓은 사이 다른 시청 연결이 들어왔으면 그것도 이 연결이 대신한다.
	replaced := s.detachViewerLocked()
	ctx, cancel := context.WithCancel(s.baseCtx)
	viewer := &viewerConn{pc: pc, encoder: encoder, cancel: cancel, done: make(chan struct{})}
	s.viewer = viewer
	s.egressFanout.AddViewer(viewerKey, encoder)
	s.UpdatedAt = time.Now().UTC()
	s.mu.Unlock()
	replaced.close()
	started = true

	connected := make(chan struct{})
	var connectedOnce sync.Once
	pc.OnConnectionStateChange(func(state webrtc.PeerConnectionState) {
		switch state {
		case webrtc.PeerConnectionStateConnected:
			connectedOnce.Do(func() { close(connected) })
		case webrtc.PeerConnectionStateFailed, webrtc.PeerConnectionStateClosed:
			cancel()
		}
	})
	go func() {
		defer close(viewer.done)
		defer func() {
			s.egressFanout.RemoveViewerIf(viewerKey, encoder)
			s.mu.Lock()
			if s.viewer == viewer {
				s.viewer = nil
			}
			s.mu.Unlock()
			_ = pc.Close()
			lease.Release()
			m.publishEgressSlots()
			m.logger.Info("viewer disconnected", "session_id", id)
		}()
		go func() {
			select {
			case <-connected:
			case <-ctx.Done():
			case <-time.After(viewerConnectTimeout):
				m.logger.Warn("viewer did not connect in time", "session_id", id)
				cancel()
			}
		}()
		encoder.Run(ctx)
	}()
	m.logger.Info("viewer connected", "session_id", id, "profile", profile, "nvenc_device", lease.Device(),
		"egress_slots_used", m.egressSlots.Used())
	return Answer{SessionID: id, Type: "answer", SDP: description.SDP}, nil
}

// detachViewerLocked는 현재 시청 연결을 세션에서 떼어 돌려준다. 닫기는 호출자가
// 잠금 밖에서 close로 한다. s.mu를 쥐고 불러야 한다.
func (s *Session) detachViewerLocked() *viewerConn {
	viewer := s.viewer
	s.viewer = nil
	return viewer
}

// close는 시청 연결을 끊고 인코더·슬롯 정리가 끝날 때까지 기다린다. nil이면 아무
// 일도 없다.
func (v *viewerConn) close() {
	if v == nil {
		return
	}
	v.cancel()
	<-v.done
}

func (s *Session) verifyViewerTokenLocked(presented string) bool {
	if !s.hasViewerToken || presented == "" {
		return false
	}
	got := sha256.Sum256([]byte(presented))
	return subtle.ConstantTimeCompare(got[:], s.viewerHash[:]) == 1
}

// viewerProfilePreference는 시청 기기 offer에서 고를 H.264 프로파일 순서다. 키는
// profile-level-id 앞 2바이트(profile_idc + 제약 플래그)다. pion은 이 2바이트로만
// 코덱을 맞추므로 기본 등록 코덱(42001f·42e01f·4d001f·64001f)과 정확히 같은
// 앞자리만 고른다 — 640c(Constrained High) 같은 부분 일치는 협상 뒤 RTP가 버려진다.
var viewerProfilePreference = []struct {
	prefix  string
	profile media.ViewerProfile
}{
	{"6400", media.ViewerProfileHigh},
	{"4d00", media.ViewerProfileMain},
	{"42e0", media.ViewerProfileBaseline},
	{"4200", media.ViewerProfileBaseline},
}

// viewerCodecFor는 offer에서 시청 인코더 프로파일과 그에 맞는 코덱을 고른다.
func viewerCodecFor(offerSDP string) (media.ViewerProfile, webrtc.RTPCodecParameters, error) {
	candidates, err := offeredVideoCodecs(offerSDP)
	if err != nil {
		return "", webrtc.RTPCodecParameters{}, fmt.Errorf("%w: %v", ErrViewerCodecUnsupported, err)
	}
	for _, preference := range viewerProfilePreference {
		for _, candidate := range candidates {
			if candidate.codec != media.VideoCodecH264 {
				continue
			}
			fmtp := strings.ToLower(candidate.parameters.SDPFmtpLine)
			if !strings.Contains(fmtp, "packetization-mode=1") {
				continue
			}
			if strings.Contains(fmtp, "profile-level-id="+preference.prefix) {
				return preference.profile, candidate.parameters, nil
			}
		}
	}
	return "", webrtc.RTPCodecParameters{}, ErrViewerCodecUnsupported
}

// attachViewerTrack은 offer를 적용하고 고른 코덱으로 보낼 트랙을 붙인다.
func attachViewerTrack(pc *webrtc.PeerConnection, sessionID, offerSDP string, codec webrtc.RTPCodecParameters) (*webrtc.TrackLocalStaticSample, error) {
	if err := pc.SetRemoteDescription(webrtc.SessionDescription{Type: webrtc.SDPTypeOffer, SDP: offerSDP}); err != nil {
		return nil, fmt.Errorf("set viewer remote offer: %w", err)
	}
	transceiver := firstVideoTransceiver(pc)
	if transceiver == nil {
		return nil, ErrViewerCodecUnsupported
	}
	if err := transceiver.SetCodecPreferences([]webrtc.RTPCodecParameters{codec}); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrViewerCodecUnsupported, err)
	}
	local, err := webrtc.NewTrackLocalStaticSample(codec.RTPCodecCapability, "viewer-video", sessionID)
	if err != nil {
		return nil, fmt.Errorf("create viewer video track: %w", err)
	}
	sender, err := pc.AddTrack(local)
	if err != nil {
		return nil, fmt.Errorf("add viewer video track: %w", err)
	}
	go drainRTCP(sender)
	return local, nil
}
