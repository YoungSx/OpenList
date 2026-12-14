//go:build linux

package transcode

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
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
	if !v4l2m2m.SharedCaptureActive() {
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
		used, err := runSharedPipeline(ctx, "python3", producer, ffmpegPath, sharedConsumerArgs(args, job.Probe.AudioCodec != ""), job.Probe.FrameRate, stderr)
		if used || ctx.Err() != nil {
			return err
		}
	}
	return runProcess(ctx, ffmpegPath, args, stderr)
}

func mesonSharedArgs(job *Job, profile Profile, start, duration float64, ffmpegPath string, args []string) []string {
	if value := os.Getenv("OPENLIST_MESON8B_SHARED"); value != "" {
		enabled, err := strconv.ParseBool(value)
		if err != nil || !enabled {
			return nil
		}
	}
	if !hardwareSession(job, profile) || start != 0 || !filepath.IsAbs(job.SourceURL) ||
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
	consumer := []string{"-y", "-loglevel", "warning", "-nostdin", "-protocol_whitelist", "pipe",
		"-f", "mpegts", "-i", "pipe:0", "-map", "0:v:0", "-c:v", "copy"}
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

func countSharedPackets(reader io.Reader, frameRate string) (int64, error) {
	scanner := bufio.NewScanner(reader)
	var count int64
	rate, invalid := sharedRational(frameRate)
	var tick *big.Rat
	var firstPTS, previousPTS int64
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if strings.HasPrefix(line, "#tb ") {
			fields := strings.Fields(line)
			if len(fields) != 3 || fields[1] != "0:" || tick != nil || count != 0 {
				invalid = fmt.Errorf("invalid shared framehash time base")
				continue
			}
			parsed, err := sharedRational(fields[2])
			if err != nil {
				invalid = fmt.Errorf("invalid shared framehash time base: %w", err)
				continue
			}
			tick = parsed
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
		valid := true
		var pts int64
		for i := 0; i < 5; i++ {
			value, err := strconv.ParseInt(strings.TrimSpace(fields[i]), 10, 64)
			if err != nil || (i == 0 && value != 0) || (i == 4 && value <= 0) {
				valid = false
			}
			if i == 2 {
				pts = value
				if value == math.MinInt64 {
					valid = false
				}
			}
		}
		hash, err := hex.DecodeString(strings.TrimSpace(fields[5]))
		if !valid || err != nil || len(hash) != 4 {
			invalid = fmt.Errorf("invalid shared framehash packet")
			continue
		}
		if tick == nil || rate == nil {
			invalid = fmt.Errorf("shared video requires a valid frame rate and framehash time base")
		} else {
			if count == 0 {
				firstPTS = pts
			} else if pts <= previousPTS {
				invalid = fmt.Errorf("shared video timestamps are not strictly increasing")
			}
			// Avoid overflow at either timestamp extreme and preserve fractional
			// rates exactly. A constant mux offset and one output tick of rounding
			// are allowed; a changed playback clock is not.
			delta := new(big.Int).Sub(big.NewInt(pts), big.NewInt(firstPTS))
			actual := new(big.Rat).Mul(new(big.Rat).SetInt(delta), tick)
			expected := new(big.Rat).Quo(new(big.Rat).SetInt64(count), rate)
			difference := new(big.Rat).Sub(actual, expected)
			if difference.Abs(difference).Cmp(tick) > 0 {
				invalid = fmt.Errorf("shared video timestamps differ from the admitted frame rate")
			}
		}
		previousPTS = pts
		count++
	}
	if err := scanner.Err(); err != nil {
		_, _ = io.Copy(io.Discard, reader)
		return count, err
	}
	return count, invalid
}

type sharedAdmission struct {
	frames int64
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

func runSharedPipeline(ctx context.Context, producerPath string, producerArgs []string, ffmpegPath string, consumerArgs []string, frameRate string, stderr io.Writer) (bool, error) {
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
		for {
			line, readErr := reader.ReadSlice('\n')
			if !partial && readErr == nil && bytes.HasPrefix(line, []byte(sharedReady+" frames=")) {
				frames, err := strconv.ParseInt(strings.TrimSpace(string(line[len(sharedReady)+len(" frames="):])), 10, 64)
				if err != nil || frames <= 0 {
					_, _ = output.Write(line)
					continue
				}
				ready <- sharedAdmission{frames: frames}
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
	select {
	case admitted := <-ready:
		err, expectedFrames = admitted.err, admitted.frames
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
		frames, err := countSharedPackets(hashRead, frameRate)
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
	return true, nil
}
