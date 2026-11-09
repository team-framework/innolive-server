package metrics

import (
	"fmt"
	"io"
	"math"
	"sort"
	"strconv"
	"sync"
	"sync/atomic"
	"time"
)

var defaultBuckets = []float64{0.001, 0.0025, 0.005, 0.01, 0.02, 0.033, 0.05, 0.075, 0.1, 0.2, 0.5, 1}

type histogram struct {
	count   uint64
	sum     float64
	buckets []uint64
}

type Registry struct {
	activeSessions      atomic.Int64
	vodTransfers        atomic.Int64
	egressSlotsUsed     atomic.Int64
	egressSlotsCapacity atomic.Int64
	youtubeQuotaUsed    atomic.Int64
	connections         atomic.Uint64
	connectionFailure   atomic.Uint64
	reconnects          atomic.Uint64
	peerRecoveryStart   atomic.Uint64
	peerRecoveryOK      atomic.Uint64
	peerRecoveryEnd     atomic.Uint64
	sessionsRejected    atomic.Uint64
	guestQueueWaiting   atomic.Int64
	guestActiveSessions atomic.Int64
	guestReservations   atomic.Int64
	guestAdmitted       atomic.Uint64
	guestExpired        atomic.Uint64
	guestRateLimited    atomic.Uint64
	queueSize           atomic.Int64
	egressReconnects    atomic.Uint64
	egressExhausted     atomic.Uint64
	egressInputTimed    atomic.Uint64
	egressDropped       atomic.Uint64
	egressDupFrames     atomic.Int64
	egressDropFrames    atomic.Int64
	audioSamplesOut     atomic.Uint64
	nvencLeakSuspected  atomic.Uint64
	nvencProbeFailures  atomic.Uint64
	processTree         processTreeTracker

	mu                  sync.RWMutex
	aiFallbackLatched   map[string]uint64
	aiFallbackRecovered map[string]uint64
	aiFallbackFrames    map[string]uint64
	aiInputPausedFrames map[string]uint64
	aiTargetSessions    map[string]uint64
	egressUnitsByPlan   map[string]int64
	aiTargetReady       map[string]int64
	aiTargetActive      map[string]int64
	nvencSessions       map[string]int64
	nvencSlotsPerCard   map[string]int64
	framesReceived      map[string]uint64
	framesProcessed     map[string]uint64
	framesDropped       map[string]uint64
	keyframeWaitDropped map[string]uint64
	frameFailures       map[string]uint64
	rtpPacketsReceived  map[string]uint64
	rtpSequenceGaps     map[string]uint64
	rtpPacketsRecovered map[string]uint64
	rtpIngressDropped   map[string]uint64
	rtpOutOfOrder       map[string]uint64
	rtpPacketsDiscarded map[string]uint64
	rtpFramesAssembled  map[string]uint64
	mosaicFrames        map[string]uint64
	mosaicObjects       map[string]uint64
	faceAnonymization   map[string]uint64
	audioSamplesDrop    map[string]uint64
	processing          map[string]*histogram
	aiDuration          map[string]*histogram
	stageDuration       map[string]*histogram
}

func New() *Registry {
	return &Registry{
		aiFallbackLatched:   make(map[string]uint64),
		aiFallbackRecovered: make(map[string]uint64),
		aiFallbackFrames:    make(map[string]uint64),
		aiInputPausedFrames: make(map[string]uint64),
		aiTargetSessions:    make(map[string]uint64),
		aiTargetReady:       make(map[string]int64),
		aiTargetActive:      make(map[string]int64),
		nvencSessions:       make(map[string]int64),
		nvencSlotsPerCard:   make(map[string]int64),
		framesReceived:      make(map[string]uint64),
		framesProcessed:     make(map[string]uint64),
		framesDropped:       make(map[string]uint64),
		keyframeWaitDropped: make(map[string]uint64),
		frameFailures:       make(map[string]uint64),
		rtpPacketsReceived:  make(map[string]uint64),
		rtpSequenceGaps:     make(map[string]uint64),
		rtpPacketsRecovered: make(map[string]uint64),
		rtpIngressDropped:   make(map[string]uint64),
		audioSamplesDrop:    make(map[string]uint64),
		rtpOutOfOrder:       make(map[string]uint64),
		rtpPacketsDiscarded: make(map[string]uint64),
		rtpFramesAssembled:  make(map[string]uint64),
		mosaicFrames:        make(map[string]uint64),
		mosaicObjects:       make(map[string]uint64),
		faceAnonymization:   make(map[string]uint64),
		processing:          make(map[string]*histogram),
		aiDuration:          make(map[string]*histogram),
		stageDuration:       make(map[string]*histogram),
		processTree:         newProcessTreeTracker(),
	}
}

