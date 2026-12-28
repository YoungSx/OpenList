package transcode

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLocalWatcherPublishesFirstSealedSegment(t *testing.T) {
	cache := NewCache(t.TempDir(), 1)
	jc, err := cache.getOrCreate("sealed", "source")
	if err != nil {
		t.Fatal(err)
	}
	job := &Job{ID: "sealed", Output: OutputSpec{SegmentDuration: 6}, readyCh: make(chan struct{})}
	profile := Profile{Name: "source"}
	runner := NewLocalRunner(&Manager{Cache: cache})
	active := filepath.Join(jc.BaseDir, "seg-0.ts.tmp")
	if err := os.WriteFile(active, []byte("segment being written"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner.scanAndPublish(job, profile, jc.BaseDir, false)
	if got := cache.SegmentCount(job.ID, profile.Name); got != 0 {
		t.Fatalf("published active segment: %d", got)
	}
	select {
	case <-job.WaitReady():
		t.Fatal("active segment made playback ready")
	default:
	}
	sealed := filepath.Join(jc.BaseDir, "seg-0.ts")
	if err := os.Rename(active, sealed); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(jc.BaseDir, "seg-1.ts.tmp"), []byte("next active segment"), 0o600); err != nil {
		t.Fatal(err)
	}
	runner.scanAndPublish(job, profile, jc.BaseDir, false)
	segment, err := cache.GetSegment(job.ID, profile.Name, 0)
	if err != nil || segment.Path != sealed || segment.Duration != 6 {
		t.Fatalf("first sealed segment missing: %+v, %v", segment, err)
	}
	select {
	case <-job.WaitReady():
	default:
		t.Fatal("first sealed segment did not make playback ready")
	}
	if got := cache.SegmentCount(job.ID, profile.Name); got != 1 {
		t.Fatalf("published next active segment: %d", got)
	}
	jc.mu.RLock()
	defer jc.mu.RUnlock()
	if jc.final {
		t.Fatal("stream marked final while its next segment is active")
	}
}
