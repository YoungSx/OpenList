//go:build !linux

package transcode

import (
	"context"
	"io"
)

func runLocalTranscode(ctx context.Context, _ *Job, _ Profile, _, _ float64, ffmpegPath string, args []string, stderr io.Writer) error {
	return runProcess(ctx, ffmpegPath, args, stderr)
}

func releaseLocalDevice(_ error, release func()) { release() }