func (r *Registry) SetActiveSessions(value int) { r.activeSessions.Store(int64(value)) }

// AddVODTransfers는 진행 중인 VOD 업로드·결과 다운로드 수를 바꾼다(V-9).
func (r *Registry) AddVODTransfers(delta int64) { r.vodTransfers.Add(delta) }

// SetEgressSlots는 송출 자리 점유·상한이다. 상한 0은 제한 없음을 뜻한다.
// 포화가 터지기 전에 보이는 유일한 수단이라 사용량과 상한을 같이 낸다.
func (r *Registry) SetEgressSlots(used, capacity int) {
	r.egressSlotsUsed.Store(int64(used))
	r.egressSlotsCapacity.Store(int64(capacity))
}

// SetYouTubeQuotaUsed는 오늘(태평양 시간) 쓴 YouTube API 쿼터 추정치다(#361).
// 프로세스가 센 하한값이라 재시작 뒤에는 콘솔 수치보다 작다.
func (r *Registry) SetYouTubeQuotaUsed(units int) { r.youtubeQuotaUsed.Store(int64(units)) }

// SetEgressUnitsByPlan은 플랜별 송출 유닛 점유다(#272). 스냅샷으로 통째 교체한다.
func (r *Registry) SetEgressUnitsByPlan(units map[string]int) {
	snapshot := make(map[string]int64, len(units))
	for plan, value := range units {
		snapshot[plan] = int64(value)
	}
	r.mu.Lock()
	r.egressUnitsByPlan = snapshot
	r.mu.Unlock()
}
func (r *Registry) IncConnections()                { r.connections.Add(1) }
func (r *Registry) IncConnectionFailures()         { r.connectionFailure.Add(1) }
func (r *Registry) IncReconnects()                 { r.reconnects.Add(1) }
func (r *Registry) IncPeerRecoveryStarted()        { r.peerRecoveryStart.Add(1) }
func (r *Registry) IncPeerRecoverySucceeded()      { r.peerRecoveryOK.Add(1) }
func (r *Registry) IncPeerRecoveryExhausted()      { r.peerRecoveryEnd.Add(1) }
func (r *Registry) IncSessionsRejected()           { r.sessionsRejected.Add(1) }
func (r *Registry) SetGuestQueueWaiting(v int64)   { r.guestQueueWaiting.Store(v) }
func (r *Registry) SetGuestActiveSessions(v int64) { r.guestActiveSessions.Store(v) }
func (r *Registry) SetGuestReservations(v int64)   { r.guestReservations.Store(v) }
func (r *Registry) IncGuestAdmitted()              { r.guestAdmitted.Add(1) }
func (r *Registry) IncGuestExpired()               { r.guestExpired.Add(1) }
func (r *Registry) IncGuestRateLimited()           { r.guestRateLimited.Add(1) }
func (r *Registry) AddQueue(delta int64)           { r.queueSize.Add(delta) }

func (r *Registry) IncEgressReconnect()             { r.egressReconnects.Add(1) }
func (r *Registry) IncEgressReconnectExhausted()    { r.egressExhausted.Add(1) }
func (r *Registry) IncEgressReconnectInputTimeout() { r.egressInputTimed.Add(1) }
func (r *Registry) IncEgressFrameDropped()          { r.egressDropped.Add(1) }
func (r *Registry) SetEgressDupFrames(value int64)  { r.egressDupFrames.Store(value) }
func (r *Registry) SetEgressDropFrames(value int64) { r.egressDropFrames.Store(value) }

