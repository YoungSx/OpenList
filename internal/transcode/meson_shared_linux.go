//go:build linux

package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/setting"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/ffmpegargs"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

const sharedReady = "MESON8B_SHARED_READY"

var sharedDeviceCaps = func() v4l2m2m.Caps {
	if !v4l2m2m.SharedCaptureAvailable() {
		return v4l2m2m.Caps{}
	}
	return v4l2m2m.Detect()
}

// Admission failures keep the ordinary FFmpeg path; an admitted stream owns the job.
func runLocalTranscode(ctx context.Context, job *Job, profile Profile, start, duration float64, ffmpegPath string, args []string, stderr io.Writer) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	producer := mesonSharedArgs(job, profile, start, duration, ffmpegPath, args)
	if producer != nil {
		used, err := runSharedPipeline(ctx, "python3", producer, ffmpegPath, sharedConsumerArgs(args, false), job.Probe.FrameRate, stderr, sharedAudioSource{required: job.Probe.AudioCodec != "", path: job.SourceURL})
		if used || ctx.Err() != nil {
			return err
		}
	}
	return runProcess(ctx, ffmpegPath, args, stderr)
}

func mesonSharedArgs(job *Job, profile Profile, start, duration float64, ffmpegPath string, args []string) []string {
	if !SharedCaptureEnabled() {
		return nil
	}
	if !hardwareSession(job, profile) || job.Probe.Rotation%360 != 0 || start != 0 || !filepath.IsAbs(job.SourceURL) ||
		job.Probe.PixFmt == "" || job.Probe.PixFmt == "unknown" ||
		!strings.EqualFold(filepath.Ext(job.SourceURL), ".mp4") ||
		job.Probe.Duration <= 0 || math.IsNaN(job.Probe.Duration) || math.IsInf(job.Probe.Duration, 0) ||
		duration < 0 || math.IsNaN(duration) || math.IsInf(duration, 0) ||
		(duration != 0 && duration < job.Probe.Duration) ||
		(job.Probe.VideoCodec != "h264" && job.Probe.VideoCodec != "hevc") ||
		(job.Probe.AudioCodec != "" && job.Probe.AudioCodec != "aac") ||
		(profile.VideoCodec != "" && profile.VideoCodec != "h264") ||
		(profile.RatePolicy != "" && profile.RatePolicy != "warn") ||
		profile.PeakBitrate != "" || profile.BufferSize != "" {
		return nil
	}
	input, err := os.Stat(job.SourceURL)
	if err != nil || !input.Mode().IsRegular() || optionValue(args, "-r") != job.Probe.FrameRate {
		return nil
	}
	caps := sharedDeviceCaps()
	format := "H264"
	if job.Probe.VideoCodec == "hevc" {
		format = "HEVC"
	}
	if caps.DecodeBuffers[format] != (v4l2m2m.QueueBuffers{Capture: 24, Output: 2}) ||
		caps.EncodeBuffers["H264"].Output != 4 ||
		caps.Decoder(job.Probe.VideoCodec, job.Probe.PixFmt, job.Probe.Width, job.Probe.Height) == "" ||
		caps.Encoder(profile.VideoCodec, job.Probe.Width, job.Probe.Height, profile.Scale) != "h264_v4l2m2m" {
		return nil
	}
	width, height := sharedOutputSize(job.Probe, profile.Scale)
	if width == 0 || height == 0 {
		return nil
	}
	bitrate, err := ffmpegargs.ParseBitrate(profile.VideoBitrate)
	if err != nil || bitrate <= 0 || bitrate > 100000000 {
		return nil
	}
	gop, err := strconv.Atoi(optionValue(args, "-g"))
	if err != nil || gop <= 0 || gop > 65535 {
		return nil
	}
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if helper == "" {
		helper = "/opt/meson8b-vcodec/current/scripts/shared-transcode.py"
	}
	info, err := os.Stat(helper)
	if err != nil || !info.Mode().IsRegular() {
		return nil
	}
	producer := []string{helper, job.SourceURL, "--stream-ts", "--bitrate", strconv.FormatInt(bitrate, 10),
		"--gop", strconv.Itoa(gop), "--size", fmt.Sprintf("%dx%d", width, height),
		"--ffmpeg", ffmpegPath, "--ffprobe", setting.GetStr(conf.TranscodeFFprobePath, "ffprobe")}
	if launcher := os.Getenv("OPENLIST_MESON8B_GST_LAUNCH"); launcher != "" {
		producer = append(producer, "--gst-launch", launcher)
	}
	return producer
}

// Only exact integer scales are admitted; other scale expressions keep FFmpeg's rounding.
func sharedOutputSize(probe SourceProbe, scale string) (int, int) {
	w, h := probe.Width, probe.Height
	if scale != "" {
		parts := strings.Split(scale, ":")
		if len(parts) != 2 {
			return 0, 0
		}
		x, xerr := strconv.Atoi(parts[0])
		y, yerr := strconv.Atoi(parts[1])
		if xerr != nil || yerr != nil {
			return 0, 0
		}
		switch {
		case x > 0 && y > 0:
			w, h = x, y
		case x > 0 && (y == -1 || y == -2) && w > 0 && h > 0:
			n, d := int64(h)*int64(x), int64(w)*int64(-y)
			if n%d != 0 {
				return 0, 0
			}
			w, h = x, int(n/d)*(-y)
		case y > 0 && (x == -1 || x == -2) && w > 0 && h > 0:
			n, d := int64(w)*int64(y), int64(h)*int64(-x)
			if n%d != 0 {
				return 0, 0
			}
			w, h = int(n/d)*(-x), y
		default:
			return 0, 0
		}
	}
	if w < 32 || h < 16 || w > 1920 || h > 1088 || w%2 != 0 || h%2 != 0 ||
		w > probe.Width || h > probe.Height || w*4 < probe.Width || h*4 < probe.Height {
		return 0, 0
	}
	return w, h
}

