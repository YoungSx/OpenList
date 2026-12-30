package handles

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	_ "github.com/OpenListTeam/OpenList/v4/drivers/local"
	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/db"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode"
	"github.com/gin-gonic/gin"
	"github.com/glebarez/sqlite"
	"gorm.io/gorm"
)

func TestTranscodePlayStartsWithoutOpeningTheSource(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake ffprobe uses a shell script")
	}
	gin.SetMode(gin.TestMode)
	database, err := gorm.Open(sqlite.Open(":memory:"), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	conf.Conf = conf.DefaultConfig(t.TempDir())
	db.Init(database)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "movie.mkv"), []byte("test source"), 0o600); err != nil {
		t.Fatal(err)
	}
	addition, _ := json.Marshal(map[string]string{"root_folder_path": root})
	mount := "/transcode-filter-test"
	id, err := op.CreateStorage(context.Background(), model.Storage{Driver: "Local", MountPath: mount, Addition: string(addition)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_ = op.DeleteStorageById(context.Background(), id)
		op.Cache.ClearAll()
	})
	probePath := filepath.Join(t.TempDir(), "ffprobe")
	for key, value := range map[string]string{
		conf.TranscodeEnabled: "true", conf.TranscodeRunMode: "remote",
		conf.TranscodeMinSizeGB: "0", conf.TranscodeMinBitrateMbps: "20",
		conf.TranscodeSourceCodecs: "hevc", conf.TranscodeSourceExtensions: "mkv",
		conf.TranscodeFFprobePath: probePath, conf.TranscodeCachePath: t.TempDir(),
		conf.TranscodeOutputResolution: "1920x1080",
	} {
		op.Cache.SetSetting(key, &model.SettingItem{Key: key, Value: value})
	}
	user := &model.User{Username: "test-admin", BasePath: "/", Role: model.ADMIN}
	marker := filepath.Join(t.TempDir(), "probe-called")
	if err := os.WriteFile(probePath, []byte("#!/bin/sh\ntouch '"+marker+"'\nkill -KILL $$\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	var firstJob string
	for range 2 {
		response := invokeHandler(t, user, map[string]string{"path": mount + "/movie.mkv"}, TranscodePlay)
		var result struct {
			Code int `json:"code"`
			Data struct {
				Transcode bool   `json:"transcode"`
				JobID     string `json:"job_id"`
			} `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil || result.Code != 200 || !result.Data.Transcode || result.Data.JobID == "" {
			t.Fatalf("unprobed source was rejected: %s (error %v)", response.Body.String(), err)
		}
		job, ok := transcode.Default().Scheduler.Get(result.Data.JobID)
		if !ok || !strings.HasPrefix(job.SourceURL, "http") || strings.Contains(job.SourceURL, root) {
			t.Fatal("remote worker received a Master-only file path")
		}
		if job.Probe != (transcode.SourceProbe{Size: int64(len("test source"))}) || len(job.Profiles) != 1 ||
			!strings.Contains(job.Profiles[0].Scale, "min(1920,") || !strings.Contains(job.Profiles[0].Scale, "min(1080,") ||
			job.Profiles[0].WidthLimit != 1920 || job.Profiles[0].HeightLimit != 1080 {
			t.Fatalf("job depends on probed metadata: probe=%+v profiles=%+v", job.Probe, job.Profiles)
		}
		if firstJob != "" && firstJob != job.ID {
			t.Fatal("repeated playback did not reuse its job")
		}
		firstJob = job.ID
	}
	transcode.Default().Scheduler.Cancel(firstJob)
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("playback executed ffprobe: %v", err)
	}
}
