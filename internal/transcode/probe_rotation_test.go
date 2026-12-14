package transcode

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
)

func TestProbeSourcePreservesCodedSizeAndReadsDisplayRotation(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake FFprobe uses a shell script")
	}
	t.Cleanup(op.Cache.ClearAll)
	for _, tc := range []struct {
		name, metadata string
		rotation       int
	}{
		{"display matrix", `,"side_data_list":[{"rotation":-90}]`, -90},
		{"legacy tag", `,"tags":{"rotate":"270"}`, 270},
		{"matrix takes precedence", `,"tags":{"rotate":"90"},"side_data_list":[{"rotation":0}]`, 0},
		{"no rotation", "", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "ffprobe")
			payload := `{"streams":[{"codec_type":"video","codec_name":"h264","width":1920,"height":1080` + tc.metadata + `}]}`
			if err := os.WriteFile(path, []byte("#!/bin/sh\ncat <<'JSON'\n"+payload+"\nJSON\n"), 0o700); err != nil {
				t.Fatal(err)
			}
			op.Cache.SetSetting(conf.TranscodeFFprobePath, &model.SettingItem{Key: conf.TranscodeFFprobePath, Value: path})
			probe, err := ProbeSource(filepath.Join(dir, "input.mp4"))
			if err != nil || probe.Width != 1920 || probe.Height != 1080 || probe.Rotation != tc.rotation {
				t.Fatalf("probe %+v, %v; want coded 1920x1080 rotation %d", probe, err, tc.rotation)
			}
		})
	}
}