func optionValue(args []string, name string) string {
	for i := 0; i+1 < len(args); i++ {
		if args[i] == name {
			return args[i+1]
		}
	}
	return ""
}

func sharedConsumerArgs(args []string, audio bool) []string {
	input := -1
	for i, arg := range args {
		if arg == "-i" {
			input = i
			break
		}
	}
	if input < 0 || input+1 >= len(args) {
		return nil
	}
	consumer := []string{"-y", "-loglevel", "warning", "-nostdin", "-protocol_whitelist", "pipe"}
	if !audio {
		// The admitted producer emits H.264 with SPS/PPS and a verified frame
		// clock. Avoid buffering extra pictures to infer its rate before HLS
		// can publish a short first segment. Original-source AAC uses input 1.
		consumer = append(consumer, "-analyzeduration", "100000", "-probesize", "131072", "-fpsprobesize", "0")
	}
	consumer = append(consumer, "-f", "mpegts", "-i", "pipe:0", "-map", "0:v:0", "-c:v", "copy")
	if audio {
		// Source admission promised AAC. Losing that stream is an error, not
		// a successful silent transcode; a source without audio stays silent.
		consumer = append(consumer, "-map", "0:a:0")
	}
	// Admission covers the complete source. Its EOS bounds both outputs; -t on
	// HLS alone can drop the tail while the verification output still counts it.
	for i := input + 2; i < len(args); i++ {
		switch args[i] {
		case "-c:v", "-num_capture_buffers", "-num_output_buffers", "-pix_fmt", "-b:v", "-maxrate", "-bufsize",
			"-vf", "-preset", "-r", "-fps_mode", "-g", "-keyint_min", "-sc_threshold", "-force_key_frames", "-profile:v", "-level:v", "-t":
			i++
		default:
			consumer = append(consumer, args[i])
		}
	}
	consumer = append(consumer, "-map", "0:v:0", "-c:v", "copy", "-hash", "adler32", "-format_version", "1", "-f", "framehash", "pipe:1")
	return consumer
}

func sharedRational(value string) (*big.Rat, error) {
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return nil, fmt.Errorf("invalid shared rational %q", value)
	}
	numerator, nerr := strconv.ParseUint(parts[0], 10, 32)
	denominator, derr := strconv.ParseUint(parts[1], 10, 32)
	if nerr != nil || derr != nil || numerator == 0 || denominator == 0 {
		return nil, fmt.Errorf("invalid shared rational %q", value)
	}
	return new(big.Rat).SetFrac64(int64(numerator), int64(denominator)), nil
}

const sharedSourceChecksum = `import hashlib,os
h=hashlib.sha256()
with os.fdopen(3,'rb') as source:
    for block in iter(lambda:source.read(1024*1024),b''):
        h.update(block)
print(h.hexdigest())
`

type sharedSourceDigest struct {
	value string
	state os.FileInfo
}

func sameSharedSource(before, after os.FileInfo) bool {
	if before == nil || after == nil || !os.SameFile(before, after) ||
		before.Size() != after.Size() || !before.ModTime().Equal(after.ModTime()) {
		return false
	}
	a, aOK := before.Sys().(*syscall.Stat_t)
	b, bOK := after.Sys().(*syscall.Stat_t)
	return aOK && bOK && a.Ctim == b.Ctim
}

func hashSharedAudioSource(ctx context.Context, path string) (*sharedSourceDigest, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("shared audio source: %w", err)
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("shared audio source is not a regular file")
	}
	// The shared producer already requires Python. Its native SHA-256 avoids
	// ARMv7's slower Go fallback while retaining a complete independent read.
	// Pass the opened regular file, so the worker never reopens a mutable path.
	checksum := exec.CommandContext(ctx, "python3", "-c", sharedSourceChecksum)
	checksum.ExtraFiles = []*os.File{file}
	checksum.WaitDelay = 2 * time.Second
	output, err := checksum.Output()
	if err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return nil, fmt.Errorf("shared audio source checksum: %w", err)
	}
	digest := strings.TrimSpace(string(output))
	decoded, err := hex.DecodeString(digest)
	if err != nil || len(decoded) != 32 {
		return nil, fmt.Errorf("invalid shared audio source checksum")
	}
	after, err := file.Stat()
	if err != nil || !sameSharedSource(info, after) {
		return nil, fmt.Errorf("shared audio source changed during checksum")
	}
	return &sharedSourceDigest{value: digest, state: after}, nil
}

func verifySharedAudioSource(ctx context.Context, path, expected string) error {
	digest, err := hashSharedAudioSource(ctx, path)
	if err != nil {
		return err
	}
	if digest.value != expected {
		return fmt.Errorf("shared audio source changed after admission")
	}
	return nil
}

