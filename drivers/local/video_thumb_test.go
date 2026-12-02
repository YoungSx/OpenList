package local

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/png"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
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
if [ "${THUMB_BATCH:-0}" = 1 ]; then
    mkdir "$THUMB_FIXTURES/active" || exit 1
    printf '%s\n' "$*" >> "$THUMB_FIXTURES/probes"
fi
printf '%s\n' '{"format":{"duration":"10.0"},"streams":[{"codec_name":"h264","pix_fmt":"yuv420p","width":320,"height":180}]}'
`)
	encoder := write("ffmpeg", `#!/bin/sh
printf '%s\n' "$*" >> "$THUMB_FIXTURES/calls"
if [ "${THUMB_BATCH:-0}" = 1 ]; then
    sleep 0.04
    rmdir "$THUMB_FIXTURES/active" || exit 1
fi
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
	detectThumbnailV4L2 = func(_ context.Context, path string) v4l2m2m.Caps {
		if path != encoder {
			t.Errorf("capability probe got executable %q", path)
		}
		if os.Getenv("THUMB_UNSUPPORTED") == "1" {
			return v4l2m2m.Caps{}
		}
		return v4l2m2m.Caps{Decode: map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1080}}}
	}
	for _, tc := range []struct {
		name, addition             string
		busy, emptyHW, unsupported bool
		attempts                   []bool
		wantErr                    error
	}{
		{name: "existing storage", addition: `{}`, attempts: []bool{true}},
		{name: "explicit off", addition: `{"video_thumb_hwaccel":"none"}`, attempts: []bool{false}},
		{name: "HLS holds device", addition: `{}`, busy: true, wantErr: errs.TemporaryCapacity},
		{name: "empty hardware output", addition: `{}`, emptyHW: true, attempts: []bool{true, false}},
		{name: "strict hardware success", addition: `{"video_thumb_hwaccel":"hardware_only"}`, attempts: []bool{true}},
		{name: "strict hardware rejects empty output", addition: `{"video_thumb_hwaccel":"hardware_only"}`, emptyHW: true, attempts: []bool{true}},
		{name: "automatic unsupported fallback", addition: `{}`, unsupported: true, attempts: []bool{false}},
		{name: "strict hardware unsupported", addition: `{"video_thumb_hwaccel":"hardware_only"}`, unsupported: true, wantErr: errs.NotSupport},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := write("calls", "")
			if tc.emptyHW {
				t.Setenv("THUMB_EMPTY_HW", "1")
			}
			if tc.unsupported {
				t.Setenv("THUMB_UNSUPPORTED", "1")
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
			switch {
			case tc.wantErr != nil:
				if !errors.Is(err, tc.wantErr) || thumb != nil {
					t.Fatalf("thumbnail = %v, %v, want %v", thumb, err, tc.wantErr)
				}
			case tc.emptyHW && d.VideoThumbHWAccel == "hardware_only":
				if err == nil || thumb != nil {
					t.Fatal("hardware_only accepted an empty image")
				}
			case err != nil || thumb.Len() == 0:
				t.Fatalf("thumbnail: %v", err)
			}
			log, err := os.ReadFile(calls)
			if err != nil {
				t.Fatal(err)
			}
			var lines []string
			if len(log) != 0 {
				lines = strings.Split(strings.TrimSpace(string(log)), "\n")
			}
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

	t.Run("36 distinct files across two mounts", func(t *testing.T) {
		oldVideos := conf.SlicesMap[conf.VideoTypes]
		conf.SlicesMap[conf.VideoTypes] = []string{"mp4"}
		t.Cleanup(func() { conf.SlicesMap[conf.VideoTypes] = oldVideos })
		t.Setenv("THUMB_BATCH", "1")
		probes := write("probes", "")
		calls := write("calls", "")
		mounts := [2]Local{{Addition: Addition{VideoThumbHWAccel: "none"}}, {Addition: Addition{VideoThumbHWAccel: "none"}}}
		for i := range mounts {
			mounts[i].MountPath = fmt.Sprintf("/thumbnail-batch-%d", i)
			mounts[i].RootFolderPath = dir
			mounts[i].thumbTokenBucket = NewStaticTokenBucket(16)
		}
		start := make(chan struct{})
		var work sync.WaitGroup
		for i := range 36 {
			name := fmt.Sprintf("movie-%d.mp4", i)
			write(name, "")
			work.Go(func() {
				<-start
				link, _, err := op.Link(t.Context(), &mounts[i%len(mounts)], "/"+name, model.LinkArgs{Type: "thumb"})
				if err != nil {
					t.Errorf("file %d: %v", i, err)
					return
				}
				defer link.Close()
				if link.ContentLength == 0 {
					t.Errorf("file %d: empty thumbnail", i)
				}
			})
		}
		close(start)
		work.Wait()
		for _, path := range []string{probes, calls} {
			contents, err := os.ReadFile(path)
			if err != nil || strings.Count(string(contents), "\n") != 36 {
				t.Fatalf("%s: expected 36 runs, got %d (%v)", path, strings.Count(string(contents), "\n"), err)
			}
		}
	})

	t.Run("cancel before starting ffprobe", func(t *testing.T) {
		t.Setenv("THUMB_BATCH", "1")
		probes := write("probes", "")
		if !videoThumbnailSlot.TryAcquire(1) {
			t.Fatal("video thumbnail slot leaked")
		}
		defer videoThumbnailSlot.Release(1)
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		_, err := (&Local{}).videoThumbnail(ctx, filepath.Join(dir, "movie.mp4"))
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("got %v, want deadline exceeded", err)
		}
		data, err := os.ReadFile(probes)
		if err != nil || len(data) != 0 {
			t.Fatalf("unexpected probe: %q (%v)", data, err)
		}
	})

	t.Run("disk cache bypasses generation queue", func(t *testing.T) {
		mount := Local{
			Addition:         Addition{ThumbCacheFolder: dir},
			thumbTokenBucket: NewStaticTokenBucket(1),
		}
		file := &model.Object{Name: "cached.mp4", Path: filepath.Join(dir, "cached.mp4")}
		data, err := os.ReadFile(filepath.Join(dir, "thumb.png"))
		if err != nil {
			t.Fatal(err)
		}
		if err := writeThumbCache(mount.thumbCachePath(file.Path), data); err != nil {
			t.Fatal(err)
		}
		<-mount.thumbTokenBucket.Take()
		defer mount.thumbTokenBucket.Put()
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		link, err := mount.Link(ctx, file, model.LinkArgs{Type: "thumb"})
		if err != nil {
			t.Fatal(err)
		}
		defer link.Close()
		if link.ContentLength != int64(len(data)) || link.Header.Get("Content-Type") != "image/png" {
			t.Fatalf("unexpected cached link: %d %s", link.ContentLength, link.Header.Get("Content-Type"))
		}
	})

	t.Run("concurrent links share one generation", func(t *testing.T) {
		oldVideos := conf.SlicesMap[conf.VideoTypes]
		conf.SlicesMap[conf.VideoTypes] = []string{"mp4"}
		t.Cleanup(func() { conf.SlicesMap[conf.VideoTypes] = oldVideos })
		t.Setenv("THUMB_BATCH", "1")
		probes := write("probes", "")
		write("same.mp4", "")
		mount := Local{
			Storage:          model.Storage{MountPath: "/thumbnail-test"},
			Addition:         Addition{VideoThumbHWAccel: "none"},
			thumbTokenBucket: NewStaticTokenBucket(16),
		}
		mount.RootFolderPath = dir
		var work sync.WaitGroup
		start := make(chan struct{})
		results := make(chan *model.Link, 12)
		for range 12 {
			work.Go(func() {
				<-start
				link, _, err := op.Link(t.Context(), &mount, "/same.mp4", model.LinkArgs{Type: "thumb"})
				if err != nil {
					t.Error(err)
					return
				}
				results <- link
			})
		}
		close(start)
		work.Wait()
		close(results)
		for link := range results {
			link.Close()
		}
		data, err := os.ReadFile(probes)
		if err != nil || strings.Count(string(data), "\n") != 1 {
			t.Fatalf("expected one ffprobe invocation: %q (%v)", data, err)
		}
	})
}
