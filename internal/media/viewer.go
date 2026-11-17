package media

import (
	"context"
	"log/slog"
	"strconv"
	"time"

	"inno-live-server/internal/config"
	"inno-live-server/internal/metrics"

	"github.com/pion/webrtc/v4"
	"github.com/pion/webrtc/v4/pkg/media"
)

// ViewerProfile은 시청 기기와 협상한 H.264 프로파일이다(#576). 인코더도 같은
// 프로파일로 낸다.
type ViewerProfile string

const (
	ViewerProfileHigh     ViewerProfile = "high"
	ViewerProfileMain     ViewerProfile = "main"
	ViewerProfileBaseline ViewerProfile = "baseline"
)

const (
	// 시청 인코더 bitrate는 송출(2.5M/5M)보다 높게 둔다. 시청 기기는 플랫폼이 다시
	// 압축하지 않으므로 이 값이 화면에 보이는 화질의 상한이다.
	viewerVideoBitrate    = "4M"
	viewerVideoBitrateFHD = "8M"
	// viewerQueueSize는 AI 출력과 시청 인코더 사이 큐다. 인코더가 밀리면 오래된
	// 프레임을 버려 AI 경로를 막지 않는다.
	viewerQueueSize = 2
	// viewerRestartDelay는 인코더가 죽었을 때 다시 띄우기 전 대기다.
	viewerRestartDelay = time.Second
)

// viewerEncoding은 FFmpegTranscoder가 반환 인코더 대신 시청 인코더 인자를 쓰게
// 한다. nil이면 종전 반환 인코더 인자를 바이트 단위로 그대로 쓴다.
type viewerEncoding struct {
	profile ViewerProfile
	// nvencDevice는 슬롯 예산이 배정한 카드다. -1이면 -gpu를 붙이지 않는다.
	nvencDevice int
}

// ViewerEncoder는 시청 기기(TV) 전용 H.264 인코더다(#576). 송출 egress처럼 AI 처리
// 직후 프레임을 받아 자기 인코더로 압축하고, 시청 기기와 협상한 WebRTC 트랙에 쓴다.
// 발행자 미리보기 인코더와 따로 두어 미리보기 bitrate·코덱 제약을 받지 않는다.
type ViewerEncoder struct {
	transcoder *FFmpegTranscoder
	local      *webrtc.TrackLocalStaticSample
	input      chan frame
	logger     *slog.Logger
}

// NewViewerEncoder는 시청 인코더를 만든다. options의 Gate·WireFormat·
// EgressVideoEncoder·EncoderThreads를 따르고, 코덱은 항상 H.264다.
func NewViewerEncoder(path string, logger *slog.Logger, registry *metrics.Registry, options TranscoderOptions, profile ViewerProfile, nvencDevice int, local *webrtc.TrackLocalStaticSample) *ViewerEncoder {
	options.VideoCodec = VideoCodecH264
	options.DisableReturnVideo = false
	options.PinLongEdge = 0
	options.viewer = &viewerEncoding{profile: profile, nvencDevice: nvencDevice}
	return &ViewerEncoder{
		transcoder: NewFFmpegTranscoder(path, logger, registry, options),
		local:      local,
		input:      make(chan frame, viewerQueueSize),
		logger:     logger,
	}
}

// Enqueue는 처리 완료 프레임 하나를 넣는다. 막히지 않는다 — 큐가 차 있으면
// 가장 오래된 프레임을 버린다.
func (v *ViewerEncoder) Enqueue(item frame) {
	select {
	case v.input <- item:
		return
	default:
	}
	select {
	case <-v.input:
	default:
	}
	select {
	case v.input <- item:
	default:
	}
}

// Run은 ctx가 끝날 때까지 인코더를 돌린다. 인코더가 죽으면 잠시 뒤 다시 띄운다.
// 인코더는 첫 프레임이 들어온 뒤에야 뜬다.
func (v *ViewerEncoder) Run(ctx context.Context) {
	for ctx.Err() == nil {
		err := v.runOnce(ctx)
		if ctx.Err() != nil {
			return
		}
		v.logger.Warn("viewer encoder stopped; restarting", "error", err)
		select {
		case <-ctx.Done():
			return
		case <-time.After(viewerRestartDelay):
		}
	}
}

func (v *ViewerEncoder) runOnce(ctx context.Context) error {
	encodeCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	encoded := make(chan frame, viewerQueueSize)
	result := make(chan error, 1)
	go func() {
		defer close(encoded)
		result <- v.transcoder.encodeH264Stream(encodeCtx, v.input, encoded)
	}()
	var previous uint32
	var initialized bool
	writeFailed := false
	for item := range encoded {
		duration := durationSincePrevious(item.timestamp, &previous, &initialized)
		if err := v.local.WriteSample(media.Sample{Data: item.data, Duration: duration}); err != nil && !writeFailed && ctx.Err() == nil {
			// 시청 기기 연결이 끊긴 동안 쓰기 실패가 프레임마다 나므로 한 번만 남긴다.
			writeFailed = true
			v.logger.Warn("viewer WebRTC frame write failed", "error", err)
		}
	}
	return <-result
}

// viewerBitrateFor는 처리 프레임 크기에 맞는 시청 인코더 bitrate다.
func viewerBitrateFor(width, height uint16) string {
	if int(width)*int(height) > 1280*720 {
		return viewerVideoBitrateFHD
	}
	return viewerVideoBitrate
}

// viewerEncoderArguments는 시청 인코더의 출력 인자다. 반환 인코더처럼 1초 GOP·B 프레임
// 없음·AUD 구분 Annex-B를 내 h264AccessUnitReader가 그대로 읽는다. 시청 기기는 매초
// 키프레임으로 합류하므로 PLI를 인코더에 전달하지 않는다.
func (t *FFmpegTranscoder) viewerEncoderArguments(width, height uint16) []string {
	bitrate := viewerBitrateFor(width, height)
	profile := string(t.options.viewer.profile)
	var arguments []string
	if t.options.EgressVideoEncoder == config.EgressVideoEncoderNVENC {
		// 송출 egress와 같은 NVENC 조합이다(#226). 원시 H.264 출력은 전역 헤더가
		// 없어 NVENC가 IDR마다 SPS/PPS를 반복하고, IDR 주기는 GOP 길이를 따른다.
		arguments = []string{"-an", "-c:v", "h264_nvenc", "-preset", "p1", "-tune", "ll", "-rc", "cbr"}
		if t.options.viewer.nvencDevice >= 0 {
			arguments = append(arguments, "-gpu", strconv.Itoa(t.options.viewer.nvencDevice))
		}
		return append(arguments,
			"-profile:v", profile,
			"-b:v", bitrate, "-maxrate", bitrate, "-bufsize", bitrate,
			"-pix_fmt", "yuv420p", "-g", "30", "-bf", "0", "-aud", "1",
			"-f", "h264", "-flush_packets", "1", "pipe:1",
		)
	}
	return []string{
		"-an", "-c:v", "libx264", "-preset", "veryfast", "-tune", "zerolatency", "-profile:v", profile,
		"-b:v", bitrate, "-maxrate", bitrate, "-bufsize", bitrate,
		"-pix_fmt", "yuv420p", "-g", "30", "-keyint_min", "30", "-sc_threshold", "0", "-bf", "0",
		"-x264-params", "repeat-headers=1:aud=1:annexb=1", "-f", "h264", "-flush_packets", "1", "pipe:1",
	}
}