func verifySharedAudioHLS(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("shared audio has no HLS output")
	}
	playlist := args[len(args)-1]
	info, err := os.Stat(playlist)
	if err != nil || !info.Mode().IsRegular() {
		return fmt.Errorf("shared audio HLS playlist was not published")
	}
	data, err := os.ReadFile(playlist)
	if err != nil || len(data) > 4*1024*1024 {
		return fmt.Errorf("cannot read complete shared HLS playlist")
	}
	root, err := filepath.Abs(filepath.Dir(playlist))
	if err != nil {
		return err
	}
	ended, segments := false, 0
	for _, line := range strings.Split(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "#EXT-X-ENDLIST" {
			ended = true
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if filepath.IsAbs(line) || strings.ContainsAny(line, "\r\n") {
			return fmt.Errorf("shared HLS segment is not local")
		}
		path := filepath.Join(root, line)
		relative, err := filepath.Rel(root, path)
		if err != nil || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
			return fmt.Errorf("shared HLS segment is outside its output")
		}
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() <= 0 {
			return fmt.Errorf("shared HLS segment was not published")
		}
		segments++
	}
	if !bytes.HasPrefix(data, []byte("#EXTM3U")) || !ended || segments == 0 {
		return fmt.Errorf("shared HLS playlist is incomplete")
	}
	return nil
}

// teeEscape quotes one complete slave specification for the tee muxer's first
// tokenizer. Slave option values are separately escaped below.
func teeEscape(value string) string {
	return "'" + strings.ReplaceAll(value, "'", "'\\''") + "'"
}

func teeOptionEscape(value string) string {
	var quoted strings.Builder
	for _, character := range value {
		if strings.ContainsRune("\\':[]=", character) {
			quoted.WriteByte('\\')
		}
		quoted.WriteRune(character)
	}
	return quoted.String()
}

func hasSharedAudioTransform(args []string) bool {
	for _, arg := range args {
		if arg == "-af" || arg == "-bsf:a" {
			return true
		}
	}
	return false
}

func canCopySharedAudio(manifest *sharedAudioManifest, args []string) bool {
	if manifest == nil || hasSharedAudioTransform(args) {
		return false
	}
	return manifest.Codec == "aac" &&
		manifest.Profile == "LC" &&
		manifest.SampleRate == 48000 &&
		manifest.Channels == 2 &&
		manifest.FrameSamples == 1024 &&
		manifest.DiscardPadding == 0 &&
		(manifest.PrimingSamples == 0 || manifest.PrimingSamples == 1024) &&
		(manifest.DecodedSamples+manifest.PrimingSamples)%1024 == 0
}

func sharedDirectAudioArgs(args []string, source string, manifest *sharedAudioManifest) ([]string, error) {
	if !filepath.IsAbs(source) || manifest == nil {
		return nil, fmt.Errorf("shared direct audio requires the original absolute source")
	}
	input := -1
	for i, arg := range args {
		if arg == "-i" {
			input = i
			break
		}
	}
	if input < 0 || input+1 >= len(args) {
		return nil, fmt.Errorf("shared direct audio has no video input")
	}
	consumer := append([]string(nil), args[:input+2]...)
	offset, err := sharedAudioTime(manifest.InputOffset)
	if err != nil {
		return nil, err
	}
	origin, err := sharedAudioTime(manifest.VideoOrigin)
	if err != nil {
		return nil, err
	}
	consumer = append(consumer, "-protocol_whitelist", "file")
	// Admission verified the MP4 parameters and identity. A zero format start
	// needs no stream-info probe; a nonzero start still needs FFmpeg's timeline
	// normalization before applying the admitted audio offset.
	if new(big.Rat).Add(origin, offset).Sign() == 0 {
		consumer = append(consumer, "-nofind_stream_info")
	}
	consumer = append(consumer, "-itsoffset", offset.FloatString(6), "-i", source,
		"-map", "0:v:0", "-map", "1:a:0", "-c:v", "copy")
	options := []string{"f=hls"}
	playlist := ""
	audioOpts := make([]string, 0, 12)
	for i := input + 2; i < len(args); i++ {
		arg := args[i]
		if arg == "-f" {
			if i+1 >= len(args) || args[i+1] != "hls" {
				return nil, fmt.Errorf("unexpected shared output muxer")
			}
			i++
			continue
		}
		if strings.HasPrefix(arg, "-hls_") || arg == "-start_number" {
			if i+1 >= len(args) {
				return nil, fmt.Errorf("missing HLS option value")
			}
			options = append(options, strings.TrimPrefix(arg, "-")+"="+teeOptionEscape(args[i+1]))
			i++
			continue
		}
		if !strings.HasPrefix(arg, "-") {
			playlist = arg
			break
		}
		switch arg {
		case "-map", "-c:v":
			i++
		case "-c:a", "-b:a", "-ac", "-ar", "-af", "-bsf:a", "-avoid_negative_ts", "-output_ts_offset", "-max_interleave_delta":
			if i+1 >= len(args) {
				return nil, fmt.Errorf("missing shared audio option")
			}
			audioOpts = append(audioOpts, arg, args[i+1])
			i++
		case "-sn", "-dn":
			audioOpts = append(audioOpts, arg)
		default:
			return nil, fmt.Errorf("unsupported shared audio option %s", arg)
		}
	}
	if playlist == "" || optionValue(audioOpts, "-c:a") != "aac" ||
		optionValue(audioOpts, "-ar") != "48000" || optionValue(audioOpts, "-ac") != "2" {
		return nil, fmt.Errorf("shared audio requires stereo 48kHz AAC and HLS output")
	}
	if canCopySharedAudio(manifest, audioOpts) {
		for i := 0; i < len(audioOpts); i++ {
			switch audioOpts[i] {
			case "-c:a":
				consumer = append(consumer, "-c:a", "copy")
				i++
			case "-b:a", "-ac", "-ar":
				i++
			default:
				consumer = append(consumer, audioOpts[i])
			}
		}
	} else {
		consumer = append(consumer, audioOpts...)
	}
	// Both slaves receive exactly the same encoded AAC/video packets. An HLS
	// failure is fatal (tee's default), never hidden behind a successful count.
	slave := "[" + strings.Join(options, ":") + "]" + playlist
	consumer = append(consumer, "-f", "tee", teeEscape(slave)+"|[f=framehash:hash=adler32:format_version=1]pipe:1")
	return consumer, nil
}

