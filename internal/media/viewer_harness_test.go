//go:build egress_harness

// 시청 인코더(#576)의 실 ffmpeg 검증. 처리 프레임을 시청 인코더에 넣고 협상
// 프로파일·해상도·bitrate를 확인하고, 같은 프레임을 반환(미리보기) 인코더와 나란히
// 압축해 원본 대비 PSNR을 비교한다.
//
//	go test -tags egress_harness -run TestViewerEncoderProfileAndQuality ./internal/media -v
package media

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
	"time"

	"inno-live-server/internal/config"
	"inno-live-server/internal/metrics"
)

func encodeFrames(t *testing.T, transcoder *FFmpegTranscoder, frames []frame) []frame {
	t.Helper()
	input := make(chan frame, len(frames))
	for _, item := range frames {
		input <- item
	}
	close(input)
	output := make(chan frame, len(frames))
	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Second)
	defer cancel()
	if err := transcoder.encodeH264Stream(ctx, input, output); err != nil {
		t.Fatalf("encodeH264Stream() error = %v", err)
	}
	close(output)
	var result []frame
	for item := range output {
		result = append(result, item)
	}
	return result
}

// psnrAgainst는 인코딩 결과를 원본 raw 프레임과 비교한 평균 PSNR이다.
func psnrAgainst(t *testing.T, dir string, name string, encoded []frame, source []byte, width, height uint16) float64 {
	t.Helper()
	encodedPath := filepath.Join(dir, name+".h264")
	file, err := os.Create(encodedPath)
	if err != nil {
		t.Fatal(err)
	}
	for _, item := range encoded {
		if _, err := file.Write(item.data); err != nil {
			t.Fatal(err)
		}
	}
	file.Close()
	sourcePath := filepath.Join(dir, "source.yuv")
	if err := os.WriteFile(sourcePath, source, 0o600); err != nil {
		t.Fatal(err)
	}
	size := fmt.Sprintf("%dx%d", width, height)
	// 두 인코더 모두 같은 1.1배 확대(#511)를 거치므로 원본에도 같은 확대를 걸어 비교한다.
	output, err := exec.Command("ffmpeg", "-hide_banner", "-f", "h264", "-i", encodedPath,
		"-f", "rawvideo", "-pix_fmt", "yuv420p", "-video_size", size, "-framerate", "30", "-i", sourcePath,
		"-lavfi", "[1:v]"+zoomFilter(width, height)+"[ref];[0:v][ref]psnr", "-f", "null", "-").CombinedOutput()
	if err != nil {
		t.Fatalf("psnr: %v\n%s", err, output)
	}
	match := regexp.MustCompile(`average:([0-9.]+)`).FindSubmatch(output)
	if match == nil {
		t.Fatalf("psnr output has no average:\n%s", output)
	}
	value, _ := strconv.ParseFloat(string(match[1]), 64)
	return value
}

func TestViewerEncoderProfileAndQuality(t *testing.T) {
	requireTool(t, "ffmpeg")
	const seconds = 3
	for _, tc := range []struct {
		width, height uint16
		profile       ViewerProfile
		profileIDC    byte
		bitsPerSecond int
	}{
		{720, 1280, ViewerProfileHigh, 100, 4_000_000},
		{1080, 1920, ViewerProfileHigh, 100, 8_000_000},
		{1080, 1920, ViewerProfileMain, 77, 8_000_000},
		{1080, 1920, ViewerProfileBaseline, 66, 8_000_000},
	} {
		t.Run(fmt.Sprintf("%s/%dx%d", tc.profile, tc.width, tc.height), func(t *testing.T) {
			frames := patternFrames(t, seconds*30, tc.width, tc.height)
			options := TranscoderOptions{WireFormat: config.WireFormatRaw, EncoderThreads: 1}
			viewer := NewViewerEncoder("ffmpeg", testLogger(), metrics.New(), options, tc.profile, -1, nil)
			encoded := encodeFrames(t, viewer.transcoder, frames)
			if len(encoded) != len(frames) {
				t.Fatalf("encoded %d frames, want %d", len(encoded), len(frames))
			}
			total, keyframes := 0, 0
			var width, height uint16
			var profileIDC byte
			for _, item := range encoded {
				total += len(item.data)
				for _, nalu := range splitAnnexBNALUs(item.data) {
					switch {
					case len(nalu) > 3 && nalu[0]&0x1f == 7:
						profileIDC = nalu[1]
						if w, h, err := h264SPSDimensions(nalu); err == nil {
							width, height = w, h
						}
					case len(nalu) > 0 && nalu[0]&0x1f == 5:
						keyframes++
					}
				}
			}
			if width != tc.width || height != tc.height {
				t.Fatalf("encoded resolution=%dx%d, want %dx%d", width, height, tc.width, tc.height)
			}
			if profileIDC != tc.profileIDC {
				t.Fatalf("profile_idc=%d, want %d", profileIDC, tc.profileIDC)
			}
			// 1초 GOP: 시청 기기는 PLI 없이 1초 안에 합류한다.
			if keyframes != seconds {
				t.Fatalf("IDR frames=%d, want %d", keyframes, seconds)
			}
			bitsPerSecond := total * 8 / seconds
			if bitsPerSecond < tc.bitsPerSecond*6/10 || bitsPerSecond > tc.bitsPerSecond*13/10 {
				t.Fatalf("bitrate=%d bit/s, want about %d", bitsPerSecond, tc.bitsPerSecond)
			}

			preview := NewFFmpegTranscoder("ffmpeg", testLogger(), metrics.New(), TranscoderOptions{VideoCodec: VideoCodecH264, WireFormat: config.WireFormatRaw, EncoderThreads: 1})
			previewEncoded := encodeFrames(t, preview, frames)
			source := make([]byte, 0, rawFrameSize(tc.width, tc.height)*len(frames))
			for _, item := range frames {
				source = append(source, item.data...)
			}
			dir := t.TempDir()
			viewerPSNR := psnrAgainst(t, dir, "viewer", encoded, source, tc.width, tc.height)
			previewPSNR := psnrAgainst(t, dir, "preview", previewEncoded, source, tc.width, tc.height)
			if viewerPSNR <= previewPSNR {
				t.Fatalf("viewer PSNR %.2f dB is not above preview %.2f dB", viewerPSNR, previewPSNR)
			}
			t.Logf("%s %dx%d: %d kbit/s, PSNR viewer %.2f dB vs preview %.2f dB", tc.profile, width, height, bitsPerSecond/1000, viewerPSNR, previewPSNR)
		})
	}
}