// SetNVENCCards는 카드별 NVENC 세션 실측치(nvidia-smi)와 내부 슬롯 회계를 함께
// 기록한다. 둘을 한 번에 넣는 이유는 대조가 목적이기 때문이다 — 서로 다른 시점의
// 값이 섞이면 있지도 않은 불일치가 보인다.
func (r *Registry) SetNVENCCards(measured, accounted []int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for index, value := range measured {
		r.nvencSessions[strconv.Itoa(index)] = int64(value)
	}
	for index, value := range accounted {
		r.nvencSlotsPerCard[strconv.Itoa(index)] = int64(value)
	}
}

// IncNVENCLeakSuspected는 실측이 회계를 넘어선 경우를 센다 — 자리를 반납했는데
// NVENC 세션이 남은 상태, 즉 놓친 FFmpeg 프로세스의 신호다.
func (r *Registry) IncNVENCLeakSuspected() { r.nvencLeakSuspected.Add(1) }

// IncNVENCProbeFailure는 nvidia-smi 프로브 실패를 센다. 감시가 죽으면 불일치가
// 0으로 보이므로, 감시 자체의 생사를 따로 드러낸다.
func (r *Registry) IncNVENCProbeFailure() { r.nvencProbeFailures.Add(1) }

func (r *Registry) IncAudioSampleWritten() { r.audioSamplesOut.Add(1) }

// IncAudioSampleDropped는 audio pipe 앞에서 버린 Opus 샘플을 원인별로 센다.
// 미연결·일시정지는 정상 동작이고 큐 초과·파이프 오류만 실제 유실이므로
// 원인을 나눠야 유실률을 판단할 수 있다.
func (r *Registry) IncAudioSampleDropped(reason string) {
	r.increment(r.audioSamplesDrop, reason)
}

func (r *Registry) IncAIFallbackLatched(mode string) {
	r.increment(r.aiFallbackLatched, mode)
}

func (r *Registry) IncAIFallbackFrame(mode string) {
	r.increment(r.aiFallbackFrames, mode)
}

func (r *Registry) IncAIFallbackRecovered(mode string) {
	r.increment(r.aiFallbackRecovered, mode)
}

// IncAIInputPausedFrame은 방송 일시 중지 중 AI worker로 보내지 않고 버린
// 카메라 프레임 수를 기록한다.
func (r *Registry) IncAIInputPausedFrame(mode string) {
	r.increment(r.aiInputPausedFrames, mode)
}

func (r *Registry) IncAITargetSession(target string) {
	r.increment(r.aiTargetSessions, target)
}

// SetAITargetActiveStreams는 한 AI worker에 지금 배정된 영상 파이프라인 수다.
// 워커 하나가 프레임을 차례로 처리하므로 이 값의 편중이 곧 지연 편중이다(#477).
func (r *Registry) SetAITargetActiveStreams(target string, active int) {
	r.mu.Lock()
	r.aiTargetActive[target] = int64(active)
	r.mu.Unlock()
}

// SetAITargetReady는 한 AI worker가 마지막 preflight 프로브에서 실제로 추론을
// 돌려줬는지를 기록한다. 프로세스가 살아 있어도 런타임이 죽어 있는 상태를
// 드러내려는 것이므로(#162), 값의 근거는 언제나 왕복 프로브여야 한다.
func (r *Registry) SetAITargetReady(target string, ready bool) {
	value := int64(0)
	if ready {
		value = 1
	}
	r.mu.Lock()
	r.aiTargetReady[target] = value
	r.mu.Unlock()
}

func (r *Registry) IncFrameReceived(mode string) {
	r.increment(r.framesReceived, mode)
}

func (r *Registry) IncFrameProcessed(mode string) {
	r.increment(r.framesProcessed, mode)
}

func (r *Registry) IncFrameDropped(mode string) {
	r.increment(r.framesDropped, mode)
}

// IncKeyframeWaitDiscarded는 디코더가 첫 키프레임을 기다리며 버린 조립 프레임
// 하나를 센다(#493). 파이프라인이 GOP 중간에서 시작·재시작하면 생긴다.
func (r *Registry) IncKeyframeWaitDiscarded(mode string) {
	r.increment(r.keyframeWaitDropped, mode)
}

func (r *Registry) IncFrameFailure(mode string) {
	r.increment(r.frameFailures, mode)
}

func (r *Registry) IncRTPPacketsReceived(mode string) {
	r.increment(r.rtpPacketsReceived, mode)
}

