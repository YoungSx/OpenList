package ffmpegargs

import (
	"fmt"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

// LimitScale applies a width ceiling, deferring unknown geometry to FFmpeg.
// A zero ceiling preserves the source profile, including odd source dimensions.
func LimitScale(probe SourceProbe, maxWidth int) (string, error) {
	return LimitScaleBounds(probe, maxWidth, 0)
}

// LimitScaleBounds fits the display size inside maxWidth x maxHeight without
// enlarging it and keeps both dimensions even. A zero maxHeight applies only
// maxWidth; zero for both preserves the source profile (including odd sizes).
func LimitScaleBounds(probe SourceProbe, maxWidth, maxHeight int) (string, error) {
	if maxWidth == 0 && maxHeight == 0 {
		return "", nil
	}
	if maxWidth < 2 || maxHeight < 0 || maxHeight == 1 {
		return "", fmt.Errorf("output resolution limit must be at least 2 pixels")
	}
	sourceWidth, sourceHeight := probe.DisplaySize()
	if sourceWidth <= 0 || sourceHeight <= 0 {
		// FFmpeg evaluates iw/ih after opening the input. Clamp both dimensions
		// to the source and keep them even, without a separate source probe.
		wLimit := maxWidth / 2 * 2
		if maxHeight == 0 {
			return fmt.Sprintf("'trunc(min(iw,%d)/2)*2':'min(trunc(ih/2)*2,max(2,round(ih*ow/iw/2)*2))'", wLimit), nil
		}
		hLimit := maxHeight / 2 * 2
		return fmt.Sprintf("'max(2,trunc(min(iw,min(%d,iw*%d/ih))/2)*2)':'max(2,trunc(min(ih,min(%d,ih*%d/iw))/2)*2)'",
			wLimit, hLimit, hLimit, wLimit), nil
	}
	if sourceWidth < 2 || sourceHeight < 2 {
		return "", fmt.Errorf("source dimensions must be at least 2x2")
	}
	fitsWidth := sourceWidth <= maxWidth
	fitsHeight := maxHeight == 0 || sourceHeight <= maxHeight
	if fitsWidth && fitsHeight && sourceWidth%2 == 0 && sourceHeight%2 == 0 {
		return "", nil
	}
	if fitsWidth && fitsHeight {
		// Only remove the last odd column/row; never enlarge an odd source.
		return fmt.Sprintf("%d:%d", sourceWidth/2*2, sourceHeight/2*2), nil
	}
	if maxHeight > 0 && int64(sourceHeight)*int64(maxWidth) > int64(sourceWidth)*int64(maxHeight) {
		height := min(sourceHeight, maxHeight) / 2 * 2
		scale := fmt.Sprintf("-2:%d", height)
		width, _, _ := v4l2m2m.OutputSize(sourceWidth, sourceHeight, scale)
		maxEvenWidth := min(sourceWidth, maxWidth) / 2 * 2
		if width < 2 || width > maxEvenWidth {
			return fmt.Sprintf("%d:%d", min(max(width, 2), maxEvenWidth), height), nil
		}
		return scale, nil
	}
	width := min(sourceWidth, maxWidth) / 2 * 2
	scale := fmt.Sprintf("%d:-2", width)
	_, height, _ := v4l2m2m.OutputSize(sourceWidth, sourceHeight, scale)
	maxEvenHeight := sourceHeight / 2 * 2
	if maxHeight > 0 {
		maxEvenHeight = min(sourceHeight, maxHeight) / 2 * 2
	}
	if height < 2 || height > maxEvenHeight {
		// -2 rounds to the nearest even height. Bound it for very shallow
		// images and a source just one pixel wider than the ceiling.
		return fmt.Sprintf("%d:%d", width, min(max(height, 2), maxEvenHeight)), nil
	}
	// Retain -2 for rate-policy candidates and the shared runtime's existing
	// exact-ratio admission checks.
	return scale, nil
}
