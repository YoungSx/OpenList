package ffmpegargs

import (
	"slices"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

func TestLimitScale(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		width, height, maxWidth   int
		scale                     string
		outputWidth, outputHeight int
	}{
		{"720p below 1080p limit", 1280, 720, 1920, "", 1280, 720},
		{"1080p at limit", 1920, 1080, 1920, "", 1920, 1080},
		{"4k to 1080p", 3840, 2160, 1920, "1920:-2", 1920, 1080},
		{"1080p to 720p", 1920, 1080, 1280, "1280:-2", 1280, 720},
		{"source", 3840, 2160, 0, "", 3840, 2160},
		{"source preserves odd dimensions", 1281, 721, 0, "", 1281, 721},
		{"odd width and height below limit", 1281, 721, 1920, "1280:720", 1280, 720},
		{"odd height below limit", 1280, 721, 1920, "1280:720", 1280, 720},
		{"odd width above limit", 1281, 720, 1280, "1280:-2", 1280, 720},
		{"odd width and height above limit", 1281, 721, 1280, "1280:-2", 1280, 720},
		{"portrait below width limit", 1080, 1920, 1920, "", 1080, 1920},
		{"portrait above width limit", 2160, 3840, 1920, "1920:-2", 1920, 3414},
		{"odd width limit rounds down", 1920, 1080, 1281, "1280:-2", 1280, 720},
		{"shallow source stays encodable", 4096, 2, 1280, "1280:2", 1280, 2},
		{"shallow odd height never grows", 8, 3, 6, "6:-2", 6, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := SourceProbe{Width: tc.width, Height: tc.height}
			scale, err := LimitScale(probe, tc.maxWidth)
			if err != nil || scale != tc.scale {
				t.Fatalf("LimitScale = %q, %v; want %q", scale, err, tc.scale)
			}
			width, height, ok := v4l2m2m.OutputSize(probe.Width, probe.Height, scale)
			if !ok || width != tc.outputWidth || height != tc.outputHeight {
				t.Fatalf("output = %dx%d, %v; want %dx%d", width, height, ok, tc.outputWidth, tc.outputHeight)
			}
			if tc.maxWidth != 0 && (width > tc.width || height > tc.height || width > tc.maxWidth || width%2 != 0 || height%2 != 0) {
				t.Fatalf("limited output enlarged the source or lost even alignment: %dx%d", width, height)
			}
		})
	}
}

func TestLimitScaleDefersUnknownDimensionsToFFmpeg(t *testing.T) {
	for _, probe := range []SourceProbe{{}, {Width: 1280}, {Height: 720}} {
		if scale, err := LimitScale(probe, 1920); err != nil || !strings.Contains(scale, "min(iw,1920)") {
			t.Errorf("unknown geometry %+v blocked: %q, %v", probe, scale, err)
		}
		if scale, err := LimitScale(probe, 0); err != nil || scale != "" {
			t.Errorf("source profile changed for %+v: %q, %v", probe, scale, err)
		}
	}
	for _, probe := range []SourceProbe{{Width: 1, Height: 720}, {Width: 1280, Height: 1}} {
		if scale, err := LimitScale(probe, 1920); err == nil || scale != "" {
			t.Errorf("unusable source dimensions accepted: %q, %v", scale, err)
		}
	}
	for _, limit := range []int{-1, 1} {
		if scale, err := LimitScale(SourceProbe{}, limit); err == nil || scale != "" {
			t.Errorf("invalid limit %d was accepted: %q, %v", limit, scale, err)
		}
	}
}

