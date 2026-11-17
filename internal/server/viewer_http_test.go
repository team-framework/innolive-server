package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/pion/webrtc/v4"
)

func recvonlyViewerOffer(t *testing.T) string {
	t.Helper()
	client, err := webrtc.NewPeerConnection(webrtc.Configuration{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	if _, err := client.AddTransceiverFromKind(webrtc.RTPCodecTypeVideo, webrtc.RTPTransceiverInit{Direction: webrtc.RTPTransceiverDirectionRecvonly}); err != nil {
		t.Fatal(err)
	}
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

func postViewerOffer(t *testing.T, baseURL, sessionID string, body any) (*http.Response, map[string]any) {
	t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	response := mustRequest(t, http.MethodPost, baseURL+"/viewer/sessions/"+sessionID+"/offer", bytes.NewReader(data), http.Header{"Content-Type": []string{"application/json"}})
	defer response.Body.Close()
	var payload map[string]any
	mustDecode(t, response.Body, &payload)
	return response, payload
}

// TestViewerTokenRequiresSessionOwner: 시청 토큰은 세션 소유자만 받는다.
func TestViewerTokenRequiresSessionOwner(t *testing.T) {
	application, _ := newTestApplication(t)
	httpServer := httptest.NewServer(application.Handler())
	defer httpServer.Close()
	created, ownerToken := createTestSession(t, httpServer.URL, nil)
	path := httpServer.URL + "/sessions/" + created.SessionID + "/viewer-token"

	response := mustRequest(t, http.MethodPost, path, nil, nil)
	response.Body.Close()
	if response.StatusCode != http.StatusUnauthorized {
		t.Fatalf("without owner token status = %d, want 401", response.StatusCode)
	}
	response = mustRequest(t, http.MethodPost, path, nil, bearer("wrong-token"))
	response.Body.Close()
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("with wrong owner token status = %d, want 403", response.StatusCode)
	}
	response = mustRequest(t, http.MethodPost, path, nil, bearer(ownerToken))
	defer response.Body.Close()
	var payload struct {
		ViewerToken string `json:"viewer_token"`
	}
	mustDecode(t, response.Body, &payload)
	if response.StatusCode != http.StatusCreated || payload.ViewerToken == "" || payload.ViewerToken == ownerToken {
		t.Fatalf("issue status = %d token empty=%v, want 201 with a distinct token", response.StatusCode, payload.ViewerToken == "")
	}
}

// TestViewerOfferAuthenticatesWithViewerToken: 시청 offer는 로그인 없이 시청 토큰으로만
// 받는다. 틀린 토큰은 403, 소유자 토큰도 403, 잘못된 본문은 400, 맞는 토큰은 answer다.
// 회수하면 같은 토큰이 다시 403이 된다.
func TestViewerOfferAuthenticatesWithViewerToken(t *testing.T) {
	application, _ := newTestApplication(t)
	httpServer := httptest.NewServer(application.Handler())
	defer httpServer.Close()
	created, ownerToken := createTestSession(t, httpServer.URL, nil)
	response := mustRequest(t, http.MethodPost, httpServer.URL+"/sessions/"+created.SessionID+"/viewer-token", nil, bearer(ownerToken))
	var issued struct {
		ViewerToken string `json:"viewer_token"`
	}
	mustDecode(t, response.Body, &issued)
	response.Body.Close()

	for name, token := range map[string]string{"wrong": "wrong-token", "owner": ownerToken} {
		response, payload := postViewerOffer(t, httpServer.URL, created.SessionID, map[string]string{"viewer_token": token, "sdp": recvonlyViewerOffer(t)})
		if response.StatusCode != http.StatusForbidden || errorCode(payload) != "forbidden" {
			t.Fatalf("%s token: status = %d code = %q, want 403 forbidden", name, response.StatusCode, errorCode(payload))
		}
	}
	response, payload := postViewerOffer(t, httpServer.URL, created.SessionID, map[string]string{"viewer_token": issued.ViewerToken, "sdp": "not-sdp"})
	if response.StatusCode != http.StatusBadRequest {
		t.Fatalf("invalid sdp status = %d (%v), want 400", response.StatusCode, payload)
	}
	response, payload = postViewerOffer(t, httpServer.URL, "00000000-0000-0000-0000-000000000000", map[string]string{"viewer_token": issued.ViewerToken, "sdp": recvonlyViewerOffer(t)})
	if response.StatusCode != http.StatusNotFound {
		t.Fatalf("unknown session status = %d (%v), want 404", response.StatusCode, payload)
	}

	response, payload = postViewerOffer(t, httpServer.URL, created.SessionID, map[string]string{"viewer_token": issued.ViewerToken, "sdp": recvonlyViewerOffer(t)})
	if response.StatusCode != http.StatusOK || payload["type"] != "answer" || !strings.Contains(payload["sdp"].(string), "a=sendonly") {
		t.Fatalf("viewer offer status = %d payload = %v, want 200 sendonly answer", response.StatusCode, payload)
	}

	revoke := mustRequest(t, http.MethodDelete, httpServer.URL+"/sessions/"+created.SessionID+"/viewer", nil, bearer(ownerToken))
	revoke.Body.Close()
	if revoke.StatusCode != http.StatusNoContent {
		t.Fatalf("revoke status = %d, want 204", revoke.StatusCode)
	}
	response, payload = postViewerOffer(t, httpServer.URL, created.SessionID, map[string]string{"viewer_token": issued.ViewerToken, "sdp": recvonlyViewerOffer(t)})
	if response.StatusCode != http.StatusForbidden {
		t.Fatalf("after revoke status = %d (%v), want 403", response.StatusCode, payload)
	}
}
