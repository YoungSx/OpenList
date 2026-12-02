package local

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image/png"
	"math"
	"os/exec"
	"strconv"
	"sync/atomic"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/errs"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
	log "github.com/sirupsen/logrus"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"
)

const videoThumbnailQueueTimeout = time.Minute

var (
	detectThumbnailV4L2      = v4l2m2m.DetectForFFmpegContext
	videoThumbnailSlot       = semaphore.NewWeighted(1)
	thumbnailUnsupported     = thumbnailEvent{sample: rate.Sometimes{First: 1, Interval: time.Minute}}
	thumbnailHardwareFailure = thumbnailEvent{sample: rate.Sometimes{First: 1, Interval: time.Minute}}
)

type thumbnailEvent struct {
	count  atomic.Uint64
	sample rate.Sometimes
}

func (e *thumbnailEvent) record(reason string, fallback bool) {
	count := e.count.Add(1)
	e.sample.Do(func() {
		log.WithFields(log.Fields{"reason": reason, "total": count, "software_fallback_allowed": fallback}).
			Warn("video thumbnail hardware decoding unavailable")
	})
}

type thumbnailVideoStream struct {
	Codec  string `json:"codec_name"`
	PixFmt string `json:"pix_fmt"`
	Width  int    `json:"width"`
	Height int    `json:"height"`
}

func (d *Local) videoThumbnail(ctx context.Context, path string) (*bytes.Buffer, error) {
	queue, cancelQueue := context.WithTimeout(ctx, videoThumbnailQueueTimeout)
	err := videoThumbnailSlot.Acquire(queue, 1)
	cancelQueue()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: video thumbnail queue is busy", errs.TemporaryCapacity)
	}
	defer videoThumbnailSlot.Release(1)
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	ffprobe := setting.GetStr(conf.TranscodeFFprobePath, "ffprobe")
	ffmpeg := setting.GetStr(conf.TranscodeFFmpegPath, "ffmpeg")
	output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-protocol_whitelist", "file",
		"-select_streams", "V:0", "-show_entries", "format=duration:stream=codec_name,pix_fmt,width,height",
		"-of", "json", "-i", path).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("probe video thumbnail: %w", err)
	}
	var probe struct {
		Format struct {
			Duration string `json:"duration"`
		} `json:"format"`
		Streams []thumbnailVideoStream `json:"streams"`
	}
	if err := json.Unmarshal(output, &probe); err != nil {
		return nil, fmt.Errorf("read video thumbnail probe: %w", err)
	}
	if len(probe.Streams) == 0 {
		return nil, fmt.Errorf("video thumbnail: no video stream")
	}
	duration, err := strconv.ParseFloat(probe.Format.Duration, 64)
	if err != nil || math.IsNaN(duration) || math.IsInf(duration, 0) || duration < 0 {
		return nil, fmt.Errorf("video thumbnail: invalid duration")
	}
	position := math.Min(d.videoThumbPos, duration)
	if d.videoThumbPosIsPercentage {
		position = d.videoThumbPos * duration
	}
	seek := strconv.FormatFloat(position, 'f', 6, 64)
	if d.VideoThumbHWAccel != "none" {
		thumb, err := d.hardwareVideoThumbnail(ctx, ffmpeg, path, seek, probe.Streams[0])
		if err != nil || thumb != nil {
			return thumb, err
		}
	}
	return renderVideoThumbnail(ctx, ffmpeg, path, seek, "", nil)
}

// TryAcquire leaves the hardware slot available to HLS callers already queued on it.
func waitForThumbnailHardware(ctx context.Context) error {
	if ctx.Err() == nil && v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		return nil
	}
	ticker := time.NewTicker(50 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		select {
		case <-ctx.Done():
		case <-ticker.C:
			if ctx.Err() == nil && v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
				return nil
			}
		}
	}
	return ctx.Err()
}

// A nil result with no error lets auto mode attempt software decoding.
func (d *Local) hardwareVideoThumbnail(ctx context.Context, executable, path, seek string, stream thumbnailVideoStream) (*bytes.Buffer, error) {
	wait, cancelWait := context.WithTimeout(ctx, 3*time.Second)
	err := waitForThumbnailHardware(wait)
	cancelWait()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("%w: video thumbnail hardware is busy", errs.TemporaryCapacity)
	}
	defer v4l2m2m.LocalDeviceSlot.Release(1)

	hwCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	caps := detectThumbnailV4L2(hwCtx, executable)
	decoder := caps.Decoder(stream.Codec, stream.PixFmt, stream.Width, stream.Height)
	var thumb *bytes.Buffer
	if decoder != "" {
		thumb, err = renderVideoThumbnail(hwCtx, executable, path, seek, decoder, caps.BufferOptions(decoder, false))
		if err == nil {
			return thumb, nil
		}
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}

	fallback := d.VideoThumbHWAccel != "hardware_only"
	if decoder == "" && hwCtx.Err() == nil {
		thumbnailUnsupported.record("unsupported", fallback)
		err = fmt.Errorf("%w: no hardware decoder for the video thumbnail", errs.NotSupport)
	} else {
		thumbnailHardwareFailure.record("decode_failed", fallback)
		if err == nil {
			err = hwCtx.Err()
		}
	}
	if fallback {
		return nil, nil
	}
	return nil, err
}

func renderVideoThumbnail(ctx context.Context, executable, path, seek, decoder string, bufferOptions []string) (*bytes.Buffer, error) {
	args := []string{"-nostdin", "-v", "error", "-filter_threads", "1", "-ss", seek, "-noaccurate_seek", "-protocol_whitelist", "file"}
	if decoder != "" {
		// Keep seek preroll timestamps in the source time base for V4L2.
		args = append(args, "-copyts", "-c:v", decoder)
		args = append(args, bufferOptions...)
	} else {
		args = append(args, "-threads", "2")
	}
	args = append(args, "-i", path, "-map", "0:V:0", "-frames:v", "1", "-fps_mode", "passthrough",
		"-vf", "scale=144:-1:flags=lanczos,setsar=1,format=rgb24", "-c:v", "png", "-threads:v", "1", "-f", "image2pipe", "pipe:1")
	output, err := exec.CommandContext(ctx, executable, args...).Output()
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, fmt.Errorf("render video thumbnail: %w", err)
	}
	if _, err := png.Decode(bytes.NewReader(output)); err != nil {
		return nil, fmt.Errorf("render video thumbnail: %w", err)
	}
	return bytes.NewBuffer(output), nil
}
