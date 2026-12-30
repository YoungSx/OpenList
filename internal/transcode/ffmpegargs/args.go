// Package ffmpegargs constructs HLS commands shared by local and remote workers.
package ffmpegargs

import (
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

// SourceProbe 可选源文件信息；转码入口只提供存储中已有的文件大小。
type SourceProbe struct {
	Duration     float64 `json:"duration"`      // 秒
	Size         int64   `json:"size"`          // 字节
	VideoCodec   string  `json:"video_codec"`   // h264 / hevc / av1 / vp9 ...
	VideoBitrate int64   `json:"video_bitrate"` // bps
	Width        int     `json:"width"`
	Height       int     `json:"height"`
	PixFmt       string  `json:"pix_fmt"` // yuv420p / yuv420p10le ...
	AudioCodec   string  `json:"audio_codec"`
	AudioBitrate int64   `json:"audio_bitrate"`
	FrameRate    string  `json:"frame_rate,omitempty"`
	Rotation     int     `json:"rotation,omitempty"` // display-matrix rotation in degrees
}

// DisplaySize matches FFmpeg's default autorotation while keeping coded
// dimensions available for decoder capability checks.
func (p SourceProbe) DisplaySize() (int, int) {
	if rotation := (p.Rotation%360 + 360) % 360; rotation == 90 || rotation == 270 {
		return p.Height, p.Width
	}
	return p.Width, p.Height
}

// Profile 输出转码档位
type Profile struct {
	Name         string `json:"name"`                  // 例如 1080p
	VideoCodec   string `json:"video_codec"`           // h264 / hevc / av1
	VideoBitrate string `json:"video_bitrate"`         // 例如 4000k
	Scale        string `json:"scale"`                  // 例如 1920:-2 或 -2:1080
	WidthLimit   int    `json:"width_limit,omitempty"`  // Runtime width ceiling for unprobed inputs.
	HeightLimit  int    `json:"height_limit,omitempty"` // Runtime height ceiling for unprobed inputs.
	AudioCodec   string `json:"audio_codec"`           // aac / mp3 / opus / copy
	AudioBitrate string `json:"audio_bitrate"`         // 例如 160k
	HWAccel      string `json:"hwaccel"`               // worker 端如何选择硬件加速
	RatePolicy   string `json:"rate_policy,omitempty"` // warn / fail / downscale
	PeakBitrate  string `json:"peak_bitrate,omitempty"`
	BufferSize   string `json:"buffer_size,omitempty"` // bits, like FFmpeg -bufsize
}

// Build constructs one HLS process without reading settings or probing devices.
func Build(source string, probe SourceProbe, profile Profile, segDur int, startTime, duration float64, startSeq int, segPattern, playlistPath string, v4l2 v4l2m2m.Caps) ([]string, error) {
	peak, buffer, err := RateLimits(profile)
	if err != nil {
		return nil, err
	}
	hw := strings.ToLower(profile.HWAccel)
	args := []string{"-y", "-loglevel", "warning"}

	// 输入侧硬件加速
	switch hw {
	case "nvenc":
		args = append(args, "-hwaccel", "cuda")
	case "qsv":
		args = append(args, "-hwaccel", "qsv")
	case "vaapi":
		args = append(args, "-hwaccel", "vaapi", "-hwaccel_output_format", "vaapi", "-vaapi_device", "/dev/dri/renderD128")
	case "amf":
		args = append(args, "-hwaccel", "d3d11va")
	case "videotoolbox":
		args = append(args, "-hwaccel", "videotoolbox")
	case "auto":
		args = append(args, "-hwaccel", "auto")
	}

	// V4L2 M2M 解码器不属于 -hwaccel，要在 -i 之前按源编码点名；设备不支持该源时软解
	decoder := v4l2.Decoder(probe.VideoCodec, probe.PixFmt, probe.Width, probe.Height)
	// Keep nonnegative timestamps into V4L2, then rebase before CFR encoding.
	copyTS := decoder != "" && startTime > 0.001

	// 【chunk 模式】input seek：放在 -i 之前，速度快，会按关键帧对齐
	// 注意 -ss 在 -i 之前是 input seek（用容器索引快速跳转），但落点是关键帧；
	// 我们通过 force_key_frames 保证每个 chunk 边界都有关键帧，所以这里精度足够。
	if startTime > 0.001 {
		args = append(args, "-ss", fmt.Sprintf("%.3f", startTime))
	}
	// 默认 input seek 把落点记为 0，落点前那几帧的 pts 是负数。FFmpeg 把负 pts
	// 交给 V4L2 时拆出负的微秒，内核按无符号换算成纳秒，这些帧的时间戳因此
	// 往后错 2^32 纳秒（32 位内核）或 2^32 微秒（64 位内核），trim 丢不掉，
	// 输出时间戳倒退，muxer 等音频时扣住编码器的全部输出缓冲，转码卡死。
	// -copyts 让解码器只收到非负的源时间戳；输出在过滤器中归零，再显式偏移。
	if copyTS {
		args = append(args, "-copyts")
	}

	// 输入：先限定协议白名单（输入选项，必须在 -i 之前），再指定输入
	args = append(args, "-protocol_whitelist", ProtocolWhitelistFor(source))
	if decoder != "" {
		args = append(args, "-c:v", decoder)
		args = append(args, v4l2.BufferOptions(decoder, false)...)
	}
	args = append(args, "-i", source)

	// 【chunk 模式】限定时长（output side 更精确）
	if duration > 0.001 {
		args = append(args, "-t", fmt.Sprintf("%.3f", duration))
	}

	// 视频编码器
	vcodec := pickEncoder(profile.VideoCodec, hw)
	// V4L2 M2M 编码器同样按设备声明来选，设备编不了该格式时回退软件编码
	outputWidth, outputHeight := probe.DisplaySize()
	enc := v4l2.Encoder(profile.VideoCodec, outputWidth, outputHeight, profile.Scale)
	if enc == "" && hw == "v4l2m2m" && (outputWidth <= 0 || outputHeight <= 0) {
		enc = v4l2.EncoderForUnprobedInput(profile.VideoCodec)
	}
	if enc != "" {
		vcodec = enc
	}
	if peak > 0 && strings.HasSuffix(vcodec, "_v4l2m2m") &&
		(profile.RatePolicy == "fail" || profile.PeakBitrate != "" || profile.BufferSize != "") {
		return nil, fmt.Errorf("official FFmpeg's V4L2 encoder does not map peak/buffer limits; use warn or an encoder with native rate-limit support")
	}
	args = append(args, "-c:v", vcodec)
	args = append(args, v4l2.BufferOptions(vcodec, true)...)
	switch {
	case strings.HasSuffix(vcodec, "_v4l2m2m"):
		// V4L2 M2M 编码器只收设备支持的原始格式，NV12 最通用，也正是硬解输出的格式。
		// V4L2 negotiates the profile with the driver.
		args = append(args, "-pix_fmt", "nv12")
		// Encoded packets retain scarce device buffers; flush interleave gaps.
		args = append(args, "-max_interleave_delta", "1")
	case strings.Contains(vcodec, "264"):
		// Keep software H.264 output compatible with browser decoders.
		args = append(args, "-profile:v", "high", "-level:v", "4.0", "-pix_fmt", "yuv420p")
	}
	if profile.VideoBitrate != "" {
		args = append(args, "-b:v", profile.VideoBitrate)
		// Upstream V4L2 wrappers do not forward peak/CPB constraints to drivers.
		if !strings.HasSuffix(vcodec, "_v4l2m2m") && (profile.RatePolicy == "" || profile.RatePolicy == "warn") {
			args = append(args, "-maxrate", profile.VideoBitrate, "-bufsize", profile.VideoBitrate)
		}
	}
	if peak > 0 && !strings.HasSuffix(vcodec, "_v4l2m2m") {
		args = append(args, "-maxrate", strconv.FormatInt(peak, 10),
			"-bufsize", strconv.FormatInt(buffer, 10))
	}
	videoFilter := ""
	if profile.Scale != "" {
		scale := profile.Scale
		if hw == "vaapi" || hw == "qsv" {
			// These paths receive numeric geometry rather than depending on
			// hardware-filter expression or negative-size support.
			if w, h, ok := v4l2m2m.OutputSize(outputWidth, outputHeight, scale); ok {
				scale = fmt.Sprintf("%d:%d", w, h)
			}
		}
		// 软件 / 硬件缩放
		switch hw {
		case "vaapi":
			videoFilter = "scale_vaapi=" + scale
		case "qsv":
			videoFilter = "scale_qsv=" + scale
		default:
			videoFilter = "scale=" + scale
		}
	}
	if copyTS {
		if videoFilter != "" {
			videoFilter += ","
		}
		videoFilter += "setpts=PTS-STARTPTS"
	}
	if videoFilter != "" {
		args = append(args, "-vf", videoFilter)
	}
	if preset := defaultPresetFor(vcodec); preset != "" {
		args = append(args, "-preset", preset)
	}

	// 音频
	// 【关键修复】不能使用 -c:a copy，因为浏览器 MSE 不支持 AC3/DTS/EAC3/TrueHD 等
	// 常见于 mkv 的音频编码。直接 copy 会导致 SourceBuffer.appendBuffer 失败
	// 触发 bufferAppendError 死循环。统一强制转 AAC 兼容所有浏览器。
	ac := profile.AudioCodec
	if ac == "" || ac == "copy" {
		ac = "aac"
	}
	args = append(args, "-c:a", ac)
	ab := profile.AudioBitrate
	if ab == "" {
		ab = "160k"
	}
	args = append(args, "-b:a", ab)
	// 强制立体声 + 48kHz，避免 5.1 声道 / 高采样率导致的兼容问题
	args = append(args, "-ac", "2", "-ar", "48000")
	if copyTS && probe.AudioCodec != "" {
		args = append(args, "-af", "asetpts=PTS-STARTPTS")
	}
	if ac == "aac" && startTime > 0.001 && duration > 0.001 {
		// AAC priming precedes the rebased chunk clock. Keep it at the
		// start of the stream and drop it at independent chunk boundaries.
		args = append(args, "-bsf:a", `noise=amount=0:drop=lt(dts\,0)`)
	}
	// 只输出音视频。源里有字幕时默认映射会带上一路字幕：播放端用不到，muxer
	// 还要为交错攒约 10 秒的包等字幕，首切片明显变慢；V4L2 M2M 编码器的输出包
	// 引用设备缓冲，被攒住时转码直接卡死。
	args = append(args, "-sn", "-dn")

	// HLS 输出
	if segDur <= 0 {
		segDur = 6
	}
	// CFR gives the encoder's rate budget and segment GOP the same media clock.
	fps, rate := outputFrameRate(probe.FrameRate)
	if probe.FrameRate != "" {
		args = append(args, "-r", rate)
	}
	args = append(args, "-fps_mode", "cfr")
	gop := int(math.Ceil(fps * float64(segDur)))
	args = append(args,
		"-g", strconv.Itoa(gop),
		"-keyint_min", strconv.Itoa(gop),
	)
	if !strings.HasSuffix(vcodec, "_v4l2m2m") {
		args = append(args, "-sc_threshold", "0")
	}
	args = append(args, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segDur))
	// 【chunk 模式 - 关键修复】input seek 后 ffmpeg 会把第一帧 PTS 重置为 0，
	// 这会导致 chunk-30 的切片在播放器看来是 PTS=0~60s（而不是 1800~1860s），
	// 进而触发 HLS.js bufferAppendError 或时间轴错位。
	// 解决方法：用 -output_ts_offset 让生成的切片时间戳偏移到原始位置。
	if startTime > 0.001 {
		args = append(args, "-output_ts_offset", fmt.Sprintf("%.3f", startTime))
	}
	if duration > 0.001 {
		// A chunk starts a new TS muxer. Signal its counter reset and keep
		// the same timestamp origin even when the first encoder DTS is negative.
		args = append(args, "-avoid_negative_ts", "disabled",
			"-hls_segment_options", "mpegts_flags=+initial_discontinuity:avoid_negative_ts=disabled")
	}
	args = append(args,
		"-f", "hls",
		"-hls_time", strconv.Itoa(segDur),
		"-hls_playlist_type", "vod",
		"-hls_segment_filename", segPattern,
		"-hls_flags", "independent_segments+temp_file",
	)
	// 【chunk 模式】指定起始切片编号，让全局切片编号连续
	if startSeq > 0 {
		args = append(args, "-start_number", strconv.Itoa(startSeq))
	}
	args = append(args, playlistPath)
	return args, nil
}

