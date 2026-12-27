package transcode

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
)

// ProbeSource calls ffprobe for the source metadata that shared admission
// needs. Only local, absolute sources are opened; remote URLs stay unprobed.
func ProbeSource(url string) (SourceProbe, error) {
	if !ValidSourceInput(url) || !strings.HasPrefix(url, "/") {
		return SourceProbe{}, fmt.Errorf("unsupported probe source")
	}
	probePath := setting.GetStr(conf.TranscodeFFprobePath, "ffprobe")
	args := []string{
		"-v", "error",
		"-protocol_whitelist", ProtocolWhitelistFor(url),
		"-show_entries", "format=duration,size,bit_rate:stream=codec_type,codec_name,bit_rate,width,height,pix_fmt,avg_frame_rate,r_frame_rate:stream_side_data=rotation:stream_tags=rotate",
		"-of", "json",
		url,
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := exec.CommandContext(ctx, probePath, args...).Output()
	if err != nil {
		return SourceProbe{}, err
	}
	var raw struct {
		Format struct {
			Duration string `json:"duration"`
			Size     string `json:"size"`
			BitRate  string `json:"bit_rate"`
		} `json:"format"`
		Streams []struct {
			CodecType    string `json:"codec_type"`
			CodecName    string `json:"codec_name"`
			BitRate      string `json:"bit_rate"`
			Width        int    `json:"width"`
			Height       int    `json:"height"`
			PixFmt       string `json:"pix_fmt"`
			AvgFrameRate string `json:"avg_frame_rate"`
			FrameRate    string `json:"r_frame_rate"`
			SideData     []struct {
				Rotation *float64 `json:"rotation"`
			} `json:"side_data_list"`
			Tags struct {
				Rotate string `json:"rotate"`
			} `json:"tags"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(out, &raw); err != nil {
		return SourceProbe{}, err
	}
	p := SourceProbe{}
	p.Duration, _ = strconv.ParseFloat(raw.Format.Duration, 64)
	p.Size, _ = strconv.ParseInt(raw.Format.Size, 10, 64)
	p.VideoBitrate, _ = strconv.ParseInt(raw.Format.BitRate, 10, 64)
	for _, s := range raw.Streams {
		if s.CodecType == "video" && p.VideoCodec == "" {
			p.VideoCodec = s.CodecName
			p.Width = s.Width
			p.Height = s.Height
			p.Rotation, _ = strconv.Atoi(s.Tags.Rotate)
			for _, data := range s.SideData {
				if data.Rotation != nil {
					p.Rotation = int(math.Round(*data.Rotation))
					break
				}
			}
			p.PixFmt = s.PixFmt
			p.FrameRate = s.AvgFrameRate
			if p.FrameRate == "" || p.FrameRate == "0/0" {
				p.FrameRate = s.FrameRate
			}
			if bitrate, err := strconv.ParseInt(s.BitRate, 10, 64); err == nil && bitrate > 0 {
				p.VideoBitrate = bitrate
			}
		}
		if s.CodecType == "audio" && p.AudioCodec == "" {
			p.AudioCodec = s.CodecName
			p.AudioBitrate, _ = strconv.ParseInt(s.BitRate, 10, 64)
		}
	}
	return p, nil
}
