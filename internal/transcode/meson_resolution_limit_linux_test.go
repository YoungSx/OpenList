//go:build linux

package transcode

import (
	"path/filepath"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/ffmpegargs"
)

func TestMesonSharedResolutionLimit(t *testing.T) {
	for _, tc := range []struct {
		name                 string
		width, height, limit int
		scale, outputSize    string
	}{
		{"720p below 1080p limit", 1280, 720, 1920, "", "1280x720"},
		{"1080p above 720p limit", 1920, 1080, 1280, "1280:-2", "1280x720"},
		{"1080p at limit", 1920, 1080, 1920, "", "1920x1080"},
		{"nonexact downscale keeps FFmpeg fallback", 1920, 1080, 1000, "1000:-2", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, profile, _ := sharedTestInputs(t)
			job.Probe.Width, job.Probe.Height = tc.width, tc.height
			scale, err := ffmpegargs.LimitScale(job.Probe, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			if scale != tc.scale {
				t.Fatalf("scale = %q, want %q", scale, tc.scale)
			}
			profile.Scale = scale
			dir := filepath.Dir(job.SourceURL)
			args, err := ffmpegargs.Build(job.SourceURL, job.Probe, profile, 2, 0, 60, 0,
				filepath.Join(dir, "seg-%d.ts"), filepath.Join(dir, "playlist.m3u8"), sharedDeviceCaps())
			if err != nil {
				t.Fatal(err)
			}
			producer := mesonSharedArgs(job, profile, 0, 60, "ffmpeg", args)
			if tc.outputSize == "" {
				if producer != nil {
					t.Fatalf("nonexact scale admitted to shared runtime: %v", producer)
				}
				if w, h := sharedOutputSize(job.Probe, scale); w != 0 || h != 0 {
					t.Fatalf("nonexact scale resolved to %dx%d", w, h)
				}
				return
			}
			if producer == nil || optionValue(producer, "--size") != tc.outputSize {
				t.Fatalf("producer = %v, want --size %s", producer, tc.outputSize)
			}
			if scale == "" && optionValue(args, "-vf") != "" {
				t.Fatalf("source-sized FFmpeg path unnecessarily scales: %v", args)
			}
		})
	}
}

func TestMesonSharedRotationKeepsOrdinaryFFmpeg(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	for _, rotation := range []int{90, -90, 180, 270} {
		job.Probe.Rotation = rotation
		if mesonSharedArgs(job, profile, 0, 60, "ffmpeg", args) != nil {
			t.Fatalf("rotation %d was admitted to a producer without autorotation", rotation)
		}
	}
}