func (r *Registry) AddRTPSequenceGaps(mode string, count uint64) {
	r.incrementBy(r.rtpSequenceGaps, mode, count)
}

func (r *Registry) IncRTPPacketsRecovered(mode string) {
	r.increment(r.rtpPacketsRecovered, mode)
}

func (r *Registry) IncRTPIngressPacketDropped(mode string) {
	r.increment(r.rtpIngressDropped, mode)
}

func (r *Registry) IncRTPOutOfOrder(mode string) {
	r.increment(r.rtpOutOfOrder, mode)
}

func (r *Registry) AddRTPPacketsDiscarded(mode string, count uint64) {
	r.incrementBy(r.rtpPacketsDiscarded, mode, count)
}

func (r *Registry) IncRTPFramesAssembled(mode string) {
	r.increment(r.rtpFramesAssembled, mode)
}

// ObserveMosaic은 AI 처리에 성공한 프레임 하나의 블러 분류(kind)와 객체 수를
// 더한다(#412). 객체 수는 블러한 얼굴·번호판과 화이트리스트로 제외한 얼굴이다.
func (r *Registry) ObserveMosaic(kind string, faces, plates, whitelistedFaces int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.mosaicFrames[kind]++
	r.mosaicObjects["face"] += uint64(faces)
	r.mosaicObjects["number_plate"] += uint64(plates)
	r.mosaicObjects["whitelisted_face"] += uint64(whitelistedFaces)
}

// ObserveFaceAnonymization은 얼굴 합성 모드에서 프레임 하나의 합성 성공 얼굴과
// blur로 대체된 얼굴 수를 더한다. 합성 모드가 아니면 둘 다 0이다.
func (r *Registry) ObserveFaceAnonymization(swapped, blurFallback int) {
	if swapped == 0 && blurFallback == 0 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.faceAnonymization["swapped"] += uint64(swapped)
	r.faceAnonymization["blur_fallback"] += uint64(blurFallback)
}

func (r *Registry) ObserveProcessing(mode string, duration time.Duration) {
	r.observe(r.processing, mode, duration)
}

func (r *Registry) ObserveAI(mode string, duration time.Duration) {
	r.observe(r.aiDuration, mode, duration)
}

func (r *Registry) ObserveStage(stage string, duration time.Duration) {
	r.observe(r.stageDuration, stage, duration)
}

func (r *Registry) increment(values map[string]uint64, label string) {
	r.mu.Lock()
	values[label]++
	r.mu.Unlock()
}

func (r *Registry) incrementBy(values map[string]uint64, label string, count uint64) {
	r.mu.Lock()
	values[label] += count
	r.mu.Unlock()
}

func (r *Registry) observe(values map[string]*histogram, label string, duration time.Duration) {
	seconds := duration.Seconds()
	r.mu.Lock()
	h := values[label]
	if h == nil {
		h = &histogram{buckets: make([]uint64, len(defaultBuckets)+1)}
		values[label] = h
	}
	h.count++
	h.sum += seconds
	index := sort.SearchFloat64s(defaultBuckets, seconds)
	for i := index; i < len(h.buckets); i++ {
		h.buckets[i]++
	}
	r.mu.Unlock()
}

