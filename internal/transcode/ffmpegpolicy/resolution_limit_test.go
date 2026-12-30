package ffmpegpolicy

import (
	"testing"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/ffmpegargs"
)

func TestResolutionLimitPreservesDownscaleCandidates(t *testing.T) {
	for _, tc := range []struct {
		name, profileName string
		width, height     int
		limit             int
		scales            []string
	}{
		{
			name: "720p below 1080p limit", profileName: "1080p", width: 1280, height: 720, limit: 1920,
			scales: []string{"", "854:-2", "640:-2", "426:-2", "320:-2"},
		},
		{
			name: "4k above 1080p limit", profileName: "1080p", width: 3840, height: 2160, limit: 1920,
			scales: []string{"1920:-2", "1280:-2", "854:-2", "640:-2", "426:-2", "320:-2"},
		},
		{
			name: "1080p above 720p limit", profileName: "720p", width: 1920, height: 1080, limit: 1280,
			scales: []string{"1280:-2", "854:-2", "640:-2", "426:-2", "320:-2"},
		},
		{
			name: "odd source below limit", profileName: "1080p", width: 1281, height: 721, limit: 1920,
			scales: []string{"1280:720", "854:-2", "640:-2", "426:-2", "320:-2"},
		},
		{
			name: "source profile", profileName: "source", width: 1920, height: 1080,
			scales: []string{"", "1280:-2", "854:-2", "640:-2", "426:-2", "320:-2"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probe := ffmpegargs.SourceProbe{Width: tc.width, Height: tc.height}
			scale, err := ffmpegargs.LimitScale(probe, tc.limit)
			if err != nil {
				t.Fatal(err)
			}
			profile := ffmpegargs.Profile{
				Name: tc.profileName, Scale: scale, VideoCodec: "h264", VideoBitrate: "1000k",
				AudioCodec: "aac", AudioBitrate: "96k", HWAccel: "v4l2m2m", RatePolicy: "downscale",
			}
			candidates, err := Candidates(profile, probe)
			if err != nil {
				t.Fatal(err)
			}
			if len(candidates) != len(tc.scales) {
				t.Fatalf("got %d candidates, want %d: %+v", len(candidates), len(tc.scales), candidates)
			}
			for i, candidate := range candidates {
				want := profile
				want.Scale = tc.scales[i]
				if candidate != want {
					t.Fatalf("candidate %d = %+v, want %+v", i, candidate, want)
				}
			}
		})
	}
}

func TestDownscaleRejectsInvalidExplicitHeight(t *testing.T) {
	probe := ffmpegargs.SourceProbe{Width: 1281, Height: 721}
	for _, scale := range []string{"1280:721", "1280:0", "1280:-1", "1280:invalid"} {
		if _, err := Candidates(ffmpegargs.Profile{Scale: scale}, probe); err == nil {
			t.Errorf("invalid output size %q accepted", scale)
		}
	}
}

func TestRotatedCandidatesStartAtDisplayWidth(t *testing.T) {
	probe := ffmpegargs.SourceProbe{Width: 1920, Height: 1080, Rotation: 90}
	scale, err := ffmpegargs.LimitScale(probe, 1280)
	if err != nil {
		t.Fatal(err)
	}
	candidates, err := Candidates(ffmpegargs.Profile{Scale: scale}, probe)
	if err != nil || len(candidates) != 5 || candidates[0].Scale != "" || candidates[1].Scale != "854:-2" {
		t.Fatalf("rotation selected a width above the source display width: %+v, %v", candidates, err)
	}
}

func TestUnprobedRateCandidatesPreserveConfiguredCeiling(t *testing.T) {
	probe := ffmpegargs.SourceProbe{}
	scale, err := ffmpegargs.LimitScale(probe, 854)
	if err != nil {
		t.Fatal(err)
	}
	profile := ffmpegargs.Profile{WidthLimit: 854, Scale: scale, VideoBitrate: "4000k", RatePolicy: "downscale"}
	candidates, err := Candidates(profile, probe)
	if err != nil || len(candidates) != 4 {
		t.Fatalf("unprobed input blocked rate selection: %v, %v", candidates, err)
	}
	for i, width := range []int{854, 640, 426, 320} {
		want := profile
		want.WidthLimit = width
		want.Scale, _ = ffmpegargs.LimitScale(probe, width)
		if candidates[i] != want {
			t.Fatalf("rate candidate changed the configured budget: %+v; want %+v", candidates[i], want)
		}
	}
}

func TestCandidatesAcceptHeightBoundPortraitScale(t *testing.T) {
	probe := ffmpegargs.SourceProbe{Width: 720, Height: 1280}
	scale, err := ffmpegargs.LimitScaleBounds(probe, 1920, 1080)
	if err != nil || scale != "-2:1080" {
		t.Fatalf("LimitScaleBounds = %q, %v; want -2:1080", scale, err)
	}
	profile := ffmpegargs.Profile{WidthLimit: 1920, HeightLimit: 1080, Scale: scale, VideoBitrate: "4000k", RatePolicy: "downscale"}
	candidates, err := Candidates(profile, probe)
	if err != nil {
		t.Fatal(err)
	}
	// Resolved starting width is 608, so smaller candidates are 426:-2 and 320:-2.
	wantScales := []string{"-2:1080", "426:-2", "320:-2"}
	if len(candidates) != len(wantScales) {
		t.Fatalf("got %d candidates, want %d: %+v", len(candidates), len(wantScales), candidates)
	}
	for i, want := range wantScales {
		if candidates[i].Scale != want {
			t.Fatalf("candidate %d scale = %q, want %q", i, candidates[i].Scale, want)
		}
	}
}
