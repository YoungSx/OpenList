package v4l2m2m

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestFFmpegListsKeepDecodeAndEncodeSeparate(t *testing.T) {
	codecs := parseFFmpegCodecs(`Decoders:
 V..... h264_v4l2m2m V4L2 H.264 decoder
 V..... hevc_v4l2m2m V4L2 HEVC decoder
Encoders:
 V..... h264_v4l2m2m V4L2 H.264 encoder
 A..... hevc_v4l2m2m not a video wrapper
`)
	if !codecs.decode["hevc_v4l2m2m"] || codecs.encode["hevc_v4l2m2m"] || !codecs.encode["h264_v4l2m2m"] {
		t.Fatalf("incorrect decoder/encoder lists: %+v", codecs)
	}
}

func TestDetectForFFmpegRefreshesChangedExecutable(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake executable uses a shell script")
	}
	previousCapture := sharedCaptureActive
	sharedCaptureActive = func() bool { return false }
	t.Cleanup(func() { sharedCaptureActive = previousCapture })
	h := newFakeHost()
	candidate := s805
	candidate.DecodeBuffers = map[string]QueueBuffers{"H264": {Capture: 24, Output: 2}, "HEVC": {Capture: 24, Output: 2}}
	candidate.EncodeBuffers = map[string]QueueBuffers{"H264": {Output: 4}}
	h.add("/dev/video0", 1, candidate)
	previous := system
	system = &registry{host: h, devices: map[string]device{}}
	t.Cleanup(func() { system = previous })
	dir := t.TempDir()
	path, calls := filepath.Join(dir, "ffmpeg"), filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho called >> '" + calls + "'\ncase \"$2\" in\n" +
		"-decoders) printf 'Decoders:\\n V..... hevc_v4l2m2m decoder\\n';;\n" +
		"-encoders) printf 'Encoders:\\n V..... h264_v4l2m2m encoder\\n';;\nesac\n"
	if err := os.WriteFile(path, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		caps := DetectForFFmpeg(path)
		if caps.Decoder("hevc", "yuv420p", 1920, 1080) != "hevc_v4l2m2m" ||
			caps.Decoder("h264", "yuv420p", 1920, 1080) != "" ||
			caps.Encoder("h264", 1920, 1080, "") != "h264_v4l2m2m" {
			t.Fatalf("device and executable capabilities not intersected: %s", caps)
		}
		if caps.DecodeBuffers["HEVC"].Capture != 24 || caps.EncodeBuffers["H264"].Output != 4 ||
			caps.DecodeBuffers["H264"] != (QueueBuffers{}) {
			t.Fatalf("queue policy does not follow usable wrappers: %+v", caps)
		}
	}
	if contents, err := os.ReadFile(calls); err != nil || string(contents) != "called\ncalled\n" {
		t.Fatalf("FFmpeg lists were not cached: %q (%v)", contents, err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\nprintf 'Decoders:\\nEncoders:\\n'\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	stamp := time.Now().Add(time.Second)
	if err := os.Chtimes(path, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	if caps := DetectForFFmpeg(path); !caps.Empty() {
		t.Fatalf("changed FFmpeg retained old wrappers: %s", caps)
	}
	if caps := DetectForFFmpeg(filepath.Join(dir, "missing")); !caps.Empty() {
		t.Fatalf("missing FFmpeg advertised codecs: %s", caps)
	}
}

func TestSharedCaptureSuppressesOnlyMesonFFmpegDecoders(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake executable uses a shell script")
	}
	h := newFakeHost()
	meson := s805
	meson.DecodeBuffers = map[string]QueueBuffers{"H264": {Capture: 24, Output: 2}, "HEVC": {Capture: 24, Output: 2}}
	meson.EncodeBuffers = map[string]QueueBuffers{"H264": {Output: 4}}
	h.add("/dev/video0", 1, meson)
	h.add("/dev/video1", 2, Caps{Decode: map[string]Size{"VP90": {Width: 1920, Height: 1080}}})
	previous := system
	system = &registry{host: h, devices: map[string]device{}}
	t.Cleanup(func() { system = previous })
	previousCapture := sharedCaptureActive
	active := true
	sharedCaptureActive = func() bool { return active }
	t.Cleanup(func() { sharedCaptureActive = previousCapture })
	path := filepath.Join(t.TempDir(), "ffmpeg")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
case "$2" in
-decoders) printf 'Decoders:\n V..... h264_v4l2m2m decoder\n V..... hevc_v4l2m2m decoder\n V..... vp9_v4l2m2m decoder\n';;
-encoders) printf 'Encoders:\n V..... h264_v4l2m2m encoder\n';;
esac
`), 0o700); err != nil {
		t.Fatal(err)
	}
	caps := DetectForFFmpeg(path)
	if caps.Decoder("h264", "yuv420p", 1920, 1080) != "" || caps.Decoder("hevc", "yuv420p", 1920, 1080) != "" ||
		caps.Decoder("vp9", "yuv420p", 1920, 1080) != "vp9_v4l2m2m" ||
		caps.Encoder("h264", 1920, 1080, "") != "h264_v4l2m2m" {
		t.Fatalf("unsafe shared FFmpeg capabilities: %+v", caps)
	}
	if Detect().Decoder("h264", "yuv420p", 1920, 1080) != "h264_v4l2m2m" {
		t.Fatal("shared filtering mutated raw device capabilities")
	}
	active = false
	caps = DetectForFFmpeg(path)
	if caps.Decoder("h264", "yuv420p", 1920, 1080) != "h264_v4l2m2m" || caps.DecodeBuffers["H264"].Capture != 24 {
		t.Fatalf("NEON did not recover ordinary FFmpeg decoder capabilities: %+v", caps)
	}
}

func TestSharedCaptureReadsContinuousModeConservatively(t *testing.T) {
	dir := t.TempDir()
	if !sharedCaptureState(dir) {
		t.Fatal("unknown capture state advertised an unsafe Meson decoder")
	}
	path := filepath.Join(dir, "capture_contiguous")
	for _, tc := range []struct {
		value  string
		active bool
	}{{"N\n", false}, {"0\n", false}, {"Y\n", true}, {"1\n", true}, {"unknown\n", true}} {
		if err := os.WriteFile(path, []byte(tc.value), 0o600); err != nil {
			t.Fatal(err)
		}
		if got := sharedCaptureState(dir); got != tc.active {
			t.Fatalf("capture value %q: active=%v", tc.value, got)
		}
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(path, 0o700); err != nil {
		t.Fatal(err)
	}
	if !sharedCaptureState(dir) {
		t.Fatal("unreadable existing capture parameter advertised an unsafe decoder")
	}
}
