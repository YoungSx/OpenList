package v4l2m2m

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

type ffmpegCodecs struct {
	decode, encode map[string]bool
}

var ffmpegCache struct {
	sync.Mutex
	path   string
	info   os.FileInfo
	codecs ffmpegCodecs
}

var sharedCaptureActive = SharedCaptureActive

// Ordinary Meson decoding needs a confirmed non-contiguous CAPTURE configuration.
func SharedCaptureActive() bool {
	return sharedCaptureState("/sys/module/meson_vdec/parameters")
}

// SharedCaptureAvailable also accepts per-session sharing without disabling
// ordinary FFmpeg decoding on the same installed driver.
func SharedCaptureAvailable() bool {
	return sharedCaptureAvailable("/sys/module/meson_vdec/parameters")
}

func sharedCaptureAvailable(directory string) bool {
	data, err := os.ReadFile(filepath.Join(directory, "capture_shared"))
	if err == nil && (strings.TrimSpace(string(data)) == "Y" || strings.TrimSpace(string(data)) == "1") {
		return true
	}
	data, err = os.ReadFile(filepath.Join(directory, "capture_contiguous"))
	return err == nil && (strings.TrimSpace(string(data)) == "Y" || strings.TrimSpace(string(data)) == "1")
}

func sharedCaptureState(directory string) bool {
	data, err := os.ReadFile(filepath.Join(directory, "capture_contiguous"))
	if err != nil {
		return true
	}
	return strings.TrimSpace(string(data)) != "N" && strings.TrimSpace(string(data)) != "0"
}

// DetectForFFmpeg intersects device formats with the configured executable's wrappers.
func DetectForFFmpeg(executable string) Caps {
	return DetectForFFmpegContext(context.Background(), executable)
}

// DetectForFFmpegContext bounds subprocess probing by the caller's lifetime.
func DetectForFFmpegContext(ctx context.Context, executable string) Caps {
	if ctx.Err() != nil {
		return Caps{}
	}
	caps := Detect()
	if caps.Empty() {
		return caps
	}
	codecs := executableCodecs(ctx, executable)
	usable := Caps{Decode: map[string]Size{}, Encode: map[string]Size{},
		DecodeBuffers: map[string]QueueBuffers{}, EncodeBuffers: map[string]QueueBuffers{}}
	for _, decoder := range decoders {
		if limit, ok := caps.Decode[decoder.fourcc]; ok && codecs.decode[decoder.name] {
			usable.Decode[decoder.fourcc] = limit
			usable.DecodeBuffers[decoder.fourcc] = caps.DecodeBuffers[decoder.fourcc]
		}
	}
	for fourcc, name := range map[string]string{"H264": "h264_v4l2m2m", "HEVC": "hevc_v4l2m2m"} {
		if limit, ok := caps.Encode[fourcc]; ok && codecs.encode[name] {
			usable.Encode[fourcc] = limit
			usable.EncodeBuffers[fourcc] = caps.EncodeBuffers[fourcc]
		}
	}
	if sharedCaptureActive() {
		for format, buffers := range usable.DecodeBuffers {
			if buffers == (QueueBuffers{Capture: 24, Output: 2}) {
				delete(usable.Decode, format)
				delete(usable.DecodeBuffers, format)
			}
		}
	}
	return usable
}

// BufferOptions returns standard queue options only for a detected driver
// with a validated requirement. Other devices keep upstream FFmpeg defaults.
func (c Caps) BufferOptions(wrapper string, encode bool) []string {
	var buffers QueueBuffers
	if encode {
		for format, name := range map[string]string{"H264": "h264_v4l2m2m", "HEVC": "hevc_v4l2m2m"} {
			if wrapper == name {
				buffers = c.EncodeBuffers[format]
				break
			}
		}
	} else {
		for _, decoder := range decoders {
			if wrapper == decoder.name {
				buffers = c.DecodeBuffers[decoder.fourcc]
				break
			}
		}
	}
	var options []string
	if buffers.Capture > 0 {
		options = append(options, "-num_capture_buffers", strconv.Itoa(buffers.Capture))
	}
	if buffers.Output > 0 {
		options = append(options, "-num_output_buffers", strconv.Itoa(buffers.Output))
	}
	return options
}

func executableCodecs(ctx context.Context, executable string) ffmpegCodecs {
	path, err := exec.LookPath(executable)
	if err != nil {
		return ffmpegCodecs{}
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() {
		return ffmpegCodecs{}
	}
	ffmpegCache.Lock()
	defer ffmpegCache.Unlock()
	if ffmpegCache.path == path && ffmpegCache.info != nil && os.SameFile(info, ffmpegCache.info) &&
		info.Size() == ffmpegCache.info.Size() && info.ModTime().Equal(ffmpegCache.info.ModTime()) {
		return ffmpegCache.codecs
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var output strings.Builder
	for _, option := range []string{"-decoders", "-encoders"} {
		out, err := exec.CommandContext(ctx, path, "-hide_banner", option).Output()
		if err != nil {
			// Retry on the next discovery; a transient failure is not a capability.
			return ffmpegCodecs{}
		}
		output.Write(out)
		output.WriteByte('\n')
	}
	codecs := parseFFmpegCodecs(output.String())
	ffmpegCache.path, ffmpegCache.info, ffmpegCache.codecs = path, info, codecs
	return codecs
}

func parseFFmpegCodecs(output string) ffmpegCodecs {
	codecs := ffmpegCodecs{decode: map[string]bool{}, encode: map[string]bool{}}
	var current map[string]bool
	for _, line := range strings.Split(output, "\n") {
		switch strings.TrimSpace(line) {
		case "Decoders:":
			current = codecs.decode
		case "Encoders:":
			current = codecs.encode
		default:
			fields := strings.Fields(line)
			if current != nil && len(fields) >= 2 && len(fields[0]) == 6 && fields[0][0] == 'V' &&
				strings.HasSuffix(fields[1], "_v4l2m2m") {
				current[fields[1]] = true
			}
		}
	}
	return codecs
}
