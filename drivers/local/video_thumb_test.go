package local

import (
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

func TestVideoThumbnail(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses shell fixtures")
	}
	dir := t.TempDir()
	t.Setenv("THUMB_FIXTURES", dir)
	write := func(name, contents string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(contents), 0o700); err != nil {
			t.Fatal(err)
		}
		return path
	}
	file, err := os.Create(filepath.Join(dir, "thumb.png"))
	if err != nil {
		t.Fatal(err)
	}
	err = png.Encode(file, image.NewRGBA(image.Rect(0, 0, 144, 81)))
	file.Close()
	if err != nil {
		t.Fatal(err)
	}
	probe := write("probe", `#!/bin/sh
printf '%s\n' '{"format":{"duration":"10.0"},"streams":[{"codec_name":"h264","pix_fmt":"yuv420p","width":320,"height":180}]}'
`)
	encoder := write("ffmpeg", `#!/bin/sh
printf '%s\n' "$*" >> "$THUMB_FIXTURES/calls"
case " $* " in
    *' h264_v4l2m2m '*) [ "$THUMB_EMPTY_HW" = 1 ] && exit 0 ;;
esac
exec cat "$THUMB_FIXTURES/thumb.png"
`)
	for key, value := range map[string]string{conf.TranscodeFFprobePath: probe, conf.TranscodeFFmpegPath: encoder} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key, Value: value})
	}
	t.Cleanup(op.Cache.ClearAll)
	oldDetect := detectThumbnailV4L2
	t.Cleanup(func() { detectThumbnailV4L2 = oldDetect })
	detectThumbnailV4L2 = func(path string) v4l2m2m.Caps {
		if path != encoder {
			t.Errorf("capability probe got executable %q", path)
		}
		return v4l2m2m.Caps{Decode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1080}}}
	}
	for _, tc := range []struct {
		name, addition string
		busy, emptyHW  bool
		attempts       []bool
	}{
		{"existing storage", `{}`, false, false, []bool{true}},
		{"explicit off", `{"video_thumb_hwaccel":"none"}`, false, false, []bool{false}},
		{"HLS holds device", `{}`, true, false, []bool{false}},
		{"empty hardware output", `{}`, false, true, []bool{true, false}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := write("calls", "")
			if tc.emptyHW {
				t.Setenv("THUMB_EMPTY_HW", "1")
			}
			if tc.busy {
				if !v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
					t.Fatal("device slot leaked")
				}
				defer v4l2m2m.LocalDeviceSlot.Release(1)
			}
			d := Local{videoThumbPos: .2, videoThumbPosIsPercentage: true}
			if err := json.Unmarshal([]byte(tc.addition), &d.Addition); err != nil {
				t.Fatal(err)
			}
			thumb, err := d.videoThumbnail(t.Context(), filepath.Join(dir, "movie.mp4"))
			if err != nil || thumb.Len() == 0 {
				t.Fatalf("thumbnail: %v", err)
			}
			log, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(strings.TrimSpace(string(log)), "\n")
			if len(lines) != len(tc.attempts) {
				t.Fatalf("FFmpeg commands: %q", lines)
			}
			for i, hw := range tc.attempts {
				if strings.Contains(lines[i], "-copyts -c:v h264_v4l2m2m -i") != hw ||
					!strings.Contains(lines[i], "-ss 2.000000 -noaccurate_seek") ||
					!strings.Contains(lines[i], "-map 0:V:0 -frames:v 1 -fps_mode passthrough") {
					t.Errorf("FFmpeg command %d: %s", i, lines[i])
				}
			}
		})
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (&Local{}).videoThumbnail(ctx, filepath.Join(dir, "movie.mp4")); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled request: %v", err)
	}
	if !v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		t.Fatal("device slot leaked")
	}
	v4l2m2m.LocalDeviceSlot.Release(1)
}
