package v4l2m2m

import "testing"

func TestOutputSizeMatchesNearestDimensionRounding(t *testing.T) {
	for _, tc := range []struct {
		name                      string
		width, height             int
		scale                     string
		outputWidth, outputHeight int
	}{
		{"source", 1920, 1080, "", 1920, 1080},
		{"odd source stays unchanged", 1281, 721, "", 1281, 721},
		{"4k to 1080p", 3840, 2160, "1920:-2", 1920, 1080},
		{"nearest even height rounds down", 1920, 1080, "1000:-2", 1000, 562},
		{"nearest even height half rounds up", 1920, 1080, "1008:-2", 1008, 568},
		{"nearest even width rounds down", 1080, 1920, "-2:1000", 562, 1000},
		{"nearest even width half rounds up", 1080, 1920, "-2:1008", 568, 1008},
		{"nearest integer height rounds down", 5, 3, "2:-1", 2, 1},
		{"nearest integer height half rounds up", 4, 3, "2:-1", 2, 2},
		{"nearest integer width half rounds up", 3, 4, "-1:2", 2, 2},
		{"odd width above limit", 1281, 720, "1280:-2", 1280, 720},
		{"explicit odd normalization", 1280, 721, "1280:720", 1280, 720},
		{"explicit size with unknown source", 0, 0, "1280:720", 1280, 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			width, height, ok := OutputSize(tc.width, tc.height, tc.scale)
			if !ok || width != tc.outputWidth || height != tc.outputHeight {
				t.Fatalf("OutputSize = %dx%d, %v; want %dx%d", width, height, ok, tc.outputWidth, tc.outputHeight)
			}
		})
	}
}

func TestOutputSizeRejectsUnresolvedGeometry(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		scale         string
	}{
		{0, 0, ""}, {1920, 0, ""}, {0, 1080, "1920:-2"},
		{1920, 0, "-2:720"}, {1920, 1080, "min(1920,iw):-2"},
		{1920, 1080, "1920"}, {1920, 1080, "1920:-2:flags=lanczos"},
		{1920, 1080, "0:-2"}, {1920, 1080, "-2:-2"},
		{1920, 1080, "1280:-3"}, {4096, 2, "1280:-2"},
	} {
		if width, height, ok := OutputSize(tc.width, tc.height, tc.scale); ok {
			t.Errorf("unresolved geometry %+v accepted as %dx%d", tc, width, height)
		}
	}
}

func TestEncoderUsesActualRoundedOutputAtHardwareBoundary(t *testing.T) {
	for _, tc := range []struct {
		name                    string
		width, height           int
		scale                   string
		limitWidth, limitHeight uint32
		want                    string
	}{
		{"source fits smaller encoder", 1280, 720, "", 1280, 720, "h264_v4l2m2m"},
		{"rounded down height fits exactly", 1920, 1080, "1000:-2", 1000, 562, "h264_v4l2m2m"},
		{"rounded down height still exceeds limit", 1920, 1080, "1000:-2", 1000, 561, ""},
		{"half rounded up height fits exactly", 1920, 1080, "1008:-2", 1008, 568, "h264_v4l2m2m"},
		{"half rounded up height exceeds limit", 1920, 1080, "1008:-2", 1008, 566, ""},
		{"rounded down width fits exactly", 1080, 1920, "-2:1000", 562, 1000, "h264_v4l2m2m"},
		{"rounded up width exceeds limit", 1080, 1920, "-2:1008", 566, 1008, ""},
		{"normalized odd source fits", 1281, 721, "1280:720", 1280, 720, "h264_v4l2m2m"},
		{"portrait exceeds encoder height", 1080, 1920, "", 1920, 1088, ""},
		{"unknown scale stays software", 3840, 2160, "min(1920,iw):-2", 1920, 1088, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			caps := Caps{Encode: map[string]Size{"H264": {Width: tc.limitWidth, Height: tc.limitHeight}}}
			if got := caps.Encoder("h264", tc.width, tc.height, tc.scale); got != tc.want {
				t.Fatalf("Encoder = %q; want %q", got, tc.want)
			}
		})
	}
}