const sharedAudioMarker = "MESON8B_SHARED_AUDIO "

type sharedAudioManifest struct {
	Version         int    `json:"version"`
	Codec           string `json:"codec"`
	Profile         string `json:"profile"`
	SampleRate      int64  `json:"sample_rate"`
	Channels        int    `json:"channels"`
	FrameSamples    int64  `json:"frame_samples"`
	TimeBase        string `json:"time_base"`
	VideoOrigin     string `json:"video_origin"`
	InputOffset     string `json:"input_offset"`
	DecodedSamples  int64  `json:"decoded_samples"`
	OutputSamples   int64  `json:"output_samples"`
	ExpectedPackets int64  `json:"expected_packets"`
	EffectiveStart  string `json:"effective_start"`
	LogicalEnd      string `json:"logical_end"`
	PrimingSamples  int64  `json:"priming_samples"`
	DiscardPadding  int64  `json:"discard_padding"`
	SourceSHA256    string `json:"source_sha256"`
}

var sharedSignedRatio = regexp.MustCompile(`^-?[0-9]+(?:/[0-9]+)?$`)

func sharedAudioTime(value string) (*big.Rat, error) {
	if len(value) > 64 || !sharedSignedRatio.MatchString(value) {
		return nil, fmt.Errorf("invalid shared audio time %q", value)
	}
	parts := strings.Split(value, "/")
	if _, err := strconv.ParseInt(parts[0], 10, 64); err != nil {
		return nil, fmt.Errorf("invalid shared audio time %q", value)
	}
	if len(parts) == 2 {
		denominator, err := strconv.ParseUint(parts[1], 10, 32)
		if err != nil || denominator == 0 {
			return nil, fmt.Errorf("invalid shared audio time %q", value)
		}
	}
	result, ok := new(big.Rat).SetString(value)
	if !ok {
		return nil, fmt.Errorf("invalid shared audio time %q", value)
	}
	return result, nil
}

