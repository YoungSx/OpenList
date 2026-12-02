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
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

var detectThumbnailV4L2 = v4l2m2m.DetectForFFmpeg

func (d *Local) videoThumbnail(ctx context.Context, path string) (*bytes.Buffer, error) {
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
		Streams []struct {
			Codec  string `json:"codec_name"`
			PixFmt string `json:"pix_fmt"`
			Width  int    `json:"width"`
			Height int    `json:"height"`
		} `json:"streams"`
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
	if (d.VideoThumbHWAccel == "" || d.VideoThumbHWAccel == "auto") && ctx.Err() == nil &&
		v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		stream := probe.Streams[0]
		caps := detectThumbnailV4L2(ffmpeg)
		decoder := caps.Decoder(stream.Codec, stream.PixFmt, stream.Width, stream.Height)
		var thumb *bytes.Buffer
		if decoder != "" {
			hwCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
			thumb, _ = renderVideoThumbnail(hwCtx, ffmpeg, path, seek, decoder, caps.BufferOptions(decoder, false))
			cancel()
		}
		v4l2m2m.LocalDeviceSlot.Release(1)
		if thumb != nil {
			return thumb, nil
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return renderVideoThumbnail(ctx, ffmpeg, path, seek, "", nil)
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