func TestUnprobedInputKeepsHardwareEncodingAndRatePolicy(t *testing.T) {
	scale, err := LimitScale(SourceProbe{}, 1920)
	if err != nil {
		t.Fatal(err)
	}
	caps := v4l2m2m.Caps{Encode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}},
		EncodeBuffers: map[string]v4l2m2m.QueueBuffers{"H264": {Capture: 6, Output: 4}}}
	profile := Profile{VideoCodec: "h264", HWAccel: "v4l2m2m", Scale: scale, VideoBitrate: "4000k", RatePolicy: "warn"}
	args, err := Build("https://media.test/movie.mkv", SourceProbe{}, profile, 6, 0, 0, 0, "seg-%d.ts", "index.m3u8", caps)
	if err != nil {
		t.Fatal(err)
	}
	if value(args, "-c:v") != "h264_v4l2m2m" || value(args, "-pix_fmt") != "nv12" || value(args, "-num_capture_buffers") != "6" || value(args, "-b:v") != "4000k" || slices.Contains(args, "-maxrate") {
		t.Fatalf("hardware encoding or warn policy lost: %v", args)
	}
	if slices.Contains(args, "-r") {
		t.Fatal("unprobed input was forced to a guessed frame rate")
	}
	profile.RatePolicy = "fail"
	if _, err := Build("movie.mkv", SourceProbe{}, profile, 6, 0, 0, 0, "seg-%d.ts", "index.m3u8", caps); err == nil {
		t.Fatal("unprobed input bypassed hardware rate-limit validation")
	}
	profile.RatePolicy = "warn"
	profile.VideoCodec = "hevc"
	args, err = Build("movie.mkv", SourceProbe{}, profile, 6, 0, 0, 0, "seg-%d.ts", "index.m3u8", caps)
	if err != nil || value(args, "-c:v") != "libx265" {
		t.Fatalf("unsupported hardware codec did not keep software fallback: %v, %v", args, err)
	}
}

func TestResolutionLimitCommandsAcrossEncoders(t *testing.T) {
	for _, hw := range []string{"none", "vaapi", "qsv", "v4l2m2m"} {
		t.Run(hw, func(t *testing.T) {
			for _, tc := range []struct {
				name                    string
				width, height, maxWidth int
				software, hardware      string
			}{
				{"720p below limit", 1280, 720, 1920, "", ""},
				{"4k to 1080p", 3840, 2160, 1920, "1920:-2", "1920:1080"},
				{"1080p to 720p", 1920, 1080, 1280, "1280:-2", "1280:720"},
				{"source", 3840, 2160, 0, "", ""},
				{"source preserves odd dimensions", 1281, 721, 0, "", ""},
				{"odd height", 1280, 721, 1920, "1280:720", "1280:720"},
				{"odd width and height", 1281, 721, 1920, "1280:720", "1280:720"},
				{"odd width above limit", 1281, 720, 1280, "1280:-2", "1280:720"},
				{"portrait below width limit", 1080, 1920, 1920, "", ""},
				{"portrait above width limit", 2160, 3840, 1920, "1920:-2", "1920:3414"},
			} {
				t.Run(tc.name, func(t *testing.T) {
					probe := SourceProbe{VideoCodec: "hevc", PixFmt: "yuv420p", Width: tc.width, Height: tc.height}
					scale, err := LimitScale(probe, tc.maxWidth)
					if err != nil {
						t.Fatal(err)
					}
					profile := Profile{VideoCodec: "h264", HWAccel: hw, Scale: scale}
					caps := v4l2m2m.Caps{}
					if hw == "v4l2m2m" {
						caps.Encode = map[string]v4l2m2m.Size{"H264": {Width: 4096, Height: 4096}}
					}
					args, err := Build("input.mp4", probe, profile, 2, 0, 4, 0, "seg-%d.ts", "playlist.m3u8", caps)
					if err != nil {
						t.Fatal(err)
					}
					filter := ""
					if tc.software != "" {
						switch hw {
						case "vaapi":
							filter = "scale_vaapi=" + tc.hardware
						case "qsv":
							filter = "scale_qsv=" + tc.hardware
						default:
							filter = "scale=" + tc.software
						}
					}
					if got := value(args, "-vf"); got != filter {
						t.Fatalf("video filter = %q, want %q: %v", got, filter, args)
					}
					encoder := map[string]string{"none": "libx264", "vaapi": "h264_vaapi", "qsv": "h264_qsv", "v4l2m2m": "h264_v4l2m2m"}[hw]
					if got := value(args[slices.Index(args, "-i"):], "-c:v"); got != encoder {
						t.Fatalf("encoder = %q, want %q: %v", got, encoder, args)
					}
				})
			}
		})
	}
}