func outputFrameRate(rate string) (float64, string) {
	parts := strings.Split(rate, "/")
	if len(parts) == 2 {
		numerator, nerr := strconv.ParseUint(parts[0], 10, 32)
		denominator, derr := strconv.ParseUint(parts[1], 10, 32)
		if nerr == nil && derr == nil && numerator > 0 && denominator > 0 {
			fps := float64(numerator) / float64(denominator)
			if fps >= 1 && fps <= 240 {
				return fps, rate
			}
		}
	}
	return 30, "30/1"
}

// pickEncoder 根据视频编码 + HW 类型选择 ffmpeg 编码器
func pickEncoder(codec, hw string) string {
	codec = strings.ToLower(codec)
	switch codec {
	case "h264", "":
		switch hw {
		case "nvenc":
			return "h264_nvenc"
		case "qsv":
			return "h264_qsv"
		case "vaapi":
			return "h264_vaapi"
		case "amf":
			return "h264_amf"
		case "videotoolbox":
			return "h264_videotoolbox"
		default:
			return "libx264"
		}
	case "hevc", "h265":
		switch hw {
		case "nvenc":
			return "hevc_nvenc"
		case "qsv":
			return "hevc_qsv"
		case "vaapi":
			return "hevc_vaapi"
		case "amf":
			return "hevc_amf"
		case "videotoolbox":
			return "hevc_videotoolbox"
		default:
			return "libx265"
		}
	case "av1":
		switch hw {
		case "nvenc":
			return "av1_nvenc"
		case "qsv":
			return "av1_qsv"
		default:
			return "libsvtav1"
		}
	}
	return "libx264"
}

func defaultPresetFor(encoder string) string {
	if strings.Contains(encoder, "nvenc") {
		return "p5"
	}
	if strings.Contains(encoder, "qsv") {
		return "medium"
	}
	if strings.Contains(encoder, "amf") {
		return "balanced"
	}
	if strings.Contains(encoder, "videotoolbox") {
		return "medium"
	}
	if strings.HasSuffix(encoder, "_v4l2m2m") {
		return "" // V4L2 M2M 编码器没有 preset 选项
	}
	return "veryfast"
}
