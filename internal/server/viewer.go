package server

import (
	"errors"
	"net/http"
	"strings"

	"inno-live-server/internal/session"
)

// handleIssueViewerToken은 시청 기기(TV) 링크에 넣을 시청 전용 토큰을 발급한다(#576).
// 토큰으로는 영상을 받기만 할 수 있고 세션을 제어할 수 없다.
func (s *Server) handleIssueViewerToken(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	token, err := s.sessions.IssueViewerToken(liveSession.ID)
	if err != nil {
		writeSessionError(w, err, liveSession.ID)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{"session_id": liveSession.ID, "viewer_token": token})
}

// handleRevokeViewer는 시청 토큰을 무효로 하고 연결된 시청 기기를 끊는다.
func (s *Server) handleRevokeViewer(w http.ResponseWriter, r *http.Request, liveSession *session.Session) {
	if err := s.sessions.RevokeViewer(liveSession.ID); err != nil {
		writeSessionError(w, err, liveSession.ID)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// handleViewerOffer는 시청 기기의 offer에 answer를 낸다. 로그인 없이 시청 토큰으로만
// 인증한다 — TV 브라우저는 계정에 로그인하지 않는다.
func (s *Server) handleViewerOffer(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("session_id")
	request := struct {
		ViewerToken string `json:"viewer_token"`
		SDP         string `json:"sdp"`
	}{}
	r.Body = http.MaxBytesReader(w, r.Body, maxJSONBody)
	if err := decodeOptionalJSON(r.Body, &request); err != nil || !validSDP(request.SDP) {
		writeError(w, badRequest("Invalid viewer offer.", map[string]any{"session_id": id}))
		return
	}
	answer, err := s.sessions.ConnectViewer(id, strings.TrimSpace(request.ViewerToken), request.SDP)
	if err != nil {
		writeError(w, *s.viewerError(err, id))
		return
	}
	writeJSON(w, http.StatusOK, answer)
}

func (s *Server) viewerError(err error, id string) *apiError {
	switch {
	case errors.Is(err, session.ErrViewerTokenRequired):
		return &apiError{Status: http.StatusForbidden, Code: "forbidden", Message: "Viewer token is invalid.", Details: map[string]any{"session_id": id}}
	case errors.Is(err, session.ErrViewerCodecUnsupported):
		return &apiError{Status: http.StatusBadRequest, Code: "unsupported_codec", Message: "The viewer offer has no supported H.264 codec.", Details: map[string]any{"session_id": id}}
	case errors.Is(err, session.ErrNotFound), errors.Is(err, session.ErrOnDeviceProcessing):
		return sessionError(err, id)
	default:
		result := startStreamError(err, id)
		if result.Status == http.StatusInternalServerError {
			s.logger.Error("viewer connection failed", "session_id", id, "error", err)
		}
		return result
	}
}