func (r *Registry) WritePrometheus(w io.Writer) {
	processCPUSeconds, processRSSBytes := readProcessStats()
	processTreeCPUSeconds, processTreeRSSBytes := r.processTreeStats(processCPUSeconds, processRSSBytes)
	writeFloatCounter(w, "process_cpu_seconds_total", "Total user and system CPU time spent in seconds.", processCPUSeconds)
	writeGauge(w, "process_resident_memory_bytes", "Resident memory size in bytes.", int64(processRSSBytes))
	writeFloatCounter(w, "innolive_process_tree_cpu_seconds_total", "Total CPU time spent by the server and its FFmpeg child processes.", processTreeCPUSeconds)
	writeGauge(w, "innolive_process_tree_resident_memory_bytes", "Resident memory used by the server and its active FFmpeg child processes.", int64(processTreeRSSBytes))
	writeGauge(w, "innolive_active_sessions", "Number of active WebRTC sessions.", r.activeSessions.Load())
	// 배포 드레인이 방송 세션과 함께 이 값이 0이 되기를 기다린다.
	writeGauge(w, "innolive_vod_transfers_active", "Number of VOD uploads and result downloads in progress.", r.vodTransfers.Load())
	// #272부터 자리는 유닛이다(720p 한 곳 1 · FHD 한 곳 2 · 720p 동시 2 · FHD 동시 3).
	writeGauge(w, "innolive_egress_slots_used", "Egress units currently held by running broadcasts.", r.egressSlotsUsed.Load())
	writeGauge(w, "innolive_egress_slots_capacity", "Configured egress unit limit (0 means unlimited).", r.egressSlotsCapacity.Load())
	writeGauge(w, "innolive_youtube_quota_used_estimate", "YouTube API quota units this process used today (Pacific time; lower bound).", r.youtubeQuotaUsed.Load())
	r.mu.RLock()
	egressUnitsByPlan := make(map[string]int64, len(r.egressUnitsByPlan))
	for plan, value := range r.egressUnitsByPlan {
		egressUnitsByPlan[plan] = value
	}
	r.mu.RUnlock()
	writeLabeledGaugesWithKey(w, "innolive_egress_units_used_by_plan", "Egress units held per subscription plan (none = no plan, e.g. auth disabled).", "plan", egressUnitsByPlan)
	writeCounter(w, "innolive_connection_total", "Number of WebRTC sessions created.", r.connections.Load())
	writeCounter(w, "innolive_connection_failures_total", "Number of WebRTC connections that reached a failed state.", r.connectionFailure.Load())
	writeCounter(w, "innolive_reconnect_total", "Number of WebRTC sessions that recovered after disconnecting.", r.reconnects.Load())
	writeCounter(w, "innolive_peer_recovery_started_total", "Number of WebRTC peer recovery windows started after network loss.", r.peerRecoveryStart.Load())
	writeCounter(w, "innolive_peer_recovery_succeeded_total", "Number of WebRTC peer recovery windows completed after a processed camera frame returned.", r.peerRecoveryOK.Load())
	writeCounter(w, "innolive_peer_recovery_exhausted_total", "Number of WebRTC sessions ended after their network recovery window expired.", r.peerRecoveryEnd.Load())
	writeCounter(w, "innolive_sessions_rejected_total", "Number of session creations rejected by the MAX_SESSIONS admission control.", r.sessionsRejected.Load())
	writeGauge(w, "innolive_guest_queue_waiting", "Number of guests waiting for admission.", r.guestQueueWaiting.Load())
	writeGauge(w, "innolive_guest_active_sessions", "Number of active guest sessions.", r.guestActiveSessions.Load())
	writeGauge(w, "innolive_guest_admission_reservations", "Number of guest admission reservations.", r.guestReservations.Load())
	writeCounter(w, "innolive_guest_queue_admitted_total", "Number of guests admitted from the queue.", r.guestAdmitted.Load())
	writeCounter(w, "innolive_guest_queue_expired_total", "Number of expired guest reservations.", r.guestExpired.Load())
	writeCounter(w, "innolive_guest_rate_limited_total", "Number of guest queue requests rate limited.", r.guestRateLimited.Load())
	writeGauge(w, "innolive_processing_queue_size", "Number of complete video frames waiting for processing.", r.queueSize.Load())
	writeCounter(w, "innolive_egress_reconnect_total", "Number of times the RTMP egress FFmpeg process was restarted.", r.egressReconnects.Load())
	writeCounter(w, "innolive_egress_reconnect_exhausted_total", "Number of RTMP egresses stopped after their reconnect retry budget was exhausted.", r.egressExhausted.Load())
	writeCounter(w, "innolive_egress_reconnect_input_timeout_total", "Number of RTMP egresses stopped while waiting too long for reconfiguration input frames.", r.egressInputTimed.Load())
	writeCounter(w, "innolive_egress_frames_dropped_total", "Number of frames the RTMP egress discarded (full queue, invalid frame, or disconnected).", r.egressDropped.Load())
	writeGauge(w, "innolive_egress_dup_frames", "Frames duplicated by the egress CFR pacing in the current FFmpeg process.", r.egressDupFrames.Load())
	writeGauge(w, "innolive_egress_drop_frames", "Frames dropped by the egress CFR pacing in the current FFmpeg process.", r.egressDropFrames.Load())
	writeCounter(w, "innolive_audio_samples_written_total", "Number of Opus samples written to the RTMP egress audio pipe.", r.audioSamplesOut.Load())
	writeCounter(w, "innolive_nvenc_leak_suspected_total", "Number of probes where measured NVENC sessions exceeded the internal egress slot accounting.", r.nvencLeakSuspected.Load())
	writeCounter(w, "innolive_nvenc_probe_failures_total", "Number of failed nvidia-smi probes by the NVENC leak monitor.", r.nvencProbeFailures.Load())

	r.mu.RLock()
	defer r.mu.RUnlock()
	writeLabeledCountersWithKey(w, "innolive_audio_samples_dropped_total", "Number of Opus samples dropped before the audio pipe, by reason (detached, muted, queue_full, non_monotonic, pipe_error).", "reason", r.audioSamplesDrop)
	writeLabeledCountersWithKey(w, "innolive_ai_fallback_latched_total", "Number of sessions that latched the fail-closed blackout after an AI failure.", "mode", r.aiFallbackLatched)
	writeLabeledCountersWithKey(w, "innolive_ai_fallback_recovered_total", "Number of times a latched session recovered when the AI boundary succeeded again.", "mode", r.aiFallbackRecovered)
	writeLabeledCountersWithKey(w, "innolive_ai_fallback_frames_total", "Number of fail-closed frames (whole-frame blur or blackout) emitted by latched sessions.", "mode", r.aiFallbackFrames)
	writeLabeledCountersWithKey(w, "innolive_ai_input_paused_frames_total", "Number of camera frames discarded before AI processing while a broadcast is paused.", "mode", r.aiInputPausedFrames)
	writeLabeledCountersWithKey(w, "innolive_ai_target_sessions_total", "Number of sessions assigned to each AI worker target.", "target", r.aiTargetSessions)
	writeLabeledGaugesWithKey(w, "innolive_nvenc_sessions", "NVENC encoder sessions reported by nvidia-smi for each GPU.", "gpu", r.nvencSessions)
	writeLabeledGaugesWithKey(w, "innolive_nvenc_slots_accounted", "Egress slots the server accounts for on each GPU.", "gpu", r.nvencSlotsPerCard)
	writeLabeledGaugesWithKey(w, "innolive_ai_target_active_streams", "Video pipelines currently assigned to each AI worker target.", "target", r.aiTargetActive)
	writeLabeledGaugesWithKey(w, "innolive_ai_target_ready", "Whether the AI worker target answered the most recent preflight probe (1) or not (0).", "target", r.aiTargetReady)
	writeLabeledCounters(w, "innolive_frame_received_total", "Number of complete video frames received for processing.", r.framesReceived)
	writeLabeledCounters(w, "innolive_frame_processed_total", "Number of successfully processed video frames.", r.framesProcessed)
	writeLabeledCounters(w, "innolive_frame_dropped_total", "Number of stale decoded frames discarded by the processing queue.", r.framesDropped)
	writeLabeledCounters(w, "innolive_frame_keyframe_wait_discarded_total", "Number of assembled video frames discarded while the decoder waited for its first keyframe.", r.keyframeWaitDropped)
	writeLabeledCounters(w, "innolive_frame_failures_total", "Number of frame processing failures.", r.frameFailures)
	writeLabeledCounters(w, "innolive_rtp_packets_received_total", "Number of RTP video packets read by the server.", r.rtpPacketsReceived)
	writeLabeledCounters(w, "innolive_rtp_sequence_gaps_total", "Number of RTP sequence numbers initially observed as missing.", r.rtpSequenceGaps)
	writeLabeledCounters(w, "innolive_rtp_packets_recovered_total", "Number of previously missing RTP packets received within the reorder window.", r.rtpPacketsRecovered)
	writeLabeledCounters(w, "innolive_rtp_ingress_packets_dropped_total", "Number of oldest RTP packets discarded because the ingress queue was full.", r.rtpIngressDropped)
	writeLabeledCounters(w, "innolive_rtp_out_of_order_total", "Number of duplicate or late RTP packets not tracked as missing.", r.rtpOutOfOrder)
	writeLabeledCounters(w, "innolive_rtp_packets_discarded_total", "Number of RTP packets discarded while assembling complete video frames.", r.rtpPacketsDiscarded)
	writeLabeledCountersWithKey(w, "innolive_mosaic_frames_total", "Number of AI-processed frames by what was blurred (face_only, plate_only, both, none).", "kind", r.mosaicFrames)
	writeLabeledCountersWithKey(w, "innolive_mosaic_objects_total", "Number of objects in AI-processed frames, counted per frame (blurred face, number_plate, or whitelisted_face left unblurred).", "object", r.mosaicObjects)
	writeLabeledCountersWithKey(w, "innolive_face_anonymization_total", "Number of faces in face-swap mode, counted per frame, by result (swapped, blur_fallback).", "status", r.faceAnonymization)
	writeLabeledCounters(w, "innolive_rtp_frames_assembled_total", "Number of complete VP8 frames assembled from RTP packets.", r.rtpFramesAssembled)
	writeHistograms(w, "innolive_frame_processing_duration_seconds", "Time spent processing one complete video frame.", "mode", r.processing)
	writeHistograms(w, "innolive_ai_duration_seconds", "Round-trip time spent in the external AI service.", "mode", r.aiDuration)
	writeHistograms(w, "innolive_ai_stage_duration_seconds", "Time spent in a frame processing stage.", "stage", r.stageDuration)
	writeSingleHistogram(w, "innolive_decode_duration_seconds", "Time spent decoding VP8 into a JPEG image.", r.stageDuration["decode"])
	writeSingleHistogram(w, "innolive_encode_duration_seconds", "Time spent encoding a processed JPEG image into VP8.", r.stageDuration["encode"])
}