func TestResolutionLimitKeeps720pHardwareEncoderAndSeekTimeline(t *testing.T) {
	probe := SourceProbe{VideoCodec: "hevc", PixFmt: "yuv420p", Width: 1280, Height: 720}
	scale, err := LimitScale(probe, 1920)
	if err != nil {
		t.Fatal(err)
	}
	caps := v4l2m2m.Caps{
		Decode: map[string]v4l2m2m.Size{"HEVC": {Width: 1280, Height: 720}},
		Encode: map[string]v4l2m2m.Size{"H264": {Width: 1280, Height: 720}},
	}
	for _, start := range []float64{0, 6} {
		args, err := Build("input.mp4", probe, Profile{VideoCodec: "h264", HWAccel: "v4l2m2m", Scale: scale},
			2, start, 4, 0, "seg-%d.ts", "playlist.m3u8", caps)
		if err != nil {
			t.Fatal(err)
		}
		input := slices.Index(args, "-i")
		if value(args[:input], "-c:v") != "hevc_v4l2m2m" || value(args[input:], "-c:v") != "h264_v4l2m2m" {
			t.Fatalf("720p source lost hardware acceleration under a 1080p limit: %v", args)
		}
		filter := ""
		if start > 0 {
			filter = "setpts=PTS-STARTPTS"
		}
		if value(args, "-vf") != filter {
			t.Fatalf("unnecessary scaling or missing seek timestamp filter: %v", args)
		}
	}
}

func TestSourceLimitPreservesExistingCommands(t *testing.T) {
	for _, hw := range []string{"none", "vaapi", "qsv", "v4l2m2m"} {
		for _, probe := range []SourceProbe{{}, {Width: 1281, Height: 721}, {Width: 3840, Height: 2160}} {
			profile := Profile{VideoCodec: "h264", HWAccel: hw, VideoBitrate: "2000k"}
			before, err := Build("input.mp4", probe, profile, 2, 0, 4, 0, "seg-%d.ts", "playlist.m3u8", v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			profile.Scale, err = LimitScale(probe, 0)
			if err != nil {
				t.Fatal(err)
			}
			after, err := Build("input.mp4", probe, profile, 2, 0, 4, 0, "seg-%d.ts", "playlist.m3u8", v4l2m2m.Caps{})
			if err != nil || !slices.Equal(before, after) {
				t.Fatalf("source commands changed for %s, %+v: %v\nbefore %v\nafter %v", hw, probe, err, before, after)
			}
		}
	}
}

func TestRotationUsesDisplayWidthForLimitAndEncoder(t *testing.T) {
	for _, rotation := range []int{90, -90, 270, -270, 450} {
		probe := SourceProbe{VideoCodec: "h264", PixFmt: "yuv420p", Width: 1920, Height: 1080, Rotation: rotation}
		width, height := probe.DisplaySize()
		if width != 1080 || height != 1920 {
			t.Fatalf("rotation %d: display size %dx%d", rotation, width, height)
		}
		scale, err := LimitScale(probe, 1280)
		if err != nil || scale != "" {
			t.Fatalf("rotated portrait was enlarged: %q, %v", scale, err)
		}
		for _, hw := range []string{"none", "vaapi", "qsv", "v4l2m2m"} {
			caps := v4l2m2m.Caps{}
			if hw == "v4l2m2m" {
				caps.Decode = map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}}
				caps.Encode = map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}}
			}
			args, err := Build("input.mp4", probe, Profile{VideoCodec: "h264", HWAccel: hw, Scale: scale},
				2, 0, 4, 0, "seg-%d.ts", "playlist.m3u8", caps)
			if err != nil || value(args, "-vf") != "" {
				t.Fatalf("%s: rotated source received scale: %v, %v", hw, args, err)
			}
			if hw == "v4l2m2m" {
				input := slices.Index(args, "-i")
				if value(args[:input], "-c:v") != "h264_v4l2m2m" || value(args[input:], "-c:v") != "libx264" {
					t.Fatalf("coded decoder/display encoder limits were mixed: %v", args)
				}
			}
		}
	}
	for _, rotation := range []int{0, 180, -180, 360} {
		probe := SourceProbe{Width: 1920, Height: 1080, Rotation: rotation}
		if width, height := probe.DisplaySize(); width != 1920 || height != 1080 {
			t.Fatalf("rotation %d incorrectly swapped dimensions", rotation)
		}
	}
	probe := SourceProbe{Width: 2160, Height: 3840, Rotation: 90}
	scale, err := LimitScale(probe, 1920)
	for _, hw := range []string{"vaapi", "qsv"} {
		args, buildErr := Build("input.mp4", probe, Profile{HWAccel: hw, Scale: scale},
			2, 0, 4, 0, "seg-%d.ts", "playlist.m3u8", v4l2m2m.Caps{})
		want := "scale_" + hw + "=1920:1080"
		if err != nil || buildErr != nil || value(args, "-vf") != want {
			t.Fatalf("%s: rotated numeric scale %v, %v, %v; want %s", hw, args, err, buildErr, want)
		}
	}
}