func parseSharedAudio(data []byte) (*sharedAudioManifest, error) {
	if len(data) > 4096 {
		return nil, fmt.Errorf("shared audio manifest is too large")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var manifest sharedAudioManifest
	if err := decoder.Decode(&manifest); err != nil {
		return nil, fmt.Errorf("invalid shared audio manifest: %w", err)
	}
	if err := decoder.Decode(new(any)); err != io.EOF {
		return nil, fmt.Errorf("shared audio manifest has trailing data")
	}
	if manifest.Version != 2 || manifest.Codec != "aac" || manifest.Profile != "LC" ||
		manifest.FrameSamples != 1024 || manifest.Channels < 1 || manifest.Channels > 8 ||
		manifest.SampleRate <= 0 || manifest.SampleRate > 96000 ||
		manifest.DecodedSamples <= 0 || manifest.DecodedSamples > (math.MaxInt64-96000)/48000 ||
		manifest.OutputSamples <= 0 || manifest.ExpectedPackets <= 0 ||
		(manifest.PrimingSamples != 0 && manifest.PrimingSamples != 1024) ||
		manifest.DiscardPadding < 0 || manifest.DiscardPadding >= 1024 {
		return nil, fmt.Errorf("unsupported shared audio source contract")
	}
	output := (manifest.DecodedSamples*48000 + manifest.SampleRate - 1) / manifest.SampleRate
	if manifest.OutputSamples != output || manifest.ExpectedPackets != (output+1023)/1024+1 {
		return nil, fmt.Errorf("shared audio sample counts are inconsistent")
	}
	if _, err := sharedRational(manifest.TimeBase); err != nil {
		return nil, err
	}
	for _, value := range []string{manifest.VideoOrigin, manifest.InputOffset, manifest.EffectiveStart, manifest.LogicalEnd} {
		if _, err := sharedAudioTime(value); err != nil {
			return nil, err
		}
	}
	digest, err := hex.DecodeString(manifest.SourceSHA256)
	if err != nil || len(digest) != 32 {
		return nil, fmt.Errorf("invalid shared audio source identity")
	}
	return &manifest, nil
}

func sharedTimeClose(actual, expected, tolerance *big.Rat) bool {
	difference := new(big.Rat).Sub(actual, expected)
	return difference.Abs(difference).Cmp(tolerance) <= 0
}

func sharedPacketTime(pts int64, tick *big.Rat) *big.Rat {
	return new(big.Rat).Mul(new(big.Rat).SetInt64(pts), tick)
}

func countSharedPackets(reader io.Reader, frameRate string, sourceAudio ...*sharedAudioManifest) (int64, error) {
	var manifest *sharedAudioManifest
	if len(sourceAudio) != 0 {
		manifest = sourceAudio[0]
	}
	return countSharedPacketsMode(reader, frameRate, manifest, false)
}

func countSharedPacketsMode(reader io.Reader, frameRate string, manifest *sharedAudioManifest, copiedAudio bool) (int64, error) {
	scanner := bufio.NewScanner(reader)
	var count, audioCount int64
	rate, invalid := sharedRational(frameRate)
	var ticks [2]*big.Rat
	var firstVideo, previousVideo, firstAudio, previousAudio, lastAudio, lastDuration int64
	var sampleRate int64
	var audioCodec, audioType bool
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#tb ") {
			fields := strings.Fields(line)
			stream := -1
			if len(fields) == 3 && fields[1] == "0:" {
				stream = 0
			} else if len(fields) == 3 && fields[1] == "1:" && manifest != nil {
				stream = 1
			}
			if stream < 0 || ticks[stream] != nil || count != 0 || audioCount != 0 {
				invalid = fmt.Errorf("invalid shared framehash time base")
				continue
			}
			parsed, err := sharedRational(fields[2])
			if err != nil {
				invalid = fmt.Errorf("invalid shared framehash time base: %w", err)
				continue
			}
			ticks[stream] = parsed
			continue
		}
		if strings.HasPrefix(line, "#sample_rate 1:") || strings.HasPrefix(line, "#codec_id 1:") || strings.HasPrefix(line, "#media_type 1:") {
			fields := strings.Fields(line)
			if manifest == nil || len(fields) != 3 || audioCount != 0 {
				invalid = fmt.Errorf("unexpected shared audio header")
				continue
			}
			switch fields[0] {
			case "#sample_rate":
				value, err := strconv.ParseInt(fields[2], 10, 64)
				if err != nil || sampleRate != 0 || value != 48000 {
					invalid = fmt.Errorf("shared AAC output sample rate differs from request")
				}
				sampleRate = value
			case "#codec_id":
				if audioCodec || fields[2] != "aac" {
					invalid = fmt.Errorf("invalid shared audio codec")
				}
				audioCodec = true
			case "#media_type":
				if audioType || fields[2] != "audio" {
					invalid = fmt.Errorf("invalid shared audio media type")
				}
				audioType = true
			}
			continue
		}
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		fields := strings.Split(line, ",")
		if len(fields) != 6 {
			invalid = fmt.Errorf("invalid shared framehash packet")
			continue
		}
		var values [5]int64
		valid := true
		for i := range values {
			value, err := strconv.ParseInt(strings.TrimSpace(fields[i]), 10, 64)
			if err != nil {
				valid = false
			}
			values[i] = value
		}
		digest, err := hex.DecodeString(strings.TrimSpace(fields[5]))
		stream, pts, duration, size := values[0], values[2], values[3], values[4]
		if !valid || err != nil || len(digest) != 4 || size <= 0 || pts == math.MinInt64 ||
			(stream != 0 && (stream != 1 || manifest == nil)) {
			invalid = fmt.Errorf("invalid shared framehash packet")
			continue
		}
		if stream == 0 {
			if ticks[0] == nil || rate == nil {
				invalid = fmt.Errorf("shared video requires a valid frame rate and framehash time base")
			} else {
				if count == 0 {
					firstVideo = pts
				} else if pts <= previousVideo {
					invalid = fmt.Errorf("shared video timestamps are not strictly increasing")
				}
				delta := new(big.Int).Sub(big.NewInt(pts), big.NewInt(firstVideo))
				actual := new(big.Rat).Mul(new(big.Rat).SetInt(delta), ticks[0])
				expected := new(big.Rat).Quo(new(big.Rat).SetInt64(count), rate)
				if !sharedTimeClose(actual, expected, ticks[0]) {
					invalid = fmt.Errorf("shared video timestamps differ from the admitted frame rate")
				}
			}
			previousVideo = pts
			count++
			continue
		}
		if ticks[1] == nil || sampleRate != 48000 || !audioCodec || !audioType || duration <= 0 {
			invalid = fmt.Errorf("shared audio requires complete timestamp and codec headers")
		} else {
			if audioCount == 0 {
				firstAudio = pts
			} else if pts <= previousAudio {
				invalid = fmt.Errorf("shared audio timestamps are not strictly increasing")
			}
			delta := new(big.Int).Sub(big.NewInt(pts), big.NewInt(firstAudio))
			actual := new(big.Rat).Mul(new(big.Rat).SetInt(delta), ticks[1])
			expected := new(big.Rat).Mul(new(big.Rat).SetInt64(audioCount), big.NewRat(1024, 48000))
			tolerance := new(big.Rat).Add(ticks[1], big.NewRat(1, 48000))
			if !sharedTimeClose(actual, expected, tolerance) {
				invalid = fmt.Errorf("shared audio timestamps are discontinuous")
			}
			if audioCount > 0 && !sharedTimeClose(sharedPacketTime(lastDuration, ticks[1]), big.NewRat(1024, 48000), tolerance) {
				invalid = fmt.Errorf("shared audio packet duration is discontinuous")
			}
		}
		previousAudio, lastAudio, lastDuration = pts, pts, duration
		audioCount++
	}
	if err := scanner.Err(); err != nil {
		_, _ = io.Copy(io.Discard, reader)
		return count, err
	}
	if manifest != nil {
		if audioCount == 0 || count == 0 || ticks[0] == nil || ticks[1] == nil {
			return count, fmt.Errorf("shared output is missing source audio or video")
		}
		sourceTick, _ := sharedRational(manifest.TimeBase)
		tolerance := new(big.Rat).Add(sourceTick, ticks[0])
		tolerance.Add(tolerance, ticks[1]).Add(tolerance, big.NewRat(1, 48000))
		first := new(big.Rat).Sub(sharedPacketTime(firstAudio, ticks[1]), sharedPacketTime(firstVideo, ticks[0]))
		expectedStart, _ := sharedAudioTime(manifest.EffectiveStart)
		if copiedAudio {
			expectedStart.Sub(expectedStart, big.NewRat(manifest.PrimingSamples, 48000))
		} else {
			expectedStart.Sub(expectedStart, big.NewRat(1024, 48000))
		}
		if !sharedTimeClose(first, expectedStart, tolerance) {
			invalid = fmt.Errorf("shared audio offset differs from the source")
		}
		// The final encoder packet may carry less than a full AAC frame's
		// duration. Require exact encoded packet count and complete source
		// samples, while retaining padded decoder output as separate evidence.
		outputSamples := manifest.OutputSamples
		var allowed bool
		if copiedAudio {
			allowed = audioCount == (manifest.DecodedSamples+manifest.PrimingSamples)/1024
		} else {
			allowed = audioCount == manifest.ExpectedPackets
			if manifest.SampleRate != 48000 {
				allowed = allowed || outputSamples%1024 == 0 && audioCount == manifest.ExpectedPackets+1 || outputSamples%1024 == 1 && audioCount == manifest.ExpectedPackets-1
			}
		}
		if !allowed {
			invalid = fmt.Errorf("shared audio packet count differs from source samples")
		}
		frameTime := big.NewRat(1024, 48000)
		end := new(big.Rat).Sub(sharedPacketTime(lastAudio, ticks[1]), sharedPacketTime(firstVideo, ticks[0]))
		end.Add(end, sharedPacketTime(lastDuration, ticks[1]))
		minimumEnd, _ := sharedAudioTime(manifest.EffectiveStart)
		if copiedAudio {
			minimumEnd, _ = sharedAudioTime(manifest.LogicalEnd)
		} else {
			minimumEnd.Add(minimumEnd, big.NewRat(outputSamples-1, 48000))
		}
		maximumEnd := new(big.Rat).Add(minimumEnd, frameTime)
		if lastDuration <= 0 || sharedPacketTime(lastDuration, ticks[1]).Cmp(new(big.Rat).Add(frameTime, tolerance)) > 0 ||
			end.Cmp(new(big.Rat).Sub(minimumEnd, tolerance)) < 0 || end.Cmp(new(big.Rat).Add(maximumEnd, tolerance)) > 0 {
			invalid = fmt.Errorf("shared audio tail does not cover the source samples")
		}
	}
	return count, invalid
}