func writeGauge(w io.Writer, name, help string, value int64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n%s %d\n", name, help, name, name, value)
}

func writeCounter(w io.Writer, name, help string, value uint64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, value)
}

func writeFloatCounter(w io.Writer, name, help string, value float64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %s\n", name, help, name, name, formatFloat(value))
}

func writeLabeledCounters(w io.Writer, name, help string, values map[string]uint64) {
	writeLabeledCountersWithKey(w, name, help, "mode", values)
}

func writeLabeledCountersWithKey(w io.Writer, name, help, labelKey string, values map[string]uint64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n", name, help, name)
	for _, label := range sortedKeys(values) {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", name, labelKey, label, values[label])
	}
}

func writeLabeledGaugesWithKey(w io.Writer, name, help, labelKey string, values map[string]int64) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s gauge\n", name, help, name)
	for _, label := range sortedKeys(values) {
		fmt.Fprintf(w, "%s{%s=%q} %d\n", name, labelKey, label, values[label])
	}
}

func writeHistograms(w io.Writer, name, help, labelName string, values map[string]*histogram) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	for _, label := range sortedKeys(values) {
		h := values[label]
		for index, upper := range defaultBuckets {
			fmt.Fprintf(w, "%s_bucket{%s=%q,le=%q} %d\n", name, labelName, label, formatFloat(upper), h.buckets[index])
		}
		fmt.Fprintf(w, "%s_bucket{%s=%q,le=\"+Inf\"} %d\n", name, labelName, label, h.buckets[len(h.buckets)-1])
		fmt.Fprintf(w, "%s_sum{%s=%q} %s\n", name, labelName, label, formatFloat(h.sum))
		fmt.Fprintf(w, "%s_count{%s=%q} %d\n", name, labelName, label, h.count)
	}
}

func writeSingleHistogram(w io.Writer, name, help string, h *histogram) {
	fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s histogram\n", name, help, name)
	if h == nil {
		return
	}
	for index, upper := range defaultBuckets {
		fmt.Fprintf(w, "%s_bucket{le=%q} %d\n", name, formatFloat(upper), h.buckets[index])
	}
	fmt.Fprintf(w, "%s_bucket{le=\"+Inf\"} %d\n", name, h.buckets[len(h.buckets)-1])
	fmt.Fprintf(w, "%s_sum %s\n", name, formatFloat(h.sum))
	fmt.Fprintf(w, "%s_count %d\n", name, h.count)
}

func sortedKeys[T any](values map[string]T) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func formatFloat(value float64) string {
	if math.IsInf(value, 1) {
		return "+Inf"
	}
	return strconv.FormatFloat(value, 'g', -1, 64)
}
