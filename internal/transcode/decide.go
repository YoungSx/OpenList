package transcode

import (
	"strings"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/ffmpegargs"
)

// DecideRequest 决策器输入
type DecideRequest struct {
	FileName string
	FileSize int64       // 字节
	Probe    SourceProbe // 可选；为空则只用大小+后缀判断
}

// DecideResult 决策结果
type DecideResult struct {
	NeedTranscode bool
	Reason        string
}

// Decide 根据全局设置判断是否需要走转码
func Decide(r DecideRequest) DecideResult {
	if !setting.GetBool(conf.TranscodeEnabled) {
		return DecideResult{false, "transcode disabled"}
	}
	// 1. 大小阈值
	minGB := setting.GetInt(conf.TranscodeMinSizeGB, 5)
	if minGB > 0 {
		minBytes := int64(minGB) * 1024 * 1024 * 1024
		if r.FileSize > 0 && r.FileSize < minBytes {
			return DecideResult{false, "size below threshold"}
		}
	}
	// 2. 后缀过滤
	exts := splitCSV(setting.GetStr(conf.TranscodeSourceExtensions))
	if len(exts) > 0 {
		ext := strings.ToLower(strings.TrimPrefix(getExt(r.FileName), "."))
		if !containsFold(exts, ext) {
			return DecideResult{false, "extension not in list"}
		}
	}
	// 3. 编码过滤（仅当 probe 提供时）
	codecs := splitCSV(setting.GetStr(conf.TranscodeSourceCodecs))
	if r.Probe.VideoCodec != "" && len(codecs) > 0 {
		if !containsFold(codecs, r.Probe.VideoCodec) {
			return DecideResult{false, "codec not in list"}
		}
	}
	// 4. 码率过滤（仅当 probe 提供时）
	minBR := setting.GetInt(conf.TranscodeMinBitrateMbps, 0)
	if minBR > 0 && r.Probe.VideoBitrate > 0 {
		if r.Probe.VideoBitrate < int64(minBR)*1_000_000 {
			return DecideResult{false, "bitrate below threshold"}
		}
	}
	return DecideResult{true, "ok"}
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		p = strings.TrimSpace(p)
		if p != "" {
			out = append(out, p)
		}
	}
	return out
}

func containsFold(arr []string, v string) bool {
	for _, a := range arr {
		if strings.EqualFold(a, v) {
			return true
		}
	}
	return false
}

func getExt(name string) string {
	i := strings.LastIndex(name, ".")
	if i < 0 {
		return ""
	}
	return name[i:]
}

// BuildProfile fits the display dimensions inside the configured resolution
// box without enlarging the source. Unknown source dimensions are resolved by
// FFmpeg while transcoding.
func BuildProfile(probe SourceProbe) (Profile, error) {
	res := setting.GetStr(conf.TranscodeOutputResolution)
	width, height := 0, 0
	name := "default"
	switch res {
	case "source":
		name = "source"
	case "3840x2160":
		width, height = 3840, 2160
		name = "2160p"
	case "2560x1440":
		width, height = 2560, 1440
		name = "1440p"
	case "1920x1080":
		width, height = 1920, 1080
		name = "1080p"
	case "1280x720":
		width, height = 1280, 720
		name = "720p"
	case "854x480":
		width, height = 854, 480
		name = "480p"
	}
	scale, err := ffmpegargs.LimitScaleBounds(probe, width, height)
	if err != nil {
		return Profile{}, err
	}
	return Profile{
		Name:         name,
		VideoCodec:   setting.GetStr(conf.TranscodeOutputCodec),
		VideoBitrate: setting.GetStr(conf.TranscodeOutputBitrate),
		Scale:        scale,
		WidthLimit:   width,
		HeightLimit:  height,
		AudioCodec:   setting.GetStr(conf.TranscodeOutputAudioCodec),
		AudioBitrate: setting.GetStr(conf.TranscodeOutputAudioBitrate),
		HWAccel:      setting.GetStr(conf.TranscodeHWAccel),
		RatePolicy:   setting.GetStr(conf.TranscodeRatePolicy, "warn"),
		PeakBitrate:  setting.GetStr(conf.TranscodePeakBitrate),
		BufferSize:   setting.GetStr(conf.TranscodeBufferSize),
	}, nil
}

// BuildOutputSpec 根据当前全局设置构建输出规格
func BuildOutputSpec() OutputSpec {
	return OutputSpec{
		Format:          OutputFormat(setting.GetStr(conf.TranscodeOutputFormat)),
		SegmentDuration: setting.GetInt(conf.TranscodeSegmentDuration, 6),
	}
}