type sharedAdmission struct {
	frames int64
	audio  *sharedAudioManifest
	err    error
}

type sharedStderr struct {
	sync.Mutex
	io.Writer
}

func (w *sharedStderr) Write(data []byte) (int, error) {
	w.Lock()
	defer w.Unlock()
	return w.Writer.Write(data)
}

func sharedProcess(ctx context.Context, path string, args []string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error {
		err := syscall.Kill(-cmd.Process.Pid, syscall.SIGTERM)
		if err == syscall.ESRCH {
			return os.ErrProcessDone
		}
		return err
	}
	cmd.WaitDelay = 2 * time.Second
	return cmd
}

func waitSharedProcess(cmd *exec.Cmd) <-chan error {
	done := make(chan error, 1)
	go func() {
		err := cmd.Wait()
		if stopErr := stopSharedGroup(cmd.Process.Pid); stopErr != nil {
			err = stopErr
		}
		done <- err
	}()
	return done
}

type sharedCleanupPending struct {
	groups []int
	cause  error
}

func (p *sharedCleanupPending) Error() string {
	return fmt.Sprintf("shared process cleanup pending: %v", p.cause)
}

func (p *sharedCleanupPending) Unwrap() error { return p.cause }

func pendingSharedCleanup(errs ...error) *sharedCleanupPending {
	var groups []int
	var cause error
	for _, err := range errs {
		var pending *sharedCleanupPending
		if errors.As(err, &pending) {
			groups = append(groups, pending.groups...)
			cause = pending.cause
		}
	}
	if len(groups) == 0 {
		return nil
	}
	return &sharedCleanupPending{groups: groups, cause: cause}
}

