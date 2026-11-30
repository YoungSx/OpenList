package ffmpegargs

import (
	"slices"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

func value(args []string, name string) string {
	if i := slices.Index(args, name); i >= 0 && i+1 < len(args) {
		return args[i+1]
	}
	return ""
}

func TestMesonQueueOptionsHaveCorrectInputAndOutputScope(t *testing.T) {
	caps := v4l2m2m.Caps{
		Decode:        map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1080}},
		Encode:        map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}},
		DecodeBuffers: map[string]v4l2m2m.QueueBuffers{"H264": {Capture: 24, Output: 2}},
		EncodeBuffers: map[string]v4l2m2m.QueueBuffers{"H264": {Output: 4}},
	}
	probe := SourceProbe{VideoCodec: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080}
	profile := Profile{VideoCodec: "h264", HWAccel: "v4l2m2m"}
	for _, known := range []bool{true, false} {
		if !known {
			caps.DecodeBuffers, caps.EncodeBuffers = nil, nil
		}
		args, err := Build("input.mp4", probe, profile, 2, 0, 60, 0, "s-%d.ts", "index.m3u8", caps)
		if err != nil {
			t.Fatal(err)
		}
		input := slices.Index(args, "-i")
		if value(args[input:], "-max_interleave_delta") != "1" ||
			slices.Contains(args[:input], "-max_interleave_delta") {
			t.Fatalf("hardware packets can remain held by the muxer: %v", args)
		}
		if known {
			if value(args[:input], "-num_capture_buffers") != "24" ||
				value(args[input:], "-num_output_buffers") != "4" ||
				value(args[:input], "-num_output_buffers") != "2" ||
				slices.Contains(args[input:], "-num_capture_buffers") {
				t.Fatalf("queue options have wrong scope: %v", args)
			}
		} else if slices.Contains(args, "-num_capture_buffers") ||
			slices.Contains(args, "-num_output_buffers") {
			t.Fatalf("unidentified driver received Meson queue sizes: %v", args)
		}
	}
}

func TestHLSCopyAudioUsesBrowserCompatibleEncoding(t *testing.T) {
	args, err := Build("https://media/movie.mkv", SourceProbe{AudioCodec: "dts"},
		Profile{VideoCodec: "h264", AudioCodec: "copy"}, 0, 0, 0, 0, "/tmp/seg-%d.ts", "/tmp/list.m3u8", v4l2m2m.Caps{})
	if err != nil {
		t.Fatal(err)
	}
	if value(args, "-c:a") != "aac" || value(args, "-ac") != "2" || value(args, "-ar") != "48000" {
		t.Fatalf("DTS would be copied into browser HLS: %v", args)
	}
	if value(args, "-hls_time") != "6" || value(args, "-hls_flags") != "independent_segments+temp_file" ||
		!slices.Contains(args, "-force_key_frames") || value(args, "-protocol_whitelist") != "http,https,tcp,tls" {
		t.Fatalf("HLS keyframe, publication or input safety settings lost: %v", args)
	}
	if slices.Contains(args, "-max_interleave_delta") {
		t.Fatalf("software encoder received hardware packet policy: %v", args)
	}
	if slices.Contains(args, "-avoid_negative_ts") || slices.Contains(args, "-hls_segment_options") {
		t.Fatalf("whole-file HLS received independent-chunk timestamps: %v", args)
	}
}

func TestIndependentChunksKeepTheSameMuxClock(t *testing.T) {
	for _, start := range []float64{0, 4} {
		args, err := Build("input.mp4", SourceProbe{FrameRate: "25/1"}, Profile{VideoCodec: "h264"},
			2, start, 4, int(start/2), "seg-%d.ts", "index.m3u8", v4l2m2m.Caps{})
		if err != nil {
			t.Fatal(err)
		}
		if value(args, "-avoid_negative_ts") != "disabled" ||
			value(args, "-hls_segment_options") != "mpegts_flags=+initial_discontinuity:avoid_negative_ts=disabled" {
			t.Fatalf("chunk at %.0f seconds does not preserve the mux clock: %v", start, args)
		}
	}
}

func TestAACPrimingFilterOnlyAppliesAfterTheFirstChunk(t *testing.T) {
	for _, tc := range []struct {
		start, duration float64
		codec           string
		drop            bool
	}{
		{0, 4, "aac", false},
		{4, 0, "aac", false},
		{4, 4, "aac", true},
		{4, 4, "copy", true},
		{4, 4, "mp3", false},
	} {
		args, err := Build("input.mp4", SourceProbe{AudioCodec: "aac"}, Profile{AudioCodec: tc.codec},
			2, tc.start, tc.duration, int(tc.start/2), "seg-%d.ts", "index.m3u8", v4l2m2m.Caps{})
		if err != nil {
			t.Fatal(err)
		}
		filter := value(args, "-bsf:a")
		if (filter != "") != tc.drop || tc.drop && filter != `noise=amount=0:drop=lt(dts\,0)` {
			t.Fatalf("unexpected audio filter for %+v: %v", tc, args)
		}
	}
}

func TestHardwareSeekUsesCorrectOutputTimeline(t *testing.T) {
	caps := v4l2m2m.Caps{Decode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1080}}, Encode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1080}}}
	args, err := Build("/media/movie.mp4", SourceProbe{VideoCodec: "h264", AudioCodec: "aac", PixFmt: "yuv420p", Width: 1920, Height: 1080},
		Profile{VideoCodec: "h264", HWAccel: "v4l2m2m"}, 2, 36, 12, 18, "/tmp/seg-%d.ts", "/tmp/list.m3u8", caps)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(args, "-copyts") || value(args, "-t") != "12.000" || value(args, "-output_ts_offset") != "36.000" ||
		value(args, "-vf") != "setpts=PTS-STARTPTS" || value(args, "-af") != "asetpts=PTS-STARTPTS" ||
		slices.Contains(args, "-start_at_zero") || slices.Contains(args, "-to") {
		t.Fatalf("hardware seek uses incorrect timeline: %v", args)
	}
	if value(args, "-start_number") != "18" || slices.Contains(args, "-profile:v") || slices.Contains(args, "-preset") || slices.Contains(args, "-sc_threshold") {
		t.Fatalf("hardware output received software-only options: %v", args)
	}
	if slices.Contains(args, "-maxrate") || slices.Contains(args, "-bufsize") {
		t.Fatalf("unsupported V4L2 peak constraints were passed: %v", args)
	}
}

func TestFrameRateAndGOPShareMediaClock(t *testing.T) {
	for _, tc := range []struct {
		source, output, gop string
	}{
		{"30/1", "30/1", "60"},
		{"30000/1001", "30000/1001", "60"},
		{"24000/1001", "24000/1001", "48"},
		{"25/1", "25/1", "50"},
		{"0/0", "30/1", "60"},
		{"-30/1", "30/1", "60"},
	} {
		args, err := Build("/media/movie.mp4", SourceProbe{FrameRate: tc.source},
			Profile{VideoCodec: "h264", VideoBitrate: "4000k"}, 2, 0, 0, 0,
			"/tmp/seg-%d.ts", "/tmp/list.m3u8", v4l2m2m.Caps{})
		if err != nil {
			t.Fatal(err)
		}
		if value(args, "-r") != tc.output || value(args, "-fps_mode") != "cfr" || value(args, "-g") != tc.gop {
			t.Fatalf("rate %s: %v", tc.source, args)
		}
		if value(args, "-maxrate") != "4000k" || value(args, "-bufsize") != "4000k" || value(args, "-sc_threshold") != "0" {
			t.Fatalf("software bitrate constraints lost: %v", args)
		}
	}
}
