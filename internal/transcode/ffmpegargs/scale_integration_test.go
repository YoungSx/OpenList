package ffmpegargs

import (
	"context"
	"encoding/json"
	"fmt"
	"os/exec"
	"path/filepath"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

func TestResolutionLimitProducesExpectedFFmpegOutput(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires host FFprobe")
	}
	for _, tc := range []struct {
		name                             string
		width, height, limit, outW, outH int
		rotation                         int
	}{
		{"720p below 1080p", 1280, 720, 1920, 1280, 720, 0},
		{"4k to 1080p", 3840, 2160, 1920, 1920, 1080, 0},
		{"1080p to 720p", 1920, 1080, 1280, 1280, 720, 0},
		{"source", 1280, 720, 0, 1280, 720, 0},
		{"odd width and height", 1281, 721, 1920, 1280, 720, 0},
		{"odd height", 1280, 721, 1920, 1280, 720, 0},
		{"odd source above limit", 1281, 721, 1280, 1280, 720, 0},
		{"portrait width limit", 720, 1280, 1920, 720, 1280, 0},
		{"nearest even height", 1920, 1080, 854, 854, 480, 0},
		{"rotated portrait below limit", 1920, 1080, 1280, 1080, 1920, 90},
		{"rotated landscape above limit", 1080, 1920, 1280, 1280, 720, -90},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			input := filepath.Join(dir, "input.nut")
			// RGB rawvideo preserves odd source dimensions without chroma rounding.
			cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i",
				fmt.Sprintf("testsrc=size=%dx%d:rate=10", tc.width, tc.height),
				"-frames:v", "1", "-c:v", "rawvideo", "-threads", "1", input)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate source: %v: %s", err, output)
			}
			if tc.rotation != 0 {
				encoded := filepath.Join(dir, "coded.mp4")
				if output, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", input,
					"-c:v", "libx264", "-pix_fmt", "yuv420p", "-threads", "1", encoded).CombinedOutput(); err != nil {
					t.Fatalf("encode rotation fixture: %v: %s", err, output)
				}
				input = filepath.Join(dir, "rotated.mp4")
				if output, err := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-display_rotation", fmt.Sprint(tc.rotation),
					"-i", encoded, "-c:v", "copy", input).CombinedOutput(); err != nil {
					t.Fatalf("set display rotation: %v: %s", err, output)
				}
			}
			probe := SourceProbe{Width: tc.width, Height: tc.height, FrameRate: "10/1", Rotation: tc.rotation}
			// Deliberately omit source dimensions: only FFmpeg opens the input.
			scale, err := LimitScale(SourceProbe{}, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			playlist := filepath.Join(dir, "playlist.m3u8")
			args, err := Build(input, probe, Profile{VideoCodec: "h264", Scale: scale},
				2, 0, 0, 0, filepath.Join(dir, "seg-%d.ts"), playlist, v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			args = append([]string{"-threads", "1", "-filter_threads", "1"}, args...)
			if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("transcode: %v: %s", err, output)
			}
			output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0",
				"-count_frames", "-show_entries", "stream=width,height,nb_read_frames", "-of", "json", playlist).CombinedOutput()
			if err != nil {
				t.Fatalf("probe output: %v: %s", err, output)
			}
			var result struct {
				Streams []struct {
					Width, Height int
					Frames        string `json:"nb_read_frames"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(err)
			}
			if len(result.Streams) != 1 || result.Streams[0].Width != tc.outW || result.Streams[0].Height != tc.outH || result.Streams[0].Frames != "1" {
				t.Fatalf("unexpected decoded output: %s; want %dx%d, one frame", output, tc.outW, tc.outH)
			}
		})
	}
}

func TestResolutionBoundsProducesExpectedFFmpegOutput(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires host FFprobe")
	}
	for _, tc := range []struct {
		name                             string
		width, height, maxW, maxH        int
		outW, outH                       int
	}{
		{"portrait 720x1280 in 1920x1080", 720, 1280, 1920, 1080, 606, 1080},
		{"portrait 1080x1920 in 1920x1080", 1080, 1920, 1920, 1080, 606, 1080},
		{"landscape 1280x720 in 1920x1080", 1280, 720, 1920, 1080, 1280, 720},
		{"landscape 1920x1080 in 1920x1080", 1920, 1080, 1920, 1080, 1920, 1080},
		{"landscape 3840x2160 in 1920x1080", 3840, 2160, 1920, 1080, 1920, 1080},
		{"portrait 1080x1920 in 1280x720", 1080, 1920, 1280, 720, 404, 720},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			dir := t.TempDir()
			input := filepath.Join(dir, "input.nut")
			cmd := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-f", "lavfi", "-i",
				fmt.Sprintf("testsrc=size=%dx%d:rate=10", tc.width, tc.height),
				"-frames:v", "1", "-c:v", "rawvideo", "-threads", "1", input)
			if output, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("generate source: %v: %s", err, output)
			}
			// Omit source dimensions so FFmpeg evaluates the runtime box expression.
			scale, err := LimitScaleBounds(SourceProbe{}, tc.maxW, tc.maxH)
			if err != nil {
				t.Fatal(err)
			}
			playlist := filepath.Join(dir, "playlist.m3u8")
			args, err := Build(input, SourceProbe{FrameRate: "10/1"}, Profile{VideoCodec: "h264", Scale: scale},
				2, 0, 0, 0, filepath.Join(dir, "seg-%d.ts"), playlist, v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			args = append([]string{"-threads", "1", "-filter_threads", "1"}, args...)
			if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
				t.Fatalf("transcode: %v: %s", err, output)
			}
			output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0",
				"-count_frames", "-show_entries", "stream=width,height,nb_read_frames", "-of", "json", playlist).CombinedOutput()
			if err != nil {
				t.Fatalf("probe output: %v: %s", err, output)
			}
			var result struct {
				Streams []struct {
					Width, Height int
					Frames        string `json:"nb_read_frames"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(output, &result); err != nil {
				t.Fatal(err)
			}
			if len(result.Streams) != 1 || result.Streams[0].Width != tc.outW || result.Streams[0].Height != tc.outH || result.Streams[0].Frames != "1" {
				t.Fatalf("unexpected decoded output: %s; want %dx%d, one frame", output, tc.outW, tc.outH)
			}
		})
	}
}