func releaseLocalDevice(err error, release func()) {
	pending := pendingSharedCleanup(err)
	if pending == nil {
		release()
		return
	}
	go func() {
		for {
			quiet := true
			for _, group := range pending.groups {
				reapSharedChildren(group)
				if syscall.Kill(-group, 0) == syscall.ESRCH {
					continue
				}
				live, err := sharedGroupLive("/proc", group)
				if live || err != nil {
					quiet = false
				}
			}
			if quiet {
				for _, group := range pending.groups {
					reapSharedChildren(group)
				}
				release()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
}

func reapSharedChildren(group int) {
	// In a container we may be PID 1; other process groups remain untouched.
	for {
		var status syscall.WaitStatus
		pid, err := syscall.Wait4(-group, &status, syscall.WNOHANG, nil)
		if err == syscall.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return
		}
	}
}

func stopSharedGroup(group int) error {
	if err := syscall.Kill(-group, syscall.SIGKILL); err == syscall.ESRCH {
		return nil
	} else if err != nil {
		return &sharedCleanupPending{groups: []int{group}, cause: err}
	}
	deadline := time.Now().Add(2 * time.Second)
	for {
		reapSharedChildren(group)
		live, err := sharedGroupLive("/proc", group)
		if err != nil {
			return &sharedCleanupPending{groups: []int{group}, cause: err}
		}
		if !live {
			reapSharedChildren(group)
			return nil
		}
		if time.Now().After(deadline) {
			return &sharedCleanupPending{groups: []int{group}, cause: fmt.Errorf("group did not stop before deadline")}
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func sharedGroupLive(directory string, group int) (bool, error) {
	entries, err := os.ReadDir(directory)
	if err != nil {
		return true, err
	}
	for _, entry := range entries {
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		data, err := os.ReadFile(filepath.Join(directory, entry.Name(), "stat"))
		if os.IsNotExist(err) {
			continue
		} else if err != nil {
			// Restricted procfs entries from other groups do not own this lease.
			actualGroup, groupErr := syscall.Getpgid(pid)
			if groupErr == syscall.ESRCH || groupErr == nil && actualGroup != group {
				continue
			}
			return true, err
		}
		end := bytes.LastIndexByte(data, ')')
		if end < 0 {
			return true, fmt.Errorf("invalid process stat")
		}
		fields := strings.Fields(string(data[end+1:]))
		if len(fields) < 3 {
			return true, fmt.Errorf("invalid process stat")
		}
		if fields[2] != strconv.Itoa(group) {
			continue
		}
		if fields[0] != "Z" && fields[0] != "X" {
			return true, nil
		}
		// A dead leader can still have live threads sharing its device fds.
		if len(fields) < 18 {
			return true, fmt.Errorf("missing process thread count")
		}
		threads, err := strconv.ParseInt(fields[17], 10, 64)
		if err != nil || threads < 0 {
			return true, fmt.Errorf("invalid process thread count")
		}
		if threads > 1 {
			return true, nil
		}
	}
	return false, nil
}

type sharedAudioSource struct {
	required bool
	path     string
}

type sharedDigestResult struct {
	digest *sharedSourceDigest
	err    error
}

var sharedAudioHash = hashSharedAudioSource

func runSharedPipeline(ctx context.Context, producerPath string, producerArgs []string, ffmpegPath string, consumerArgs []string, frameRate string, stderr io.Writer, audioSource ...sharedAudioSource) (bool, error) {
	pipeRead, pipeWrite, err := os.Pipe()
	if err != nil {
		return false, err
	}
	defer pipeRead.Close()
	defer pipeWrite.Close()
	stderrRead, stderrWrite, err := os.Pipe()
	if err != nil {
		return false, err
	}
	defer stderrRead.Close()
	defer stderrWrite.Close()
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	// Overlap the independent source read with producer probing/budgeting so
	// large files do not add a serialized full-file read before startup. The
	// digest and file identity are verified before launching the consumer, and
	// the complete source is read again after both clients finish.
	var digestCh chan sharedDigestResult
	var digestOnce sync.Once
	var sourceDigest *sharedSourceDigest
	var sourceErr error
	if len(audioSource) == 1 && audioSource[0].required {
		digestCh = make(chan sharedDigestResult, 1)
		path := audioSource[0].path
		go func() {
			digest, err := sharedAudioHash(ctx, path)
			digestCh <- sharedDigestResult{digest: digest, err: err}
		}()
	}
	waitDigest := func() (*sharedSourceDigest, error) {
		if digestCh != nil {
			digestOnce.Do(func() {
				res := <-digestCh
				sourceDigest, sourceErr = res.digest, res.err
			})
		}
		return sourceDigest, sourceErr
	}
	defer func() {
		cancel()
		waitDigest()
	}()
	if stderr == nil {
		stderr = io.Discard
	}
	output := &sharedStderr{Writer: stderr}
	producer := sharedProcess(ctx, producerPath, producerArgs)
	// The native producer allows five seconds for EOS before NULL cleanup.
	producer.WaitDelay = 7 * time.Second
	producer.Stdout, producer.Stderr = pipeWrite, stderrWrite
	if err = producer.Start(); err != nil {
		return false, err
	}
	pipeWrite.Close()
	stderrWrite.Close()
	producerDone := waitSharedProcess(producer)
	ready := make(chan sharedAdmission, 1)
	stderrDone := make(chan struct{})
	go func() {
		defer close(stderrDone)
		reader := bufio.NewReaderSize(stderrRead, 64*1024)
		partial := false
		var audio *sharedAudioManifest
		var audioErr error
		for {
			line, readErr := reader.ReadSlice('\n')
			if !partial && readErr == nil && bytes.HasPrefix(line, []byte(sharedAudioMarker)) {
				if audio != nil || audioErr != nil {
					audioErr = fmt.Errorf("duplicate shared audio admission")
				} else {
					audio, audioErr = parseSharedAudio(bytes.TrimSpace(line[len(sharedAudioMarker):]))
				}
				continue
			}
			if !partial && readErr == nil && bytes.HasPrefix(line, []byte(sharedReady+" frames=")) {
				frames, err := strconv.ParseInt(strings.TrimSpace(string(line[len(sharedReady)+len(" frames="):])), 10, 64)
				if err != nil || frames <= 0 {
					_, _ = output.Write(line)
					continue
				}
				if audioErr == nil && len(audioSource) != 0 {
					required := audioSource[0].required
					if required && audio == nil {
						audioErr = fmt.Errorf("shared source audio manifest is missing")
					} else if !required && audio != nil {
						audioErr = fmt.Errorf("unexpected shared source audio manifest")
					}
				}
				ready <- sharedAdmission{frames: frames, audio: audio, err: audioErr}
				if _, copyErr := io.Copy(output, reader); copyErr != nil {
					_, _ = io.Copy(io.Discard, reader)
				}
				return
			}
			_, _ = output.Write(line)
			partial = readErr == bufio.ErrBufferFull
			if readErr != nil && readErr != bufio.ErrBufferFull {
				ready <- sharedAdmission{err: fmt.Errorf("shared producer did not pass admission: %w", readErr)}
				return
			}
		}
	}()
	admission := time.NewTimer(75 * time.Second)
	defer admission.Stop()
	finishProducer := func() error {
		cancel()
		pipeRead.Close()
		processErr := <-producerDone
		if pendingSharedCleanup(processErr) != nil {
			stderrRead.Close()
		}
		<-stderrDone
		return processErr
	}
	var expectedFrames int64
	var expectedAudio *sharedAudioManifest
	var audioPlaylist string
	select {
	case admitted := <-ready:
		err, expectedFrames, expectedAudio = admitted.err, admitted.frames, admitted.audio
	case <-ctx.Done():
		err = ctx.Err()
	case <-admission.C:
		err = fmt.Errorf("shared producer admission timed out")
	}
	if err != nil {
		if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
			return true, processErr
		}
		return ctx.Err() != nil && err == ctx.Err(), err
	}
	hashRead, hashWrite, err := os.Pipe()
	if err != nil {
		if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
			return true, processErr
		}
		return true, err
	}
	defer hashRead.Close()
	defer hashWrite.Close()
	copiedAudio := false
	if expectedAudio != nil {
		if len(audioSource) != 1 {
			if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
				return true, processErr
			}
			return true, fmt.Errorf("shared audio source is missing")
		}
		source := audioSource[0].path
		sourceDigest, sourceErr = waitDigest()
		state, statErr := os.Stat(source)
		err = sourceErr
		if err == nil && (statErr != nil || sourceDigest == nil ||
			sourceDigest.value != expectedAudio.SourceSHA256 || !sameSharedSource(sourceDigest.state, state)) {
			err = fmt.Errorf("shared audio source changed after admission")
		}
		if err != nil {
			if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
				return true, processErr
			}
			return true, err
		}

		for i, arg := range consumerArgs {
			if arg == "-f" && i+1 < len(consumerArgs) && consumerArgs[i+1] == "hls" {
				for j := i + 2; j < len(consumerArgs); j++ {
					if strings.HasPrefix(consumerArgs[j], "-") {
						j++ // HLS options all have a value in the accepted command.
						continue
					}
					audioPlaylist = consumerArgs[j]
					break
				}
				break
			}
		}
		consumerArgs, err = sharedDirectAudioArgs(consumerArgs, source, expectedAudio)
		if err != nil {
			if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
				return true, processErr
			}
			return true, err
		}
		copiedAudio = optionValue(consumerArgs, "-c:a") == "copy"
	}
	consumer := sharedProcess(ctx, ffmpegPath, consumerArgs)
	consumer.Stdin, consumer.Stdout, consumer.Stderr = pipeRead, hashWrite, output
	if err = consumer.Start(); err != nil {
		if processErr := finishProducer(); pendingSharedCleanup(processErr) != nil {
			return true, processErr
		}
		return true, err
	}
	pipeRead.Close()
	hashWrite.Close()
	packetCount := make(chan sharedAdmission, 1)
	go func() {
		frames, err := countSharedPacketsMode(hashRead, frameRate, expectedAudio, copiedAudio)
		packetCount <- sharedAdmission{frames: frames, err: err}
	}()
	consumerDone := waitSharedProcess(consumer)
	var producerErr, consumerErr error
	producerFinished, consumerFinished := false, false
	var drain <-chan time.Time
	var drainTimer *time.Timer
	for !producerFinished || !consumerFinished {
		select {
		case producerErr = <-producerDone:
			producerFinished = true
			producerDone = nil
			if producerErr != nil {
				cancel()
			}
		case consumerErr = <-consumerDone:
			consumerFinished = true
			consumerDone = nil
			if consumerErr != nil {
				cancel()
			} else if !producerFinished {
				drainTimer = time.NewTimer(2 * time.Second)
				drain = drainTimer.C
			}
		case <-drain:
			consumerErr = fmt.Errorf("shared producer did not finish after FFmpeg")
			drain = nil
			cancel()
		}
	}
	if drainTimer != nil {
		drainTimer.Stop()
	}
	if pending := pendingSharedCleanup(producerErr, consumerErr); pending != nil {
		stderrRead.Close()
		hashRead.Close()
		<-stderrDone
		<-packetCount
		return true, pending
	}
	<-stderrDone
	counted := <-packetCount
	if ctx.Err() != nil && producerErr == nil && consumerErr == nil {
		return true, ctx.Err()
	}
	if consumerErr != nil {
		return true, fmt.Errorf("shared FFmpeg: %w", consumerErr)
	}
	if producerErr != nil {
		return true, producerErr
	}
	if counted.err != nil {
		return true, counted.err
	}
	if counted.frames != expectedFrames {
		return true, fmt.Errorf("shared video packet count %d differs from admitted %d", counted.frames, expectedFrames)
	}
	if expectedAudio != nil {
		if err := verifySharedAudioHLS([]string{audioPlaylist}); err != nil {
			return true, err
		}
		if err := verifySharedAudioSource(ctx, audioSource[0].path, expectedAudio.SourceSHA256); err != nil {
			return true, err
		}
	}
	return true, nil
}