func TestLimitScaleBoundsPortraitAndHardwareEncoder(t *testing.T) {
	caps := v4l2m2m.Caps{
		Decode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}},
		Encode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}},
	}
	for _, tc := range []struct {
		name                      string
		width, height, rotation   int
		maxW, maxH                int
		scale                     string
		outputWidth, outputHeight int
	}{
		{"portrait 720x1280 fits 1080p box", 720, 1280, 0, 1920, 1080, "-2:1080", 608, 1080},
		{"portrait 1080x1920 fits 1080p box", 1080, 1920, 0, 1920, 1080, "-2:1080", 608, 1080},
		{"portrait 4k fits 1080p box", 2160, 3840, 0, 1920, 1080, "-2:1080", 608, 1080},
		{"portrait 1080x1920 fits 720p box", 1080, 1920, 0, 1280, 720, "-2:720", 406, 720},
		{"tall box 1000x1200 fits 1080p box", 1000, 1200, 0, 1920, 1080, "-2:1080", 900, 1080},
		{"rotated 1920x1080 fits 1080p box", 1920, 1080, 90, 1920, 1080, "-2:1080", 608, 1080},
		{"landscape 1280x720 unchanged", 1280, 720, 0, 1920, 1080, "", 1280, 720},
		{"landscape 1920x1080 unchanged", 1920, 1080, 0, 1920, 1080, "", 1920, 1080},
		{"landscape 3840x2160 fits 1080p box", 3840, 2160, 0, 1920, 1080, "1920:-2", 1920, 1080},
		{"odd portrait inside box trims only odd pixels", 719, 1079, 0, 1920, 1080, "718:1078", 718, 1078},
		{"extreme tall portrait stays encodable", 3, 4096, 0, 1920, 1080, "2:1080", 2, 1080},
		{"portrait slightly taller than box", 720, 1081, 0, 1920, 1080, "-2:1080", 720, 1080},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := SourceProbe{VideoCodec: "h264", PixFmt: "yuv420p", Width: tc.width, Height: tc.height, Rotation: tc.rotation}
			scale, err := LimitScaleBounds(probe, tc.maxW, tc.maxH)
			if err != nil || scale != tc.scale {
				t.Fatalf("LimitScaleBounds = %q, %v; want %q", scale, err, tc.scale)
			}
			dw, dh := probe.DisplaySize()
			ow, oh, ok := v4l2m2m.OutputSize(dw, dh, scale)
			if !ok || ow != tc.outputWidth || oh != tc.outputHeight {
				t.Fatalf("output = %dx%d, %v; want %dx%d", ow, oh, ok, tc.outputWidth, tc.outputHeight)
			}
			if ow > tc.maxW || oh > tc.maxH || ow > dw || oh > dh || ow%2 != 0 || oh%2 != 0 {
				t.Fatalf("output out of bounds or enlarged: %dx%d (box %dx%d, src %dx%d)", ow, oh, tc.maxW, tc.maxH, dw, dh)
			}
			if got := caps.Encoder("h264", dw, dh, scale); got != "h264_v4l2m2m" {
				t.Fatalf("hardware encoder rejected fitted output %dx%d (scale=%q): %q", ow, oh, scale, got)
			}
		})
	}
	if _, err := LimitScaleBounds(SourceProbe{}, 1920, -1); err == nil {
		t.Fatal("negative height limit accepted")
	}
	if _, err := LimitScaleBounds(SourceProbe{}, 1920, 1); err == nil {
		t.Fatal("height limit 1 accepted")
	}
	if _, err := LimitScaleBounds(SourceProbe{}, 0, 1080); err == nil {
		t.Fatal("zero width with nonzero height accepted")
	}
}
