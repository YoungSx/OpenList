package transcode

import (
	"reflect"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestBuildProfileAppliesOutputWidthLimit(t *testing.T) {
	t.Cleanup(op.Cache.ClearAll)
	// Cache all profile settings so these unit tests do not require a database.
	for _, key := range []string{conf.TranscodeOutputCodec, conf.TranscodeOutputBitrate,
		conf.TranscodeOutputAudioCodec, conf.TranscodeOutputAudioBitrate, conf.TranscodeHWAccel,
		conf.TranscodeRatePolicy, conf.TranscodePeakBitrate, conf.TranscodeBufferSize} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key})
	}
	for _, tc := range []struct {
		resolution, name, scale string
		width, height           int
	}{
		{"1920x1080", "1080p", "", 1280, 720},
		{"1920x1080", "1080p", "", 1920, 1080},
		{"1920x1080", "1080p", "1920:-2", 3840, 2160},
		{"1280x720", "720p", "1280:-2", 1920, 1080},
		{"3840x2160", "2160p", "", 1920, 1080},
		{"2560x1440", "1440p", "2560:-2", 3840, 2160},
		{"854x480", "480p", "-2:480", 1920, 1080},
		{"1920x1080", "1080p", "-2:1080", 1080, 1920},
		{"1920x1080", "1080p", "-2:1080", 720, 1280},
		{"1280x720", "720p", "-2:720", 1080, 1920},
		{"1920x1080", "1080p", "1280:720", 1281, 721},
		{"1920x1080", "1080p", "1280:720", 1280, 721},
		{"source", "source", "", 3840, 2160},
		{"source", "source", "", 1281, 721},
		{"source", "source", "", 0, 0},
		{"unknown", "default", "", 1280, 720},
	} {
		t.Run(tc.resolution+"/"+tc.scale, func(t *testing.T) {
			op.Cache.SetSetting(conf.TranscodeOutputResolution, &model.SettingItem{Key: conf.TranscodeOutputResolution, Value: tc.resolution})
			profile, err := BuildProfile(SourceProbe{Width: tc.width, Height: tc.height})
			if err != nil || profile.Name != tc.name || profile.Scale != tc.scale {
				t.Fatalf("got %+v, %v; want name=%s scale=%q", profile, err, tc.name, tc.scale)
			}
		})
	}
}

func TestBuildProfileKeepsSourceSettings(t *testing.T) {
	t.Cleanup(op.Cache.ClearAll)
	for key, value := range map[string]string{
		conf.TranscodeOutputResolution: "source",
		conf.TranscodeOutputCodec:      "hevc", conf.TranscodeOutputBitrate: "3000k",
		conf.TranscodeOutputAudioCodec: "aac", conf.TranscodeOutputAudioBitrate: "96k",
		conf.TranscodeHWAccel: "qsv", conf.TranscodeRatePolicy: "downscale",
		conf.TranscodePeakBitrate: "4000k", conf.TranscodeBufferSize: "8000k",
	} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key, Value: value})
	}
	want := Profile{Name: "source", VideoCodec: "hevc", VideoBitrate: "3000k", AudioCodec: "aac", AudioBitrate: "96k",
		HWAccel: "qsv", RatePolicy: "downscale", PeakBitrate: "4000k", BufferSize: "8000k"}
	profile, err := BuildProfile(SourceProbe{})
	if err != nil || !reflect.DeepEqual(profile, want) {
		t.Fatalf("source profile changed: %+v, %v", profile, err)
	}
}

func TestBuildProfileDefersUnknownDimensionsToFFmpeg(t *testing.T) {
	t.Cleanup(op.Cache.ClearAll)
	for _, key := range []string{conf.TranscodeOutputCodec, conf.TranscodeOutputBitrate,
		conf.TranscodeOutputAudioCodec, conf.TranscodeOutputAudioBitrate, conf.TranscodeHWAccel,
		conf.TranscodeRatePolicy, conf.TranscodePeakBitrate, conf.TranscodeBufferSize} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key})
	}
	op.Cache.SetSetting(conf.TranscodeOutputResolution, &model.SettingItem{Key: conf.TranscodeOutputResolution, Value: "1920x1080"})
	profile, err := BuildProfile(SourceProbe{})
	if err != nil || !strings.Contains(profile.Scale, "min(1920,") || !strings.Contains(profile.Scale, "min(1080,") ||
		profile.WidthLimit != 1920 || profile.HeightLimit != 1080 {
		t.Fatalf("unknown source must use a runtime bounding box: %+v, %v", profile, err)
	}
}

func TestDecideFiltersAfterProbe(t *testing.T) {
	for key, value := range map[string]string{
		conf.TranscodeEnabled: "true", conf.TranscodeMinSizeGB: "5",
		conf.TranscodeSourceExtensions: "mkv", conf.TranscodeSourceCodecs: "hevc",
		conf.TranscodeMinBitrateMbps: "20",
	} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key, Value: value})
	}
	t.Cleanup(op.Cache.ClearAll)
	r := DecideRequest{FileName: "movie.mkv", FileSize: 6 << 30}
	if result := Decide(r); !result.NeedTranscode {
		t.Fatalf("pre-probe filtering failed: %+v", result)
	}
	for _, tc := range []struct {
		codec  string
		rate   int64
		need   bool
		reason string
	}{
		{"h264", 25_000_000, false, "codec not in list"},
		{"hevc", 10_000_000, false, "bitrate below threshold"},
		{"hevc", 25_000_000, true, "ok"},
	} {
		r.Probe = SourceProbe{VideoCodec: tc.codec, VideoBitrate: tc.rate}
		if result := Decide(r); result.NeedTranscode != tc.need || result.Reason != tc.reason {
			t.Errorf("codec=%s bitrate=%d: %+v", tc.codec, tc.rate, result)
		}
	}
}
