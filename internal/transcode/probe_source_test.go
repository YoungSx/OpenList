package transcode

import (
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestProbeSourceReadsCompleteLocalMetadata(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	output, err := exec.Command(ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi",
		"-i", "testsrc2=size=96x64:rate=30", "-f", "lavfi", "-i",
		"sine=frequency=997:sample_rate=48000", "-t", "0.8", "-c:v", "libx264",
		"-threads", "1", "-bf", "0", "-g", "6", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "160k", "-ac", "2", source).CombinedOutput()
	if err != nil {
		t.Fatalf("fixture: %v: %s", err, output)
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires host ffprobe")
	}
	op.Cache.SetSetting(conf.TranscodeFFprobePath,
		&model.SettingItem{Key: conf.TranscodeFFprobePath, Value: ffprobe})
	t.Cleanup(op.Cache.ClearAll)
	probe, err := ProbeSource(source)
	if err != nil {
		t.Fatal(err)
	}
	if probe.VideoCodec != "h264" || probe.Width != 96 || probe.Height != 64 ||
		probe.PixFmt != "yuv420p" || probe.FrameRate != "30/1" ||
		probe.AudioCodec != "aac" || probe.Duration <= 0 || probe.Size <= 0 {
		t.Fatalf("incomplete probe: %+v", probe)
	}
	for _, remote := range []string{"http://127.0.0.1/x.mp4", "https://example.invalid/x.mp4", "relative.mp4"} {
		if _, err := ProbeSource(remote); err == nil {
			t.Fatalf("remote source %q was opened", remote)
		}
	}
	if _, err := os.Stat(source); err != nil {
		t.Fatal(err)
	}
}
