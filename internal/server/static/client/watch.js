// TV 시청 페이지(#576). 송출 화면에서 만든 링크(#session=…&token=…)를 열면 서버가
// 블러 처리한 영상을 받기 전용 WebRTC로 받는다. 로그인하지 않고 시청 토큰으로만
// 인증하며, 토큰은 URL fragment에 있어 서버로 가는 요청 주소에 실리지 않는다.
const WATCH_ICE_SERVERS = [{ urls: "stun:stun.l.google.com:19302" }];
const WATCH_GATHER_TIMEOUT_MS = 3000;
// 연결이 끊긴 뒤 이 시간 안에 회복되지 않으면 새로 붙는다.
const WATCH_DISCONNECT_GRACE_MS = 5000;

const watch = {
  pc: null,
  retryTimer: null,
  disconnectTimer: null,
  generation: 0,
};

function parseWatchParams(hash) {
  const params = new URLSearchParams(String(hash || "").replace(/^#/, ""));
  const session = (params.get("session") || "").trim();
  const token = (params.get("token") || "").trim();
  if (!session || !token) {
    return null;
  }
  return { session, token };
}

// watchRetryPolicy는 offer 실패 응답을 다시 시도할지와 그때 보일 문구다. 토큰이
// 틀리면(403) 다시 해도 소용없으므로 멈춘다. 세션이 없으면(404) 서버 교체 배포
// 중일 수 있어 조금 길게 기다리며 다시 붙는다.
function watchRetryPolicy(status) {
  switch (status) {
    case 403:
      return { retry: false, message: "시청 링크가 만료됐습니다. 송출 화면에서 새 링크를 만드세요." };
    case 409:
      return { retry: false, message: "이 세션은 TV 시청을 지원하지 않습니다(온디바이스 처리)." };
    case 400:
      return { retry: false, message: "이 브라우저가 지원하는 영상 형식(H.264)이 없습니다." };
    case 404:
      return { retry: true, delayMs: 5000, message: "방송 세션을 찾는 중입니다…" };
    case 503:
      return { retry: true, delayMs: 10000, message: "서버 송출 자리가 가득 찼습니다. 잠시 뒤 다시 연결합니다…" };
    default:
      return { retry: true, delayMs: 3000, message: "연결이 끊겼습니다. 다시 연결합니다…" };
  }
}

function setWatchStatus(message) {
  const status = document.getElementById("status");
  if (!status) {
    return;
  }
  status.hidden = !message;
  status.textContent = message || "";
}

function waitIceGathering(pc) {
  if (pc.iceGatheringState === "complete") {
    return Promise.resolve();
  }
  return new Promise((resolve) => {
    const timer = setTimeout(resolve, WATCH_GATHER_TIMEOUT_MS);
    pc.addEventListener("icegatheringstatechange", () => {
      if (pc.iceGatheringState === "complete") {
        clearTimeout(timer);
        resolve();
      }
    });
  });
}

function closeWatchConnection() {
  clearTimeout(watch.disconnectTimer);
  watch.disconnectTimer = null;
  if (watch.pc) {
    watch.pc.close();
    watch.pc = null;
  }
}

function scheduleWatchRetry(params, delayMs, message) {
  closeWatchConnection();
  setWatchStatus(message);
  clearTimeout(watch.retryTimer);
  watch.retryTimer = setTimeout(() => void connectWatch(params), delayMs);
}

async function connectWatch(params) {
  closeWatchConnection();
  const generation = ++watch.generation;
  setWatchStatus("연결 중…");
  const pc = new RTCPeerConnection({ iceServers: WATCH_ICE_SERVERS });
  watch.pc = pc;
  pc.addTransceiver("video", { direction: "recvonly" });
  pc.addEventListener("track", (event) => {
    const video = document.getElementById("video");
    video.srcObject = event.streams[0] || new MediaStream([event.track]);
    void video.play().catch(() => null);
  });
  pc.addEventListener("connectionstatechange", () => {
    if (generation !== watch.generation) {
      return;
    }
    switch (pc.connectionState) {
      case "connected":
        clearTimeout(watch.disconnectTimer);
        watch.disconnectTimer = null;
        setWatchStatus("");
        break;
      case "disconnected":
        clearTimeout(watch.disconnectTimer);
        watch.disconnectTimer = setTimeout(() => {
          if (generation === watch.generation && pc.connectionState !== "connected") {
            scheduleWatchRetry(params, 0, "연결이 끊겼습니다. 다시 연결합니다…");
          }
        }, WATCH_DISCONNECT_GRACE_MS);
        break;
      case "failed":
        scheduleWatchRetry(params, 3000, "연결이 끊겼습니다. 다시 연결합니다…");
        break;
      default:
        break;
    }
  });

  try {
    await pc.setLocalDescription(await pc.createOffer());
    await waitIceGathering(pc);
    const response = await fetch(`/viewer/sessions/${encodeURIComponent(params.session)}/offer`, {
      method: "POST",
      headers: { "Content-Type": "application/json" },
      body: JSON.stringify({ viewer_token: params.token, sdp: pc.localDescription.sdp }),
    });
    if (generation !== watch.generation) {
      return;
    }
    if (!response.ok) {
      const policy = watchRetryPolicy(response.status);
      if (policy.retry) {
        scheduleWatchRetry(params, policy.delayMs, policy.message);
      } else {
        closeWatchConnection();
        setWatchStatus(policy.message);
      }
      return;
    }
    const answer = await response.json();
    await pc.setRemoteDescription({ type: "answer", sdp: answer.sdp });
    setWatchStatus("영상 기다리는 중…");
  } catch (error) {
    if (generation === watch.generation) {
      scheduleWatchRetry(params, 3000, "연결하지 못했습니다. 다시 연결합니다…");
    }
  }
}

function toggleFullscreen() {
  if (document.fullscreenElement) {
    void document.exitFullscreen().catch(() => null);
    return;
  }
  void document.documentElement.requestFullscreen?.().catch(() => null);
}

function startWatch() {
  const params = parseWatchParams(location.hash);
  if (!params) {
    setWatchStatus("시청 링크가 올바르지 않습니다. 송출 화면에서 만든 링크를 그대로 여세요.");
    return;
  }
  // TV 리모컨 확인 버튼(Enter)이나 클릭으로 전체 화면을 켜고 끈다.
  document.addEventListener("click", toggleFullscreen);
  document.addEventListener("keydown", (event) => {
    if (event.key === "Enter" || event.key === "f") {
      toggleFullscreen();
    }
  });
  window.addEventListener("pagehide", closeWatchConnection);
  void connectWatch(params);
}

if (typeof document !== "undefined" && document.readyState !== "loading") {
  startWatch();
} else if (typeof document !== "undefined") {
  document.addEventListener("DOMContentLoaded", startWatch);
}
