package v4l2m2m

import (
	"os"
	"path/filepath"
	"testing"
)

func TestSharedCaptureAvailabilityKeepsOrdinaryDecodeEnabled(t *testing.T) {
	for _, tc := range []struct {
		name, shared, contiguous string
		available, active        bool
	}{
		{"per session", "Y", "N", true, false},
		{"legacy", "", "Y", true, true},
		{"neon", "N", "N", false, false},
		{"unavailable", "", "", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			for name, value := range map[string]string{"capture_shared": tc.shared, "capture_contiguous": tc.contiguous} {
				if value != "" {
					if err := os.WriteFile(filepath.Join(dir, name), []byte(value+"\n"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if got := sharedCaptureAvailable(dir); got != tc.available {
				t.Fatalf("shared availability %v, want %v", got, tc.available)
			}
			if got := sharedCaptureState(dir); got != tc.active {
				t.Fatalf("ordinary decode guard %v, want %v", got, tc.active)
			}
		})
	}
}
