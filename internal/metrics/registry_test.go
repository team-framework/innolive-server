package metrics

import (
	"bytes"
	"strings"
	"testing"
	"time"
)

func TestWritePrometheusIncludesLoadTestSeries(t *testing.T) {
	r := New()
	r.SetActiveSessions(2)
	r.IncFrameReceived("real")
	r.IncFrameProcessed("real")
	r.IncKeyframeWaitDiscarded("real")
	r.ObserveProcessing("real", 12*time.Millisecond)
	r.ObserveAI("real", 8*time.Millisecond)
	r.ObserveStage("grpc", 8*time.Millisecond)
	r.ObserveStage("decode", 2*time.Millisecond)
	r.IncRTPPacketsReceived("real")
	r.AddRTPSequenceGaps("real", 2)
	r.IncRTPPacketsRecovered("real")
	r.IncRTPIngressPacketDropped("real")
	r.IncRTPOutOfOrder("real")
	r.AddRTPPacketsDiscarded("real", 3)
	r.IncRTPFramesAssembled("real")
	r.IncEgressReconnectExhausted()
	r.IncEgressReconnectInputTimeout()

	var output bytes.Buffer
	r.WritePrometheus(&output)
	text := output.String()
	for _, expected := range []string{
		"# TYPE process_cpu_seconds_total counter",
		"# TYPE process_resident_memory_bytes gauge",
		"# TYPE innolive_process_tree_cpu_seconds_total counter",
		"# TYPE innolive_process_tree_resident_memory_bytes gauge",
		"innolive_active_sessions 2",
		`innolive_frame_received_total{mode="real"} 1`,
		`innolive_frame_keyframe_wait_discarded_total{mode="real"} 1`,
		"innolive_frame_processing_duration_seconds_bucket",
		"innolive_ai_duration_seconds_bucket",
		`innolive_ai_stage_duration_seconds_bucket{stage="grpc"`,
		"innolive_decode_duration_seconds_bucket",
		`innolive_rtp_packets_received_total{mode="real"} 1`,
		`innolive_rtp_sequence_gaps_total{mode="real"} 2`,
		`innolive_rtp_packets_recovered_total{mode="real"} 1`,
		`innolive_rtp_ingress_packets_dropped_total{mode="real"} 1`,
		`innolive_rtp_out_of_order_total{mode="real"} 1`,
		`innolive_rtp_packets_discarded_total{mode="real"} 3`,
		`innolive_rtp_frames_assembled_total{mode="real"} 1`,
		"innolive_egress_reconnect_exhausted_total 1",
		"innolive_egress_reconnect_input_timeout_total 1",
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("metrics output does not contain %q\n%s", expected, text)
		}
	}
}

func TestProcessTreeKeepsCompletedChildCPU(t *testing.T) {
	r := New()
	r.RegisterChildProcess(999999)
	r.CompleteChildProcess(999999, 2.5)

	cpuSeconds, rssBytes := r.processTreeStats(1.25, 1024)
	if cpuSeconds != 3.75 {
		t.Fatalf("process tree CPU = %v, want 3.75", cpuSeconds)
	}
	if rssBytes != 1024 {
		t.Fatalf("process tree RSS = %d, want 1024", rssBytes)
	}
}

// TestAITargetActiveStreamsGauge: 워커별 활성 파이프라인 수가 오르내린 그대로
// 보여야 편중을 운영 메트릭에서 바로 읽을 수 있다(#477).
func TestAITargetActiveStreamsGauge(t *testing.T) {
	r := New()
	r.SetAITargetActiveStreams("127.0.0.1:50051", 2)
	r.SetAITargetActiveStreams("127.0.0.1:50052", 1)
	r.SetAITargetActiveStreams("127.0.0.1:50051", 1)

	var output bytes.Buffer
	r.WritePrometheus(&output)
	text := output.String()
	for _, expected := range []string{
		"# TYPE innolive_ai_target_active_streams gauge",
		`innolive_ai_target_active_streams{target="127.0.0.1:50051"} 1`,
		`innolive_ai_target_active_streams{target="127.0.0.1:50052"} 1`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}
}

// TestAITargetReadyGauge: 게이지는 target별로 갈라져야 하고, not-ready로 떨어진
// 뒤 다시 ready가 되면 0에 머무르지 않고 올라와야 한다(#162).
func TestAITargetReadyGauge(t *testing.T) {
	r := New()
	r.SetAITargetReady("127.0.0.1:50051", true)
	r.SetAITargetReady("127.0.0.1:50052", false)

	var output bytes.Buffer
	r.WritePrometheus(&output)
	text := output.String()
	for _, expected := range []string{
		"# TYPE innolive_ai_target_ready gauge",
		`innolive_ai_target_ready{target="127.0.0.1:50051"} 1`,
		`innolive_ai_target_ready{target="127.0.0.1:50052"} 0`,
	} {
		if !strings.Contains(text, expected) {
			t.Errorf("metrics output missing %q", expected)
		}
	}

	r.SetAITargetReady("127.0.0.1:50052", true)
	output.Reset()
	r.WritePrometheus(&output)
	if !strings.Contains(output.String(), `innolive_ai_target_ready{target="127.0.0.1:50052"} 1`) {
		t.Error("recovered target did not return to 1")
	}
}

func TestEgressUnitsByPlanGauge(t *testing.T) {
	registry := New()
	registry.SetEgressUnitsByPlan(map[string]int{"spark": 2, "plasma": 3})
	var output strings.Builder
	registry.WritePrometheus(&output)
	for _, want := range []string{
		`innolive_egress_units_used_by_plan{plan="plasma"} 3`,
		`innolive_egress_units_used_by_plan{plan="spark"} 2`,
	} {
		if !strings.Contains(output.String(), want) {
			t.Fatalf("metrics missing %q", want)
		}
	}
}

// 배포 드레인은 이 값이 0이 될 때까지 옛 슬롯을 남겨 둔다(V-9).
func TestWritePrometheusIncludesVODTransfers(t *testing.T) {
	r := New()
	r.AddVODTransfers(3)
	r.AddVODTransfers(-1)
	var output bytes.Buffer
	r.WritePrometheus(&output)
	if !strings.Contains(output.String(), "# TYPE innolive_vod_transfers_active gauge\ninnolive_vod_transfers_active 2\n") {
		t.Fatalf("metrics missing VOD transfer gauge:\n%s", output.String())
	}
}
