package ffmpegargs

import (
	"fmt"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

// LimitScale applies a width ceiling, deferring unknown geometry to FFmpeg.
// A zero ceiling preserves the source profile, including odd source dimensions.
func LimitScale(probe SourceProbe, maxWidth int) (string, error) {
	if maxWidth == 0 {
		return "", nil
	}
	sourceWidth, sourceHeight := probe.DisplaySize()
	if maxWidth < 2 {
		return "", fmt.Errorf("output resolution limit must be at least 2 pixels")
	}
	if sourceWidth <= 0 || sourceHeight <= 0 {
		// FFmpeg evaluates iw/ih after opening the input. Clamp both dimensions
		// to the source and keep them even, without a separate source probe.
		return fmt.Sprintf("'trunc(min(iw,%d)/2)*2':'min(trunc(ih/2)*2,max(2,round(ih*ow/iw/2)*2))'", maxWidth/2*2), nil
	}
	if sourceWidth < 2 || sourceHeight < 2 {
		return "", fmt.Errorf("source dimensions must be at least 2x2")
	}
	if sourceWidth <= maxWidth && sourceWidth%2 == 0 && sourceHeight%2 == 0 {
		return "", nil
	}
	width := min(sourceWidth, maxWidth) / 2 * 2
	if sourceWidth <= maxWidth {
		// Only remove the last odd column/row; never enlarge an odd source.
		return fmt.Sprintf("%d:%d", width, sourceHeight/2*2), nil
	}
	scale := fmt.Sprintf("%d:-2", width)
	_, height, _ := v4l2m2m.OutputSize(sourceWidth, sourceHeight, scale)
	if height < 2 || height > sourceHeight/2*2 {
		// -2 rounds to the nearest even height. Bound it for very shallow
		// images and a source just one pixel wider than the ceiling.
		return fmt.Sprintf("%d:%d", width, min(max(height, 2), sourceHeight/2*2)), nil
	}
	// Retain -2 for rate-policy candidates and the shared runtime's existing
	// exact-ratio admission checks.
	return scale, nil
}
