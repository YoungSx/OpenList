//go:build linux

package transcode

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math/big"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/OpenListTeam/OpenList/v4/internal/conf"
	"github.com/OpenListTeam/OpenList/v4/internal/model"
	"github.com/OpenListTeam/OpenList/v4/internal/op"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/ffmpegargs"
	"github.com/OpenListTeam/OpenList/v4/internal/transcode/v4l2m2m"
)

// Test producers emulate the executable interface, including the separate
// checksum invocation. Production never supplies an interpreter.
func writeTestHelper(path string, program []byte) error {
	const header = `#!/usr/bin/env python3
import sys
if sys.argv[1:]==["--sha256-stdin"]:
    import hashlib
    print(hashlib.sha256(sys.stdin.buffer.read()).hexdigest())
    sys.exit(0)
`
	return os.WriteFile(path, append([]byte(header), program...), 0o700)
}

func setChecksumHelper(t *testing.T) {
	t.Helper()
	helper := filepath.Join(t.TempDir(), "shared-transcode")
	if err := writeTestHelper(helper, []byte("sys.exit(2)\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENLIST_MESON8B_SHARED_HELPER", helper)
}

func sharedTestInputs(t *testing.T) (*Job, Profile, []string) {
	t.Helper()
	previousAvailable := sharedCaptureAvailable
	sharedCaptureAvailable = func() bool { return true }
	t.Cleanup(func() { sharedCaptureAvailable = previousAvailable })
	caps := v4l2m2m.Caps{
		Decode:        map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}, "HEVC": {Width: 1920, Height: 1088}},
		Encode:        map[string]v4l2m2m.Size{"H264": {Width: 1920, Height: 1088}},
		DecodeBuffers: map[string]v4l2m2m.QueueBuffers{"H264": {Capture: 24, Output: 2}, "HEVC": {Capture: 24, Output: 2}},
		EncodeBuffers: map[string]v4l2m2m.QueueBuffers{"H264": {Output: 4}},
	}
	previous := detectV4L2M2M
	detectV4L2M2M = func(string) v4l2m2m.Caps { return caps }
	t.Cleanup(func() { detectV4L2M2M = previous })
	previousShared := sharedDeviceCaps
	sharedDeviceCaps = func() v4l2m2m.Caps { return caps }
	t.Cleanup(func() { sharedDeviceCaps = previousShared })
	dir := t.TempDir()
	input := filepath.Join(dir, `movie " ! ; $(touch leaked).mp4`)
	if err := os.WriteFile(input, []byte("input"), 0o600); err != nil {
		t.Fatal(err)
	}
	helper := filepath.Join(dir, "shared-transcode")
	if err := writeTestHelper(helper, []byte("# producer\n")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("OPENLIST_MESON8B_SHARED", "")
	t.Setenv("OPENLIST_MESON8B_SHARED_HELPER", helper)
	t.Setenv("OPENLIST_MESON8B_GST_LAUNCH", "/verified/gst-launch")
	op.Cache.SetSetting(conf.TranscodeFFprobePath, &model.SettingItem{Key: conf.TranscodeFFprobePath, Value: "ffprobe"})
	t.Cleanup(op.Cache.ClearAll)
	job := &Job{SourceURL: input, Probe: SourceProbe{Duration: 60, VideoCodec: "h264", AudioCodec: "aac", PixFmt: "yuv420p", Width: 1920, Height: 1080, FrameRate: "30/1"}}
	profile := Profile{VideoCodec: "h264", VideoBitrate: "4000k", Scale: "1920:-2", AudioCodec: "aac", AudioBitrate: "160k", HWAccel: string(HWV4L2M2M)}
	args, err := ffmpegargs.Build(job.SourceURL, job.Probe, profile, 2, 0, 60, 0, filepath.Join(dir, "seg-%d.ts"), filepath.Join(dir, "playlist.m3u8"), caps)
	if err != nil {
		t.Fatal(err)
	}
	return job, profile, args
}

// sourceAudioMarker uses the real source-packet helper; tests never manufacture
// an expectation from the producer's possibly damaged audio stream.
func sourceAudioMarker(t *testing.T, source string) string {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("requires Python 3")
	}
	if _, err := exec.LookPath("ffprobe"); err != nil {
		t.Skip("requires FFprobe")
	}
	program := `import hashlib,json,subprocess,sys
from fractions import Fraction
source=sys.argv[1]
p=json.loads(subprocess.check_output(['ffprobe','-v','error','-show_streams','-show_packets','-show_format','-of','json',source]))
a=next(s for s in p['streams'] if s['codec_type']=='audio')
v=next(s for s in p['streams'] if s['codec_type']=='video')
rate=int(a['sample_rate']);tick=Fraction(a['time_base']);vtick=Fraction(v['time_base'])
ap=[x for x in p['packets'] if x['stream_index']==a['index']]
vp=[x for x in p['packets'] if x['stream_index']==v['index']]
origin=min(int(x['pts'])*vtick for x in vp)
skip=sum(int(x.get('skip_samples',0)) for q in ap for x in q.get('side_data_list',[]) if x.get('side_data_type')=='Skip Samples')
discard=sum(int(x.get('discard_padding',0)) for q in ap for x in q.get('side_data_list',[]) if x.get('side_data_type')=='Skip Samples')
samples=len(ap)*1024-skip-discard;output=(samples*48000+rate-1)//rate
m={'version':2,'codec':'aac','profile':'LC','sample_rate':rate,'channels':int(a['channels']),'frame_samples':1024,'time_base':str(tick),'video_origin':str(origin),'input_offset':str(Fraction(p['format']['start_time'])-origin),'decoded_samples':samples,'output_samples':output,'expected_packets':(output+1023)//1024+1,'effective_start':str(int(ap[0]['pts'])*tick+Fraction(skip,rate)-origin),'logical_end':str((int(ap[-1]['pts'])+int(ap[-1]['duration']))*tick-origin),'priming_samples':skip,'discard_padding':discard,'source_sha256':hashlib.sha256(open(source,'rb').read()).hexdigest()}
print('MESON8B_SHARED_AUDIO '+json.dumps(m,separators=(',',':')))
`
	output, err := exec.Command("python3", "-c", program, source).Output()
	if err != nil {
		t.Fatalf("source audio manifest: %v", err)
	}
	return strings.TrimSpace(string(output))
}

func fakeSharedAudioMarker() string {
	return `MESON8B_SHARED_AUDIO {"version":2,"codec":"aac","profile":"LC","sample_rate":48000,"channels":2,"frame_samples":1024,"time_base":"1/48000","video_origin":"0","input_offset":"0","decoded_samples":1024,"output_samples":1024,"expected_packets":2,"effective_start":"0","logical_end":"8/375","priming_samples":1024,"discard_padding":0,"source_sha256":"` + strings.Repeat("0", 64) + `"}`
}

func TestMesonSharedAdmissionAndFallbackScope(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	producer := mesonSharedArgs(job, profile, 0, 60, "ffmpeg", args)
	if producer == nil || producer[1] != job.SourceURL || optionValue(producer, "--size") != "1920x1080" ||
		optionValue(producer, "--bitrate") != "4000000" || optionValue(producer, "--gop") != "60" ||
		optionValue(producer, "--gst-launch") != "/verified/gst-launch" {
		t.Fatalf("eligible full-file producer changed arguments: %v", producer)
	}
	for _, interval := range [][2]float64{{0, 0}, {0, 61}} {
		if mesonSharedArgs(job, profile, interval[0], interval[1], "ffmpeg", args) == nil {
			t.Fatalf("full-file interval rejected: %v", interval)
		}
	}
	for _, interval := range [][2]float64{{1, 60}, {0, 59}, {30, 30}} {
		if got := mesonSharedArgs(job, profile, interval[0], interval[1], "ffmpeg", args); got != nil {
			t.Fatalf("seek/partial interval admitted: %v", interval)
		}
	}
	for _, tc := range []struct {
		name string
		edit func(*Job, *Profile)
	}{
		{"remote", func(j *Job, _ *Profile) { j.SourceURL = "https://example.invalid/movie.mp4" }},
		{"unknown duration", func(j *Job, _ *Profile) { j.Probe.Duration = 0 }},
		{"unknown pixel format", func(j *Job, _ *Profile) { j.Probe.PixFmt = "" }},
		{"unknown pixel format value", func(j *Job, _ *Profile) { j.Probe.PixFmt = "unknown" }},
		{"unsupported audio", func(j *Job, _ *Profile) { j.Probe.AudioCodec = "ac3" }},
		{"unsupported video", func(j *Job, _ *Profile) { j.Probe.VideoCodec = "vp9" }},
		{"software", func(_ *Job, p *Profile) { p.HWAccel = "none" }},
		{"HEVC output", func(_ *Job, p *Profile) { p.VideoCodec = "hevc" }},
		{"unknown rate", func(j *Job, _ *Profile) { j.Probe.FrameRate = "" }},
		{"strict rate", func(_ *Job, p *Profile) { p.RatePolicy = "fail" }},
		{"invalid bitrate", func(_ *Job, p *Profile) { p.VideoBitrate = "bad" }},
		{"unsupported bitrate", func(_ *Job, p *Profile) { p.VideoBitrate = "100000001" }},
		{"nonexact scale", func(_ *Job, p *Profile) { p.Scale = "1000:-2" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := Job{SourceURL: job.SourceURL, Probe: job.Probe}
			p := profile
			tc.edit(&j, &p)
			if got := mesonSharedArgs(&j, p, 0, 60, "ffmpeg", args); got != nil {
				t.Fatalf("unsupported profile admitted: %v", got)
			}
		})
	}
	for _, gop := range []string{"0", "65536", "unknown"} {
		unsupported := append([]string(nil), args...)
		for i := 0; i+1 < len(unsupported); i++ {
			if unsupported[i] == "-g" {
				unsupported[i+1] = gop
			}
		}
		if mesonSharedArgs(job, profile, 0, 60, "ffmpeg", unsupported) != nil {
			t.Fatalf("unsupported GOP %q admitted", gop)
		}
	}
	for _, value := range []string{"0", "false", "off"} {
		t.Setenv("OPENLIST_MESON8B_SHARED", value)
		if mesonSharedArgs(job, profile, 0, 60, "ffmpeg", args) != nil {
			t.Fatalf("opt-out %q ignored", value)
		}
	}
}

func TestSharedOutputSizePreservesScaleRounding(t *testing.T) {
	probe := SourceProbe{Width: 1920, Height: 1080}
	for _, tc := range []struct {
		scale string
		w, h  int
	}{{"", 1920, 1080}, {"1280:-2", 1280, 720}, {"-2:720", 1280, 720}, {"768:576", 768, 576}, {"1000:-2", 0, 0}, {"iw/2:ih/2", 0, 0}, {"3840:2160", 0, 0}} {
		w, h := sharedOutputSize(probe, tc.scale)
		if w != tc.w || h != tc.h {
			t.Fatalf("scale %q: got %dx%d, want %dx%d", tc.scale, w, h, tc.w, tc.h)
		}
	}
}

func TestSharedConsumerKeepsAudioHLSAndDropsRawVideoWork(t *testing.T) {
	_, _, args := sharedTestInputs(t)
	consumer := sharedConsumerArgs(args, true)
	if optionValue(consumer, "-i") != "pipe:0" || optionValue(consumer, "-c:v") != "copy" ||
		optionValue(consumer, "-c:a") != "aac" || optionValue(consumer, "-b:a") != "160k" ||
		optionValue(consumer, "-ac") != "2" || optionValue(consumer, "-ar") != "48000" ||
		optionValue(consumer, "-hls_time") != "2" || !slices.Contains(consumer, args[len(args)-1]) ||
		optionValue(consumer, "-hash") != "adler32" || optionValue(consumer, "-format_version") != "1" || consumer[len(consumer)-1] != "pipe:1" {
		t.Fatalf("consumer lost audio/HLS settings: %v", consumer)
	}
	for _, option := range []string{"-vf", "-g", "-r", "-fps_mode", "-pix_fmt", "-b:v", "-force_key_frames", "-num_capture_buffers", "-num_output_buffers", "-t"} {
		if optionValue(consumer, option) != "" {
			t.Fatalf("raw-video option retained: %s in %v", option, consumer)
		}
	}
	if !slices.Contains(consumer, "0:a:0") || slices.Contains(consumer, "0:a:0?") {
		t.Fatalf("source audio is optional: %v", consumer)
	}
	if silent := sharedConsumerArgs(args, false); slices.Contains(silent, "0:a:0") || slices.Contains(silent, "0:a:0?") {
		t.Fatalf("silent source maps unexpected audio: %v", silent)
	}
}

func TestSharedVideoProbePublishesBeforeProducerEOF(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires host ffprobe")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "producer.ts")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	generate := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i",
		"testsrc2=size=96x64:rate=30", "-frames:v", "48", "-c:v", "libx264", "-threads", "1",
		"-bf", "0", "-g", "12", "-sc_threshold", "0", "-pix_fmt", "yuv420p", "-f", "mpegts", source)
	if out, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generate producer: %v: %s", err, out)
	}
	probe := exec.CommandContext(ctx, ffprobe, "-v", "error", "-select_streams", "v:0", "-show_packets",
		"-show_entries", "packet=pos", "-of", "json", source)
	packetData, err := probe.Output()
	if err != nil {
		t.Fatal(err)
	}
	var positions struct {
		Packets []struct{ Pos string } `json:"packets"`
	}
	if err := json.Unmarshal(packetData, &positions); err != nil || len(positions.Packets) != 48 {
		t.Fatalf("producer packets: %v: %s", err, packetData)
	}
	split, err := strconv.Atoi(positions.Packets[18].Pos)
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(source)
	if err != nil {
		t.Fatal(err)
	}
	input, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer input.Close()
	defer writer.Close()
	args := []string{"-i", "original.mp4", "-hls_time", "0.4", "-hls_list_size", "0",
		"-hls_flags", "independent_segments+temp_file", "-hls_segment_filename", filepath.Join(dir, "seg-%d.ts"),
		filepath.Join(dir, "index.m3u8")}
	consumer := exec.CommandContext(ctx, ffmpeg, sharedConsumerArgs(args, false)...)
	consumer.Stdin = input
	var output, diagnostics bytes.Buffer
	consumer.Stdout, consumer.Stderr = &output, &diagnostics
	if err := consumer.Start(); err != nil {
		t.Fatal(err)
	}
	waited := false
	defer func() {
		cancel()
		if !waited {
			_ = consumer.Wait()
		}
	}()
	if _, err := writer.Write(data[:split]); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(4 * time.Second)
	for {
		if info, err := os.Stat(filepath.Join(dir, "seg-0.ts")); err == nil && info.Size() > 0 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("first sealed HLS segment waited for producer EOF")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if _, err := writer.Write(data[split:]); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	err = consumer.Wait()
	waited = true
	if err != nil {
		t.Fatalf("consumer: %v: %s", err, diagnostics.String())
	}
	var packets int
	for _, line := range strings.Split(output.String(), "\n") {
		if line != "" && !strings.HasPrefix(line, "#") {
			packets++
		}
	}
	if packets != 48 {
		t.Fatalf("consumer emitted %d of 48 pictures", packets)
	}
}

func pythonProgram(t *testing.T, dir, name, source string) string {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("requires Python 3")
	}
	path := filepath.Join(dir, name)
	if err := os.WriteFile(path, []byte("#!/usr/bin/env python3\n"+source), 0o700); err != nil {
		t.Fatal(err)
	}
	return path
}

func awaitFile(t *testing.T, path string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if _, err := os.Stat(path); err == nil {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("file not created: %s", path)
}

func TestSharedPipelinePublishesBeforeProducerCompletes(t *testing.T) {
	dir := t.TempDir()
	first, release := filepath.Join(dir, "segment.ts"), filepath.Join(dir, "release")
	producer := pythonProgram(t, dir, "producer.py", `import pathlib,sys,time
print("MESON8B_SHARED_READY frames=2",file=sys.stderr,flush=True)
sys.stdout.buffer.write(b"first\n");sys.stdout.buffer.flush()
while not pathlib.Path(sys.argv[1]).exists():time.sleep(.005)
sys.stdout.buffer.write(b"last\n")
`)
	consumer := pythonProgram(t, dir, "consumer.py", `import pathlib,sys
first=sys.stdin.buffer.readline()
pathlib.Path(sys.argv[1]).write_bytes(first)
with open(sys.argv[1],"ab") as output:output.write(sys.stdin.buffer.read())
sys.stdout.write("#tb 0: 1/30\n0,0,0,1,5,00000001\n0,1,1,1,4,00000002\n")
`)
	done := make(chan error, 1)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	go func() {
		used, err := runSharedPipeline(ctx, "python3", []string{producer, release}, consumer, []string{first}, "30/1", io.Discard)
		if !used {
			err = fmt.Errorf("stream was not admitted: %v", err)
		}
		done <- err
	}()
	awaitFile(t, first)
	select {
	case err := <-done:
		t.Fatalf("pipeline ended before complete publication: %v", err)
	default:
	}
	if err := os.WriteFile(release, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(first)
	if string(data) != "first\nlast\n" {
		t.Fatalf("pipe lost its final bytes: %q", data)
	}
}

func TestSharedPreflightFailureFallsBackWithoutStartingConsumer(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if err := writeTestHelper(helper, []byte("import sys\nsys.stderr.write('admission rejected\\n')\nsys.exit(2)\n")); err != nil {
		t.Fatal(err)
	}
	called := 0
	previous := runProcess
	runProcess = func(_ context.Context, path string, actual []string, _ io.Writer) error {
		called++
		if path != "missing-ffmpeg" || strings.Join(actual, "\x00") != strings.Join(args, "\x00") {
			t.Fatalf("fallback changed original arguments: %s %v", path, actual)
		}
		return nil
	}
	t.Cleanup(func() { runProcess = previous })
	if err := runLocalTranscode(context.Background(), job, profile, 0, 60, "missing-ffmpeg", args, io.Discard); err != nil || called != 1 {
		t.Fatalf("preflight fallback: called=%d err=%v", called, err)
	}
}

func TestSharedAdmissionFailureNeverStartsConsumer(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "consumer-started")
	producer := pythonProgram(t, dir, "producer.py", `import sys
sys.stderr.write("not a marker MESON8B_SHARED_READY\n")
sys.exit(3)
`)
	consumer := pythonProgram(t, dir, "consumer.py", `import pathlib,sys
pathlib.Path(sys.argv[1]).touch()
`)
	used, err := runSharedPipeline(context.Background(), "python3", []string{producer}, consumer, []string{started}, "30/1", io.Discard)
	if used || err == nil {
		t.Fatalf("invalid admission accepted: used=%v err=%v", used, err)
	}
	if _, err := os.Stat(started); !os.IsNotExist(err) {
		t.Fatal("consumer started before admission")
	}
}

func TestSharedPostAdmissionFailureDoesNotFallback(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	job.Probe.AudioCodec = ""
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if err := writeTestHelper(helper, []byte("import sys\nprint('MESON8B_SHARED_READY frames=1',file=sys.stderr,flush=True)\nsys.exit(7)\n")); err != nil {
		t.Fatal(err)
	}
	consumer := pythonProgram(t, t.TempDir(), "consumer.py", `import sys
sys.stdin.buffer.read()
`)
	previous := runProcess
	runProcess = func(context.Context, string, []string, io.Writer) error {
		t.Fatal("fallback after admission")
		return nil
	}
	t.Cleanup(func() { runProcess = previous })
	if err := runLocalTranscode(context.Background(), job, profile, 0, 60, consumer, args, io.Discard); err == nil {
		t.Fatal("producer failure was hidden")
	}
}

func processStopped(pid int) bool {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	return os.IsNotExist(err) || (err == nil && strings.Contains(string(data), ") Z "))
}

func TestSharedGroupStateRecognizesOnlyLiveOwnedProcesses(t *testing.T) {
	for _, tc := range []struct {
		name, stat string
		live, fail bool
	}{
		{"live", "91 (odd ) process) S 1 12345 1", true, false},
		{"zombie", "91 (dead) Z 1 12345 1 " + strings.Repeat("0 ", 13) + "1", false, false},
		{"released", "91 (dead) X 1 12345 1 " + strings.Repeat("0 ", 13) + "1", false, false},
		{"live threads", "91 (leader) Z 1 12345 1 " + strings.Repeat("0 ", 13) + "2", true, false},
		{"unknown threads", "91 (leader) Z 1 12345 1", true, true},
		{"foreign", "91 (other) S 1 54321 1", false, false},
		{"malformed", "not a process stat", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "91")
			if err := os.Mkdir(path, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(path, "stat"), []byte(tc.stat), 0o600); err != nil {
				t.Fatal(err)
			}
			live, err := sharedGroupLive(dir, 12345)
			if live != tc.live || (err != nil) != tc.fail {
				t.Fatalf("group state: live=%v err=%v", live, err)
			}
		})
	}
}

func TestSharedGroupReadErrorsDoNotRetainForeignGroups(t *testing.T) {
	cmd := exec.Command("sleep", "60")
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	group, err := syscall.Getpgid(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		pid  int
		fail bool
	}{{"foreign", cmd.Process.Pid, false}, {"owned", os.Getpid(), true}} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			// A directory forces a read error even when tests run as root.
			if err := os.MkdirAll(filepath.Join(dir, strconv.Itoa(tc.pid), "stat"), 0o700); err != nil {
				t.Fatal(err)
			}
			live, err := sharedGroupLive(dir, group)
			if live != tc.fail || (err != nil) != tc.fail {
				t.Fatalf("unreadable group: live=%v err=%v", live, err)
			}
		})
	}
}

func TestSharedReapingDoesNotConsumeAnotherProcessGroup(t *testing.T) {
	owned, foreign := exec.Command("sleep", ".1"), exec.Command("sleep", ".1")
	for _, cmd := range []*exec.Cmd{owned, foreign} {
		cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		defer func(cmd *exec.Cmd) { _ = cmd.Process.Kill(); _ = cmd.Wait() }(cmd)
	}
	deadline := time.Now().Add(time.Second)
	for (!processStopped(owned.Process.Pid) || !processStopped(foreign.Process.Pid)) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !processStopped(owned.Process.Pid) || !processStopped(foreign.Process.Pid) {
		t.Fatal("children did not exit")
	}
	reapSharedChildren(owned.Process.Pid)
	if err := owned.Wait(); !errors.Is(err, syscall.ECHILD) {
		t.Fatalf("owned child was not reaped: %v", err)
	}
	if err := foreign.Wait(); err != nil {
		t.Fatalf("foreign child was reaped: %v", err)
	}
}

func TestSharedPendingCleanupRetainsAndEventuallyReleasesDevice(t *testing.T) {
	dir := t.TempDir()
	worker := filepath.Join(dir, "worker")
	finished := filepath.Join(dir, "finished")
	parent := pythonProgram(t, dir, "parent.py", `import pathlib,subprocess,sys,time
subprocess.Popen([sys.executable,"-c","import os,pathlib,sys,time;pathlib.Path(sys.argv[1]).write_text(str(os.getpid()));\nwhile not pathlib.Path(sys.argv[2]).exists():time.sleep(.005)",sys.argv[1],sys.argv[2]])
while not pathlib.Path(sys.argv[1]).exists():time.sleep(.005)
`)
	cmd := exec.Command(parent, worker, finished)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }()
	if !v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		t.Fatal("device slot was already retained")
	}
	released := make(chan struct{})
	var once sync.Once
	release := func() { once.Do(func() { v4l2m2m.LocalDeviceSlot.Release(1); close(released) }) }
	defer release()
	cause := errors.New("group cleanup deadline")
	pending := &sharedCleanupPending{groups: []int{cmd.Process.Pid}, cause: cause}
	wrapped := fmt.Errorf("producer: %w", pending)
	if !errors.Is(wrapped, cause) {
		t.Fatal("cleanup error lost its cause")
	}
	releaseLocalDevice(wrapped, release)
	select {
	case <-released:
		t.Fatal("device released while an owned worker still ran")
	case <-time.After(50 * time.Millisecond):
	}
	if v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		v4l2m2m.LocalDeviceSlot.Release(1)
		t.Fatal("pending cleanup allowed a second hardware owner")
	}
	if err := os.WriteFile(finished, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	select {
	case <-released:
	case <-time.After(2 * time.Second):
		t.Fatal("exited worker did not return the device slot")
	}
	if !v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		t.Fatal("device slot was not reusable after cleanup")
	}
	v4l2m2m.LocalDeviceSlot.Release(1)
}

func TestSharedZombieLeaderRetainsLiveThreadDescriptors(t *testing.T) {
	cc, err := exec.LookPath("cc")
	if err != nil {
		t.Skip("requires host C compiler for thread-group descriptor validation")
	}
	dir := t.TempDir()
	source, program := filepath.Join(dir, "thread.c"), filepath.Join(dir, "thread")
	code := `#include <fcntl.h>
#include <pthread.h>
#include <sys/file.h>
#include <unistd.h>
static void *worker(void *finish){while(access(finish,F_OK))usleep(5000);return 0;}
int main(int argc,char **argv){
 if(argc!=3)return 2;
 int fd=open(argv[1],O_RDWR|O_CREAT,0600);if(fd<0||flock(fd,LOCK_EX))return 1;
 pthread_t thread;if(pthread_create(&thread,0,worker,argv[2]))return 1;
 pthread_exit(0);
}
`
	if err := os.WriteFile(source, []byte(code), 0o600); err != nil {
		t.Fatal(err)
	}
	if out, err := exec.Command(cc, "-O2", "-Wall", "-Wextra", "-Werror", "-pthread", source, "-o", program).CombinedOutput(); err != nil {
		t.Fatalf("compile thread helper: %v: %s", err, out)
	}
	lock, finish := filepath.Join(dir, "lock"), filepath.Join(dir, "finish")
	cmd := exec.Command(program, lock, finish)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	awaitFile(t, lock)
	deadline := time.Now().Add(2 * time.Second)
	for !processStopped(cmd.Process.Pid) && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if !processStopped(cmd.Process.Pid) {
		t.Fatal("main thread did not become a zombie")
	}
	file, err := os.OpenFile(lock, os.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != syscall.EWOULDBLOCK {
		t.Fatalf("worker did not retain its descriptor: %v", err)
	}
	if live, err := sharedGroupLive("/proc", cmd.Process.Pid); err != nil || !live {
		t.Fatalf("zombie leader hid a live thread: live=%v err=%v", live, err)
	}
	if err := os.WriteFile(finish, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmd.Wait(); err != nil {
		t.Fatal(err)
	}
	if err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		t.Fatalf("exited group retained its descriptor: %v", err)
	}
}

func TestSharedCancellationStopsBothProcessGroupsBeforeReturning(t *testing.T) {
	dir := t.TempDir()
	producerPID, consumerPID := filepath.Join(dir, "producer-pids"), filepath.Join(dir, "consumer-pids")
	program := `import os,pathlib,subprocess,sys,time
child_ready=sys.argv[1]+".child-ready"
child=subprocess.Popen([sys.executable,"-c","import pathlib,signal,sys,time;signal.signal(signal.SIGTERM,signal.SIG_IGN);pathlib.Path(sys.argv[1]).touch();time.sleep(60)",child_ready])
while not pathlib.Path(child_ready).exists():time.sleep(.005)
pathlib.Path(sys.argv[1]).write_text(str(os.getpid())+" "+str(child.pid))
if sys.argv[2]=="producer":print("MESON8B_SHARED_READY frames=1",file=sys.stderr,flush=True)
while True:time.sleep(.01)
`
	producer := pythonProgram(t, dir, "producer.py", program)
	consumer := pythonProgram(t, dir, "consumer.py", program)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		used, err := runSharedPipeline(ctx, "python3", []string{producer, producerPID, "producer"}, consumer, []string{consumerPID, "consumer"}, "30/1", io.Discard)
		if !used || err == nil {
			err = fmt.Errorf("cancellation hidden: used=%v err=%v", used, err)
		}
		done <- err
	}()
	awaitFile(t, producerPID)
	awaitFile(t, consumerPID)
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("cancellation reported success")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("pipeline cancellation leaked processes")
	}
	for _, path := range []string{producerPID, consumerPID} {
		data, _ := os.ReadFile(path)
		for _, raw := range strings.Fields(string(data)) {
			pid, _ := strconv.Atoi(raw)
			if !processStopped(pid) {
				t.Fatalf("pipeline returned while process %d still ran", pid)
			}
		}
	}
}

func TestSharedChunkReleasesDeviceOnlyAfterBothGroupsStop(t *testing.T) {
	job, profile, _ := sharedTestInputs(t)
	job.Probe.AudioCodec = ""
	dir := t.TempDir()
	producerPID, consumerPID := filepath.Join(dir, "producer-pids"), filepath.Join(dir, "consumer-pids")
	program := `import os,pathlib,subprocess,sys,time
pid_path=%s
child_ready=pid_path+".child-ready"
child=subprocess.Popen([sys.executable,"-c","import pathlib,signal,sys,time;signal.signal(signal.SIGTERM,signal.SIG_IGN);pathlib.Path(sys.argv[1]).touch();time.sleep(60)",child_ready])
while not pathlib.Path(child_ready).exists():time.sleep(.005)
pathlib.Path(pid_path).write_text(str(os.getpid())+" "+str(child.pid))
%s
while True:time.sleep(.01)
`
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if err := writeTestHelper(helper, []byte(fmt.Sprintf(program, strconv.Quote(producerPID), `print("MESON8B_SHARED_READY frames=1",file=sys.stderr,flush=True)`))); err != nil {
		t.Fatal(err)
	}
	consumer := pythonProgram(t, dir, "consumer.py", fmt.Sprintf(program, strconv.Quote(consumerPID), ""))
	session := testSession(t, 1)
	session.Job, session.ProfDef, session.TotalDuration = job, profile, 60
	session.FFmpegPath = consumer
	session.chunks[0].State, session.chunks[0].gen = ChunkRunning, 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		NewChunkManager(nil).runChunk(ctx, cancel, session, 0, 1)
		close(done)
	}()
	awaitFile(t, producerPID)
	awaitFile(t, consumerPID)
	if v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		v4l2m2m.LocalDeviceSlot.Release(1)
		t.Fatal("shared pipeline did not retain the existing device slot")
	}
	setChunk(session, 0, ChunkKilled)
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("chunk cancellation did not release its processes")
	}
	if !v4l2m2m.LocalDeviceSlot.TryAcquire(1) {
		t.Fatal("completed cancellation retained the device slot")
	}
	defer v4l2m2m.LocalDeviceSlot.Release(1)
	for _, path := range []string{producerPID, consumerPID} {
		data, _ := os.ReadFile(path)
		for _, raw := range strings.Fields(string(data)) {
			pid, _ := strconv.Atoi(raw)
			if !processStopped(pid) {
				t.Fatalf("device released while process %d still ran", pid)
			}
		}
	}
}

func TestSharedConsumerFailureCancelsProducer(t *testing.T) {
	dir := t.TempDir()
	pidPath := filepath.Join(dir, "producer-pid")
	producer := pythonProgram(t, dir, "producer.py", `import os,pathlib,sys,time
pathlib.Path(sys.argv[1]).write_text(str(os.getpid()))
print("MESON8B_SHARED_READY frames=1",file=sys.stderr,flush=True)
while True:time.sleep(.01)
`)
	consumer := pythonProgram(t, dir, "consumer.py", "import sys\nsys.exit(4)\n")
	used, err := runSharedPipeline(context.Background(), "python3", []string{producer, pidPath}, consumer, nil, "30/1", nil)
	if !used || err == nil {
		t.Fatalf("consumer failure hidden: used=%v err=%v", used, err)
	}
	data, _ := os.ReadFile(pidPath)
	pid, _ := strconv.Atoi(string(data))
	if !processStopped(pid) {
		t.Fatal("producer kept running after consumer failed")
	}
}

func TestSharedLargeDiagnosticsDoNotBlockThePipe(t *testing.T) {
	dir := t.TempDir()
	producer := pythonProgram(t, dir, "producer.py", `import sys
sys.stderr.write("x"*131072+"\n")
print("MESON8B_SHARED_READY frames=1",file=sys.stderr,flush=True)
sys.stderr.write("y"*131072+"\n")
sys.stdout.buffer.write(b"payload")
`)
	consumer := pythonProgram(t, dir, "consumer.py", "import sys\nassert sys.stdin.buffer.read()==b'payload'\nprint('#tb 0: 1/30\\n0,0,0,1,7,00000001')\n")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	used, err := runSharedPipeline(ctx, "python3", []string{producer}, consumer, nil, "30/1", &limitedBuffer{maxSize: 4096})
	if !used || err != nil {
		t.Fatalf("large diagnostics blocked streaming: used=%v err=%v", used, err)
	}
}

func TestSharedPacketCounterRejectsMalformedData(t *testing.T) {
	valid := "#format: frame checksums\n#tb 0: 1/30\n0,0,0,1,10,00000001\n"
	if count, err := countSharedPackets(strings.NewReader(valid), "30/1"); err != nil || count != 1 {
		t.Fatalf("native framehash rejected: count=%d err=%v", count, err)
	}
	for _, line := range []string{"frame=1", "0,0,0,1,0,00000001", "0,0,0,1,10,not-a-hash", "1,0,0,1,10,00000001"} {
		if _, err := countSharedPackets(strings.NewReader(valid+line+"\n"), "30/1"); err == nil {
			t.Fatalf("malformed framehash accepted: %q", line)
		}
	}
}

func TestSharedPacketCounterChecksExactRelativeCadence(t *testing.T) {
	for _, tc := range []struct {
		name, rate, header string
		pts                []string
		valid              bool
	}{
		{"offset", "30/1", "#tb 0: 1/90000\n", []string{"126000", "129000", "132000"}, true},
		{"negative offset", "30/1", "#tb 0: 1/90000\n", []string{"-126000", "-123000", "-120000"}, true},
		{"fractional output ticks", "30000/1001", "#tb 0: 1/1000\n", []string{"100", "133", "167", "200", "233", "267"}, true},
		{"fractional exact ticks", "30000/1001", "#tb 0: 1/90000\n", []string{"0", "3003", "6006"}, true},
		{"maximum timestamps", "30/1", "#tb 0: 1/30\n", []string{"9223372036854775805", "9223372036854775806", "9223372036854775807"}, true},
		{"minimum timestamps", "30/1", "#tb 0: 1/30\n", []string{"-9223372036854775807", "-9223372036854775806", "-9223372036854775805"}, true},
		{"doubled clock", "30/1", "#tb 0: 1/90000\n", []string{"0", "6000", "12000"}, false},
		{"gradual drift", "30/1", "#tb 0: 1/90000\n", []string{"0", "3001", "6002", "9003"}, false},
		{"duplicate", "30/1", "#tb 0: 1/90000\n", []string{"0", "3000", "3000"}, false},
		{"backwards", "30/1", "#tb 0: 1/90000\n", []string{"0", "3000", "2999"}, false},
		{"missing timestamp", "30/1", "#tb 0: 1/90000\n", []string{"N/A"}, false},
		{"NOPTS sentinel", "30/1", "#tb 0: 1/90000\n", []string{"-9223372036854775808"}, false},
		{"missing time base", "30/1", "", []string{"0", "3000"}, false},
		{"zero time base", "30/1", "#tb 0: 0/90000\n", []string{"0", "3000"}, false},
		{"invalid time base", "30/1", "#tb 0: 1/0\n", []string{"0", "3000"}, false},
		{"wrong time base stream", "30/1", "#tb 1: 1/90000\n", []string{"0", "3000"}, false},
		{"repeated time base", "30/1", "#tb 0: 1/90000\n#tb 0: 1/90000\n", []string{"0", "3000"}, false},
		{"invalid admitted rate", "30/0", "#tb 0: 1/90000\n", []string{"0", "3000"}, false},
		{"low positive rate", "1/2", "#tb 0: 1/90000\n", []string{"0", "180000", "360000"}, true},
		{"high positive rate", "300/1", "#tb 0: 1/90000\n", []string{"0", "300", "600"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data := tc.header
			for _, pts := range tc.pts {
				data += "0,0," + pts + ",1,10,00000001\n"
			}
			count, err := countSharedPackets(strings.NewReader(data), tc.rate)
			if (err == nil) != tc.valid || tc.valid && count != int64(len(tc.pts)) {
				t.Fatalf("count=%d err=%v, valid=%v", count, err, tc.valid)
			}
		})
	}
}

func TestSharedPipelineRejectsChangedClockWithCompleteOfficialOutput(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	generate := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=30",
		"-frames:v", "12", "-c:v", "libx264", "-threads", "1", "-bf", "0", "-g", "6", "-qp", "0", "-pix_fmt", "yuv420p", source)
	if out, err := generate.CombinedOutput(); err != nil {
		t.Fatalf("generate source: %v: %s", err, out)
	}
	decode := func(path string) string {
		t.Helper()
		out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", path, "-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framemd5", "-").Output()
		if err != nil {
			t.Fatalf("decode output: %v", err)
		}
		var hashes []string
		for _, line := range strings.Split(string(out), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Split(line, ",")
			hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
		}
		if len(hashes) != 12 {
			t.Fatalf("incomplete decoded output: %d", len(hashes))
		}
		return strings.Join(hashes, "\n")
	}
	expectedContent := decode(source)
	producer := pythonProgram(t, dir, "producer.py", `import pathlib,sys
print("MESON8B_SHARED_READY frames=12",file=sys.stderr,flush=True)
sys.stdout.buffer.write(pathlib.Path(sys.argv[1]).read_bytes())
`)
	for _, doubled := range []bool{false, true} {
		t.Run(strconv.FormatBool(doubled), func(t *testing.T) {
			outDir := filepath.Join(dir, strconv.FormatBool(doubled))
			if err := os.Mkdir(outDir, 0o700); err != nil {
				t.Fatal(err)
			}
			input := filepath.Join(outDir, "input.ts")
			muxArgs := []string{"-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-c:v", "copy"}
			if doubled {
				muxArgs = append(muxArgs, "-bsf:v", "setts=pts=2*PTS:dts=2*DTS")
			}
			muxArgs = append(muxArgs, "-f", "mpegts", input)
			if out, err := exec.CommandContext(ctx, ffmpeg, muxArgs...).CombinedOutput(); err != nil {
				t.Fatalf("mux TS: %v: %s", err, out)
			}
			playlist := filepath.Join(outDir, "playlist.m3u8")
			args, err := ffmpegargs.Build(source, SourceProbe{VideoCodec: "h264", Width: 96, Height: 64, FrameRate: "30/1"},
				Profile{VideoCodec: "h264", VideoBitrate: "4000k", Scale: "96:-2", AudioCodec: "aac", HWAccel: "v4l2m2m"},
				1, 0, 0, 0, filepath.Join(outDir, "seg-%d.ts"), playlist, v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			used, err := runSharedPipeline(ctx, "python3", []string{producer, input}, ffmpeg, sharedConsumerArgs(args, false), "30/1", io.Discard)
			if !used || (err != nil) != doubled || doubled && !strings.Contains(err.Error(), "timestamps differ") {
				t.Fatalf("used=%v err=%v doubled=%v", used, err, doubled)
			}
			// The failure is the playback clock, even though both HLS outputs
			// contain all twelve independently decoded, unchanged pictures.
			if content := decode(playlist); content != expectedContent {
				t.Fatal("complete HLS pictures changed")
			}
		})
	}
}

func TestSharedPipelineRequiresAdmittedSourceAudio(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	ffprobe, err := exec.LookPath("ffprobe")
	if err != nil {
		t.Skip("requires host ffprobe")
	}
	dir := t.TempDir()
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	run := func(args ...string) {
		t.Helper()
		if output, err := exec.CommandContext(ctx, ffmpeg, args...).CombinedOutput(); err != nil {
			t.Fatalf("official FFmpeg: %v: %s", err, output)
		}
	}
	source := filepath.Join(dir, "source.mp4")
	run("-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=30",
		"-f", "lavfi", "-i", "sine=frequency=997:sample_rate=48000", "-t", "0.8",
		"-c:v", "libx264", "-threads", "1", "-bf", "0", "-g", "6", "-qp", "0", "-pix_fmt", "yuv420p",
		"-c:a", "aac", "-b:a", "160k", "-ac", "2", source)
	videoSource := filepath.Join(dir, "video.mp4")
	run("-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-c", "copy", videoSource)
	av, video := filepath.Join(dir, "av.ts"), filepath.Join(dir, "video.ts")
	run("-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-map", "0:a:0", "-c", "copy", "-f", "mpegts", av)
	run("-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-c", "copy", "-f", "mpegts", video)
	content := func(path string) string {
		t.Helper()
		output, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", path,
			"-map", "0:v:0", "-fps_mode", "passthrough", "-f", "framemd5", "-").Output()
		if err != nil {
			t.Fatalf("decode video: %v", err)
		}
		var rows []string
		for _, line := range strings.Split(string(output), "\n") {
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			fields := strings.Split(line, ",")
			rows = append(rows, strings.TrimSpace(fields[4])+","+strings.TrimSpace(fields[5]))
		}
		if len(rows) != 24 {
			t.Fatalf("incomplete video: %d", len(rows))
		}
		return strings.Join(rows, "\n")
	}
	expected := content(source)
	if content(video) != expected {
		t.Fatal("audio removal changed complete video pixels")
	}
	for _, tc := range []struct {
		name, source, producer, audio string
		wantError                     bool
	}{
		{"complete AV", source, av, "aac", false},
		{"producer audio omitted", source, video, "aac", false},
		{"silent source", videoSource, video, "", false},
		{"unexpected audio", videoSource, av, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			job, profile, _ := sharedTestInputs(t)
			job.SourceURL = tc.source
			job.Probe = SourceProbe{Duration: 0.8, VideoCodec: "h264", AudioCodec: tc.audio,
				PixFmt: "yuv420p", Width: 96, Height: 64, FrameRate: "30/1"}
			profile.Scale = "96:-2"
			out := filepath.Join(t.TempDir(), "playlist.m3u8")
			args, err := ffmpegargs.Build(tc.source, job.Probe, profile, 1, 0, 0.8, 0,
				filepath.Join(filepath.Dir(out), "seg-%d.ts"), out, v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv("SHARED_AUDIO_INPUT", tc.producer)
			helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
			marker := ""
			if tc.audio != "" {
				marker = sourceAudioMarker(t, tc.source)
			}
			program := "import os,pathlib,sys\n"
			if marker != "" {
				program += "print(" + strconv.Quote(marker) + ",file=sys.stderr,flush=True)\n"
			}
			program += "print('MESON8B_SHARED_READY frames=24',file=sys.stderr,flush=True)\nsys.stdout.buffer.write(pathlib.Path(os.environ['SHARED_AUDIO_INPUT']).read_bytes())\n"
			if err := writeTestHelper(helper, []byte(program)); err != nil {
				t.Fatal(err)
			}
			previous := runProcess
			runProcess = func(context.Context, string, []string, io.Writer) error {
				t.Fatal("fallback after audio stream admission")
				return nil
			}
			defer func() { runProcess = previous }()
			if mesonSharedArgs(job, profile, 0, 0.8, ffmpeg, args) == nil {
				t.Fatal("source admission declined")
			}
			err = runLocalTranscode(ctx, job, profile, 0, 0.8, ffmpeg, args, io.Discard)
			if (err != nil) != tc.wantError || tc.wantError && !strings.Contains(err.Error(), "shared FFmpeg") {
				t.Fatalf("audio preservation result: %v, wantError=%v", err, tc.wantError)
			}
			if tc.wantError {
				return
			}
			if content(out) != expected {
				t.Fatal("complete HLS video changed")
			}
			output, err := exec.CommandContext(ctx, ffprobe, "-v", "error", "-count_packets",
				"-select_streams", "a", "-show_entries", "stream=codec_name,nb_read_packets", "-of", "json", out).Output()
			if err != nil {
				t.Fatal(err)
			}
			var probe struct {
				Streams []struct {
					Codec   string `json:"codec_name"`
					Packets string `json:"nb_read_packets"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(output, &probe); err != nil {
				t.Fatal(err)
			}
			if tc.audio == "" {
				if len(probe.Streams) != 0 {
					t.Fatal("silent source gained audio")
				}
			} else if len(probe.Streams) != 1 || probe.Streams[0].Codec != "aac" {
				t.Fatal("complete AV output lost AAC")
			} else if count, err := strconv.Atoi(probe.Streams[0].Packets); err != nil || count <= 0 {
				t.Fatal("AAC output has no packets")
			}
		})
	}
}

func audioFramehashManifest(t *testing.T, samples int64, rate int64) *sharedAudioManifest {
	t.Helper()
	output := (samples*48000 + rate - 1) / rate
	return &sharedAudioManifest{Version: 2, Codec: "aac", Profile: "LC", SampleRate: rate,
		Channels: 2, FrameSamples: 1024, TimeBase: fmt.Sprintf("1/%d", rate), VideoOrigin: "0", InputOffset: "0",
		DecodedSamples: samples, OutputSamples: output, ExpectedPackets: (output+1023)/1024 + 1,
		EffectiveStart: "0", LogicalEnd: new(big.Rat).SetFrac64(samples, rate).RatString(),
		SourceSHA256: strings.Repeat("0", 64)}
}

func TestSharedEncodedAudioChecksSourceSamplesAndClock(t *testing.T) {
	manifest := audioFramehashManifest(t, 4096, 48000)
	data := "#tb 0: 1/90000\n#tb 1: 1/48000\n#media_type 1: audio\n#codec_id 1: aac\n#sample_rate 1: 48000\n"
	data += "0,126000,126000,3000,100,00000001\n0,129000,129000,3000,100,00000002\n0,132000,132000,3000,100,00000003\n"
	for i := int64(0); i < manifest.ExpectedPackets; i++ {
		pts := int64(67200-1024) + i*1024
		data += fmt.Sprintf("1,%d,%d,1024,100,00000004\n", pts, pts)
	}
	if count, err := countSharedPackets(strings.NewReader(data), "30/1", manifest); err != nil || count != 3 {
		t.Fatalf("complete AAC rejected: count=%d err=%v", count, err)
	}
	for _, tc := range []struct{ name, data string }{
		{"missing audio", strings.Split(data, "1,")[0]},
		{"missing rate", strings.Replace(data, "#sample_rate 1: 48000\n", "", 1)},
		{"wrong rate", strings.Replace(data, "#sample_rate 1: 48000", "#sample_rate 1: 44100", 1)},
		{"duplicate rate", strings.Replace(data, "#sample_rate 1: 48000", "#sample_rate 1: 48000\n#sample_rate 1: 48000", 1)},
		{"tail removed", data[:strings.LastIndex(strings.TrimSuffix(data, "\n"), "\n")+1]},
		{"short tail", strings.Replace(data, "1,70272,70272,1024", "1,70272,70272,1", 1)},
		{"large packet", strings.Replace(data, "1,70272,70272,1024", "1,70272,70272,2048", 1)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := countSharedPackets(strings.NewReader(tc.data), "30/1", manifest); err == nil {
				t.Fatal("incomplete AAC passed")
			}
		})
	}
	for _, fault := range []string{"shift", "drift", "duplicate", "gap"} {
		t.Run(fault, func(t *testing.T) {
			rows := strings.Split(data, "\n")
			index := int64(0)
			for i, row := range rows {
				if !strings.HasPrefix(row, "1,") {
					continue
				}
				pts := int64(67200-1024) + index*1024
				switch fault {
				case "shift":
					pts += 14400
				case "drift":
					pts += index
				case "duplicate":
					if index == 2 {
						pts -= 1024
					}
				case "gap":
					if index >= 2 {
						pts += 1024
					}
				}
				rows[i] = fmt.Sprintf("1,%d,%d,1024,100,00000004", pts, pts)
				index++
			}
			if _, err := countSharedPackets(strings.NewReader(strings.Join(rows, "\n")), "30/1", manifest); err == nil {
				t.Fatal("wrong AAC clock passed")
			}
		})
	}
}

func TestSharedSourceChecksumReadsEveryByteFromTheOpenedFile(t *testing.T) {
	setChecksumHelper(t)
	for _, size := range []int{0, 1, 63, 64, 65, 1024*1024 + 17} {
		t.Run(strconv.Itoa(size), func(t *testing.T) {
			data := make([]byte, size)
			for i := range data {
				data[i] = byte(i % 251)
			}
			path := filepath.Join(t.TempDir(), "source ' with spaces.mp4")
			if err := os.WriteFile(path, data, 0o600); err != nil {
				t.Fatal(err)
			}
			expected := fmt.Sprintf("%x", sha256.Sum256(data))
			if err := verifySharedAudioSource(context.Background(), path, expected); err != nil {
				t.Fatal(err)
			}
			if err := verifySharedAudioSource(context.Background(), path, strings.Repeat("0", 64)); err == nil {
				t.Fatal("changed source digest passed")
			}
		})
	}
}

func TestSharedSourceChecksumCancelsAndRejectsWorkerFailure(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "source.mp4")
	if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	for _, program := range []string{"#!/bin/sh\nprintf invalid", "#!/bin/sh\nexit 1", "#!/bin/sh\nexec sleep 30"} {
		t.Run(program, func(t *testing.T) {
			worker := filepath.Join(t.TempDir(), "shared-transcode")
			if err := os.WriteFile(worker, []byte(program), 0o700); err != nil {
				t.Fatal(err)
			}
			t.Setenv("OPENLIST_MESON8B_SHARED_HELPER", worker)
			ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
			defer cancel()
			started := time.Now()
			err := verifySharedAudioSource(ctx, path, strings.Repeat("0", 64))
			if err == nil || time.Since(started) > time.Second {
				t.Fatalf("worker failure was not bounded: %v", err)
			}
			if strings.Contains(program, "sleep") && !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("cancellation was lost: %v", err)
			}
		})
	}
}

func TestSharedSourceIdentityRejectsSameBytesAfterRewriteOrReplacement(t *testing.T) {
	setChecksumHelper(t)
	path := filepath.Join(t.TempDir(), "source.mp4")
	if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
		t.Fatal(err)
	}
	digest, err := hashSharedAudioSource(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	state, err := os.Stat(path)
	if err != nil || !sameSharedSource(digest.state, state) {
		t.Fatalf("unchanged source rejected: %v", err)
	}
	for _, replace := range []bool{false, true} {
		if replace {
			if err := os.Remove(path); err != nil {
				t.Fatal(err)
			}
		}
		if err := os.WriteFile(path, []byte("source"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, digest.state.ModTime(), digest.state.ModTime()); err != nil {
			t.Fatal(err)
		}
		state, err = os.Stat(path)
		if err != nil || sameSharedSource(digest.state, state) {
			t.Fatalf("changed identity accepted replace=%v: %v", replace, err)
		}
	}
}

func TestSharedDirectAudioRetainsAudioLeadingVideo(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires host FFmpeg")
	}
	for _, origin := range []string{"0", "2"} {
		t.Run(origin, func(t *testing.T) {

			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			source, input := filepath.Join(dir, "audio-leads.mp4"), filepath.Join(dir, "video.ts")
			generate := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=30:duration=0.8", "-f", "lavfi", "-i", "sine=sample_rate=48000:duration=1", "-filter:v", "setpts=PTS+0.2/TB", "-copyts", "-c:v", "libx264", "-threads", "1", "-bf", "0", "-g", "6", "-pix_fmt", "yuv420p", "-c:a", "aac", "-ac", "2", "-avoid_negative_ts", "disabled", "-output_ts_offset", origin, source)
			if out, err := generate.CombinedOutput(); err != nil {
				t.Fatalf("source:%v%s", err, out)
			}
			if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-c", "copy", "-f", "mpegts", input).CombinedOutput(); err != nil {
				t.Fatalf("mux:%v%s", err, out)
			}
			manifest, err := parseSharedAudio([]byte(strings.TrimPrefix(sourceAudioMarker(t, source), sharedAudioMarker)))
			if err != nil {
				t.Fatal(err)
			}
			if origin == "0" && (manifest.EffectiveStart != "-1/5" || manifest.InputOffset != "-1/5") {
				t.Fatalf("leading audio contract:%+v", manifest)
			}
			if origin != "0" {
				videoOrigin, err := sharedAudioTime(manifest.VideoOrigin)
				if err != nil || videoOrigin.Cmp(big.NewRat(2, 1)) < 0 {
					t.Fatalf("nonzero video origin: %s %v", manifest.VideoOrigin, err)
				}
				start, err := sharedAudioTime(manifest.EffectiveStart)
				if err != nil || start.Sign() >= 0 {
					t.Fatalf("audio must lead video: %s %v", manifest.EffectiveStart, err)
				}
			}
			args, err := ffmpegargs.Build(source, SourceProbe{VideoCodec: "h264", AudioCodec: "aac", Width: 96, Height: 64, FrameRate: "30/1"}, Profile{VideoCodec: "h264", AudioCodec: "aac", HWAccel: "v4l2m2m"}, 1, 0, 0, 0, filepath.Join(dir, "seg-%d.ts"), filepath.Join(dir, "playlist.m3u8"), v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			consumer, err := sharedDirectAudioArgs(sharedConsumerArgs(args, false), source, manifest)
			if err != nil {
				t.Fatal(err)
			}
			f, err := os.Open(input)
			if err != nil {
				t.Fatal(err)
			}
			defer f.Close()
			command := exec.CommandContext(ctx, ffmpeg, consumer...)
			command.Stdin = f
			var packets, stderr bytes.Buffer
			command.Stdout = &packets
			command.Stderr = &stderr
			if err := command.Run(); err != nil {
				t.Fatalf("direct audio:%v%s", err, stderr.String())
			}
			// Removing only the probe optimization must retain every encoded packet
			// and timestamp, including audio that starts before a nonzero video origin.
			baselineArgs := make([]string, 0, len(consumer))
			for _, arg := range consumer {
				if arg != "-nofind_stream_info" {
					baselineArgs = append(baselineArgs, arg)
				}
			}
			if _, err := f.Seek(0, io.SeekStart); err != nil {
				t.Fatal(err)
			}
			baseline := exec.CommandContext(ctx, ffmpeg, baselineArgs...)
			baseline.Stdin = f
			var original, baselineStderr bytes.Buffer
			baseline.Stdout, baseline.Stderr = &original, &baselineStderr
			if err := baseline.Run(); err != nil {
				t.Fatalf("baseline audio:%v%s", err, baselineStderr.String())
			}
			if !bytes.Equal(packets.Bytes(), original.Bytes()) {
				t.Fatalf("probe optimization changed encoded packets or timestamps")
			}
			if count, err := countSharedPacketsMode(&packets, "30/1", manifest, optionValue(consumer, "-c:a") == "copy"); err != nil || count != 24 {
				t.Fatalf("audio leading clock count=%d err=%v", count, err)
			}
		})
	}
}

func TestSharedAudioSourceIdentityFailureDoesNotFallback(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(strconv.FormatBool(removed), func(t *testing.T) {
			job, profile, args := sharedTestInputs(t)
			helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
			marker := strings.Replace(fakeSharedAudioMarker(), strings.Repeat("0", 64), strings.Repeat("1", 64), 1)
			program := "import pathlib,sys\nprint(" + strconv.Quote(marker) + ",file=sys.stderr,flush=True)\n"
			if removed {
				program += "pathlib.Path(" + strconv.Quote(job.SourceURL) + ").unlink()\n"
			}
			program += "print('MESON8B_SHARED_READY frames=1',file=sys.stderr,flush=True)\n"
			if err := writeTestHelper(helper, []byte(program)); err != nil {
				t.Fatal(err)
			}
			previous := runProcess
			runProcess = func(context.Context, string, []string, io.Writer) error {
				t.Fatal("fallback after source identity admission")
				return nil
			}
			defer func() { runProcess = previous }()
			err := runLocalTranscode(context.Background(), job, profile, 0, 60, "missing-ffmpeg", args, io.Discard)
			if err == nil || !strings.Contains(err.Error(), "shared audio source") {
				t.Fatalf("source identity passed: %v", err)
			}
		})
	}
}

func TestSharedSourceManifestOverflowAndTrailingDataRejected(t *testing.T) {
	for _, data := range []string{
		fakeSharedAudioMarker() + " {}",
		strings.Replace(fakeSharedAudioMarker(), `"decoded_samples":1024`, `"decoded_samples":9223372036854775807`, 1),
		strings.Replace(fakeSharedAudioMarker(), `"source_sha256":"`+strings.Repeat("0", 64)+`"`, `"source_sha256":"00"`, 1),
	} {
		if _, err := parseSharedAudio([]byte(strings.TrimPrefix(data, sharedAudioMarker))); err == nil {
			t.Fatal("invalid source manifest passed")
		}
	}
}

func TestSharedAudioManifestIsRequiredBeforeAdmission(t *testing.T) {
	dir := t.TempDir()
	started := filepath.Join(dir, "consumer-started")
	consumer := pythonProgram(t, dir, "consumer.py", "import pathlib,sys\npathlib.Path(sys.argv[1]).touch()\n")
	for _, marker := range []string{"", "MESON8B_SHARED_AUDIO {}", fakeSharedAudioMarker() + "\n" + fakeSharedAudioMarker(), strings.Replace(fakeSharedAudioMarker(), `"version":2`, `"version":1`, 1), strings.Replace(fakeSharedAudioMarker(), `"frame_samples":1024`, `"frame_samples":960`, 1)} {
		producer := pythonProgram(t, t.TempDir(), "producer.py", "import sys\nprint("+strconv.Quote(marker)+",file=sys.stderr,flush=True)\nprint('MESON8B_SHARED_READY frames=1',file=sys.stderr,flush=True)\n")
		used, err := runSharedPipeline(context.Background(), "python3", []string{producer}, consumer, []string{started}, "30/1", io.Discard, sharedAudioSource{required: true, path: filepath.Join(dir, "source.mp4")})
		if used || err == nil {
			t.Fatalf("bad audio manifest admitted: used=%v err=%v", used, err)
		}
		if _, err := os.Stat(started); !os.IsNotExist(err) {
			t.Fatal("consumer started before source audio validation")
		}
	}
}

func TestSharedDirectAudioTeeEscapesAndFailsHLSBranch(t *testing.T) {
	ffmpeg, err := exec.LookPath("ffmpeg")
	if err != nil {
		t.Skip("requires official FFmpeg")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	command := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate=30", "-f", "lavfi", "-i", "sine=sample_rate=48000", "-t", "0.4", "-c:v", "libx264", "-threads", "1", "-bf", "0", "-c:a", "aac", source)
	if out, err := command.CombinedOutput(); err != nil {
		t.Fatalf("generate: %v %s", err, out)
	}
	input := filepath.Join(dir, "video.ts")
	if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", source, "-map", "0:v:0", "-c:v", "copy", "-f", "mpegts", input).CombinedOutput(); err != nil {
		t.Fatalf("mux: %v %s", err, out)
	}
	marker := sourceAudioMarker(t, source)
	manifest, err := parseSharedAudio([]byte(strings.TrimPrefix(marker, sharedAudioMarker)))
	if err != nil {
		t.Fatal(err)
	}
	for _, bad := range []bool{false, true} {
		outDir := filepath.Join(dir, `space ' quote | colon : brackets [] slash \`, strconv.FormatBool(bad))
		if err := os.MkdirAll(outDir, 0o700); err != nil {
			t.Fatal(err)
		}
		playlist := filepath.Join(outDir, "playlist.m3u8")
		if bad {
			if err := os.Mkdir(playlist, 0o700); err != nil {
				t.Fatal(err)
			}
		}
		args, err := ffmpegargs.Build(source, SourceProbe{VideoCodec: "h264", Width: 96, Height: 64, FrameRate: "30/1"}, Profile{VideoCodec: "h264", AudioCodec: "aac", HWAccel: "v4l2m2m"}, 1, 0, 0, 0, filepath.Join(outDir, "seg-%d.ts"), playlist, v4l2m2m.Caps{})
		if err != nil {
			t.Fatal(err)
		}
		consumer, err := sharedDirectAudioArgs(sharedConsumerArgs(args, false), source, manifest)
		if err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(input)
		if err != nil {
			t.Fatal(err)
		}
		command := exec.CommandContext(ctx, ffmpeg, consumer...)
		command.Stdin = f
		var hash, stderr bytes.Buffer
		command.Stdout = &hash
		command.Stderr = &stderr
		err = command.Run()
		f.Close()
		if err == nil && bad {
			err = verifySharedAudioHLS([]string{playlist})
		}
		if (err != nil) != bad {
			t.Fatalf("tee path/error bad=%v err=%v %s args=%v", bad, err, stderr.String(), consumer)
		}
		if !bad {
			if count, err := countSharedPackets(&hash, "30/1", manifest); err != nil || count != 12 {
				t.Fatalf("tee packets: %d %v %s", count, err, stderr.String())
			}
		}
	}
}

func TestSharedShortSuccessCannotFallbackOrPass(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	job.Probe.AudioCodec = ""
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if err := writeTestHelper(helper, []byte("import sys\nprint('MESON8B_SHARED_READY frames=2',file=sys.stderr,flush=True)\nsys.stdout.write('two source pictures')\n")); err != nil {
		t.Fatal(err)
	}
	consumer := pythonProgram(t, t.TempDir(), "consumer.py", "import sys\nsys.stdin.buffer.read()\nprint('#tb 0: 1/30\\n0,0,0,1,10,00000001')\n")
	previous := runProcess
	runProcess = func(context.Context, string, []string, io.Writer) error {
		t.Fatal("fallback after short admitted stream")
		return nil
	}
	t.Cleanup(func() { runProcess = previous })
	if err := runLocalTranscode(context.Background(), job, profile, 0, 60, consumer, args, io.Discard); err == nil || !strings.Contains(err.Error(), "count 1 differs from admitted 2") {
		t.Fatalf("short successful processes passed: %v", err)
	}
}

func TestSharedReadinessRequiresValidFrameCount(t *testing.T) {
	dir := t.TempDir()
	consumer := pythonProgram(t, dir, "consumer.py", "raise RuntimeError('must not start')\n")
	for i, marker := range []string{"MESON8B_SHARED_READY", "MESON8B_SHARED_READY frames=0", "MESON8B_SHARED_READY frames=-1", "MESON8B_SHARED_READY frames=1 junk"} {
		producer := pythonProgram(t, dir, fmt.Sprintf("producer-%d.py", i), "import sys\nprint("+strconv.Quote(marker)+",file=sys.stderr,flush=True)\n")
		used, err := runSharedPipeline(context.Background(), "python3", []string{producer}, consumer, nil, "30/1", io.Discard)
		if used || err == nil {
			t.Fatalf("invalid marker admitted: %q used=%v err=%v", marker, used, err)
		}
	}
}

func TestSharedConsumerWithOfficialFFmpeg(t *testing.T) {
	for _, tc := range []struct {
		fps      string
		duration string
		limit    float64
		frames   string
	}{{"30", "0.4", 0, "12"}, {"60", "1", 1, "60"}} {
		t.Run(tc.fps+"fps", func(t *testing.T) {
			ffmpeg, err := exec.LookPath("ffmpeg")
			if err != nil {
				t.Skip("requires host FFmpeg")
			}
			ffprobe, err := exec.LookPath("ffprobe")
			if err != nil {
				t.Skip("requires host ffprobe")
			}
			dir := t.TempDir()
			input := filepath.Join(dir, "source.mp4")
			producerTS := filepath.Join(dir, "producer.ts")
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			generate := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-f", "lavfi", "-i", "testsrc2=size=96x64:rate="+tc.fps, "-f", "lavfi", "-i", "sine=frequency=997:sample_rate=48000", "-t", tc.duration, "-c:v", "libx264", "-threads", "1", "-bf", "0", "-g", "6", "-pix_fmt", "yuv420p", "-c:a", "aac", input)
			if out, err := generate.CombinedOutput(); err != nil {
				t.Fatalf("generate TS: %v: %s", err, out)
			}
			if out, err := exec.CommandContext(ctx, ffmpeg, "-nostdin", "-v", "error", "-i", input, "-map", "0:v:0", "-c:v", "copy", "-f", "mpegts", producerTS).CombinedOutput(); err != nil {
				t.Fatalf("mux producer: %v: %s", err, out)
			}
			manifest, err := parseSharedAudio([]byte(strings.TrimPrefix(sourceAudioMarker(t, input), sharedAudioMarker)))
			if err != nil {
				t.Fatal(err)
			}
			profile := Profile{VideoCodec: "h264", VideoBitrate: "4000k", Scale: "96:-2", AudioCodec: "aac", AudioBitrate: "160k", HWAccel: "v4l2m2m"}
			args, err := ffmpegargs.Build("unused.mp4", SourceProbe{VideoCodec: "h264", Width: 96, Height: 64, FrameRate: tc.fps + "/1"}, profile, 1, 0, tc.limit, 0, filepath.Join(dir, "seg-%d.ts"), filepath.Join(dir, "playlist.m3u8"), v4l2m2m.Caps{})
			if err != nil {
				t.Fatal(err)
			}
			file, err := os.Open(producerTS)
			if err != nil {
				t.Fatal(err)
			}
			defer file.Close()
			consumerArgs, err := sharedDirectAudioArgs(sharedConsumerArgs(args, false), input, manifest)
			if err != nil {
				t.Fatal(err)
			}
			consumer := exec.CommandContext(ctx, ffmpeg, consumerArgs...)
			consumer.Stdin = file
			var counter, errors bytes.Buffer
			consumer.Stdout, consumer.Stderr = &counter, &errors
			if err := consumer.Run(); err != nil {
				t.Fatalf("official FFmpeg consumer: %v: %s", err, errors.String())
			}
			packetData := counter.String()
			expected, _ := strconv.ParseInt(tc.frames, 10, 64)
			if count, err := countSharedPacketsMode(&counter, tc.fps+"/1", manifest, optionValue(consumerArgs, "-c:a") == "copy"); err != nil || count != expected {
				t.Fatalf("official encoded-AU counter changed: count=%d err=%v\n%s", count, err, packetData)
			}
			probe := exec.CommandContext(ctx, ffprobe, "-v", "error", "-count_frames", "-show_entries", "stream=codec_type,width,height,nb_read_frames,channels,sample_rate", "-of", "json", filepath.Join(dir, "playlist.m3u8"))
			out, err := probe.Output()
			if err != nil {
				t.Fatalf("probe HLS: %v: %s", err, out)
			}
			var streams struct {
				Streams []struct {
					CodecType  string `json:"codec_type"`
					Width      int    `json:"width"`
					Height     int    `json:"height"`
					Frames     string `json:"nb_read_frames"`
					Channels   int    `json:"channels"`
					SampleRate string `json:"sample_rate"`
				} `json:"streams"`
			}
			if err := json.Unmarshal(out, &streams); err != nil || len(streams.Streams) != 2 {
				t.Fatalf("HLS streams changed: %v: %s", err, out)
			}
			for _, stream := range streams.Streams {
				if stream.CodecType == "video" && (stream.Width != 96 || stream.Height != 64 || stream.Frames != tc.frames) {
					t.Fatalf("HLS video changed: %+v", stream)
				}
				if stream.CodecType == "audio" && (stream.Channels != 2 || stream.SampleRate != "48000") {
					t.Fatalf("HLS audio settings changed: %+v", stream)
				}
			}
			for _, path := range []string{input, filepath.Join(dir, "playlist.m3u8")} {
				decode := exec.CommandContext(ctx, ffmpeg, "-v", "error", "-i", path, "-map", "0:v:0", "-f", "framehash", "-")
				out, err := decode.Output()
				if err != nil {
					t.Fatalf("decode copied video: %v", err)
				}
				var hashes []string
				for _, line := range strings.Split(string(out), "\n") {
					if strings.HasPrefix(line, "0,") {
						fields := strings.Split(line, ",")
						hashes = append(hashes, strings.TrimSpace(fields[len(fields)-1]))
					}
				}
				if path == input {
					args = hashes
				} else if strings.Join(args, ",") != strings.Join(hashes, ",") {
					t.Fatal("video-copy HLS changed decoded pixels")
				}
			}
		})
	}
}

func TestSharedAudioHashOverlapsProducerAdmission(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "source.mp4")
	if err := os.WriteFile(source, []byte("source-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(source)
	if err != nil {
		t.Fatal(err)
	}
	producerStarted := filepath.Join(dir, "producer-started")
	consumerStarted := filepath.Join(dir, "consumer-started")
	hashDone := make(chan struct{})
	origHash := sharedAudioHash
	t.Cleanup(func() { sharedAudioHash = origHash })

	// 1. Producer starts while sharedAudioHash is still running, and consumer
	//    still receives the completed verified digest before launching.
	sharedAudioHash = func(ctx context.Context, path string) (*sharedSourceDigest, error) {
		defer close(hashDone)
		deadline := time.Now().Add(5 * time.Second)
		for {
			if _, err := os.Stat(producerStarted); err == nil {
				break
			}
			if ctx.Err() != nil || time.Now().After(deadline) {
				return nil, fmt.Errorf("producer never started while hash ran")
			}
			time.Sleep(5 * time.Millisecond)
		}
		return &sharedSourceDigest{value: strings.Repeat("a", 64), state: info}, nil
	}
	marker := strings.Replace(fakeSharedAudioMarker(), strings.Repeat("0", 64), strings.Repeat("a", 64), 1)
	producer := pythonProgram(t, dir, "producer.py", "import pathlib,sys\n"+
		"pathlib.Path("+strconv.Quote(producerStarted)+").touch()\n"+
		"print("+strconv.Quote(marker)+",file=sys.stderr,flush=True)\n"+
		"print('MESON8B_SHARED_READY frames=1',file=sys.stderr,flush=True)\n")
	consumer := pythonProgram(t, dir, "consumer.py", "import pathlib,sys\npathlib.Path("+strconv.Quote(consumerStarted)+").touch()\n")
	consumerArgs := []string{"-i", "pipe:0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k", "-ac", "2", "-ar", "48000", "-f", "hls", filepath.Join(dir, "out.m3u8")}
	_, err = runSharedPipeline(context.Background(), "python3", []string{producer}, consumer, consumerArgs, "30/1", io.Discard, sharedAudioSource{required: true, path: source})
	// Consumer stub does not emit framehash, so pipeline fails after launching consumer.
	if err == nil {
		t.Fatal("expected stub consumer failure")
	}
	select {
	case <-hashDone:
	default:
		t.Fatal("runSharedPipeline returned before background hash goroutine finished")
	}
	if _, err := os.Stat(producerStarted); err != nil {
		t.Fatal("producer did not start in parallel with hash")
	}
	if _, err := os.Stat(consumerStarted); err != nil {
		t.Fatal("consumer did not start after matching overlapped hash: err=" + err.Error())
	}

	// 2. Mismatched overlapped hash rejects before launching consumer.
	if err := os.Remove(consumerStarted); err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
	sharedAudioHash = func(ctx context.Context, path string) (*sharedSourceDigest, error) {
		return &sharedSourceDigest{value: strings.Repeat("b", 64), state: info}, nil
	}
	used, err := runSharedPipeline(context.Background(), "python3", []string{producer}, consumer, consumerArgs, "30/1", io.Discard, sharedAudioSource{required: true, path: source})
	if !used || err == nil || !strings.Contains(err.Error(), "changed after admission") {
		t.Fatalf("expected hash mismatch rejection, got used=%v err=%v", used, err)
	}
	if _, err := os.Stat(consumerStarted); !os.IsNotExist(err) {
		t.Fatal("consumer started despite mismatched overlapped hash")
	}
}

func TestSharedDirectAudioCopySelectionAndFallback(t *testing.T) {
	baseArgs := []string{
		"-i", "pipe:0", "-c:v", "copy", "-c:a", "aac", "-b:a", "160k", "-ac", "2", "-ar", "48000",
		"-f", "hls", "-hls_time", "2", "/tmp/playlist.m3u8",
	}
	baseManifest := func() *sharedAudioManifest {
		return &sharedAudioManifest{
			Version: 2, Codec: "aac", Profile: "LC", SampleRate: 48000, Channels: 2, FrameSamples: 1024,
			TimeBase: "1/48000", VideoOrigin: "0", InputOffset: "0", EffectiveStart: "0", LogicalEnd: "1",
			DecodedSamples: 48128, OutputSamples: 48128, ExpectedPackets: 48,
			PrimingSamples: 1024, DiscardPadding: 0, SourceSHA256: strings.Repeat("0", 64),
		}
	}

	// Eligible stereo 48 kHz AAC-LC with priming=1024 or priming=0 selects -c:a copy.
	for _, priming := range []int64{0, 1024} {
		m := baseManifest()
		m.PrimingSamples = priming
		if priming == 0 {
			m.DecodedSamples, m.OutputSamples, m.ExpectedPackets = 49152, 49152, 49
		}
		got, err := sharedDirectAudioArgs(baseArgs, "/tmp/source.mp4", m)
		if err != nil {
			t.Fatalf("priming=%d: %v", priming, err)
		}
		if optionValue(got, "-c:a") != "copy" {
			t.Fatalf("priming=%d: expected -c:a copy, got %v", priming, got)
		}
		for _, stripped := range []string{"-b:a", "-ac", "-ar"} {
			if optionValue(got, stripped) != "" {
				t.Fatalf("priming=%d: expected %s stripped with -c:a copy, got %v", priming, stripped, got)
			}
		}
	}

	// Incompatible stream properties or explicit audio transforms fall back to AAC re-encode.
	cases := []struct {
		name   string
		mutate func(*sharedAudioManifest)
		extra  []string
	}{
		{"sample_rate_44100", func(m *sharedAudioManifest) { m.SampleRate = 44100 }, nil},
		{"mono", func(m *sharedAudioManifest) { m.Channels = 1 }, nil},
		{"discard_padding", func(m *sharedAudioManifest) { m.DiscardPadding = 128; m.DecodedSamples -= 128 }, nil},
		{"non_multiple", func(m *sharedAudioManifest) { m.DecodedSamples = 48000 }, nil},
		{"audio_filter", func(m *sharedAudioManifest) {}, []string{"-af", "volume=1"}},
		{"audio_bsf", func(m *sharedAudioManifest) {}, []string{"-bsf:a", "aac_adtstoasc"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			m := baseManifest()
			tc.mutate(m)
			args := append([]string(nil), baseArgs[:10]...)
			args = append(args, tc.extra...)
			args = append(args, baseArgs[10:]...)
			got, err := sharedDirectAudioArgs(args, "/tmp/source.mp4", m)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if optionValue(got, "-c:a") != "aac" || optionValue(got, "-ar") != "48000" || optionValue(got, "-ac") != "2" || optionValue(got, "-b:a") != "160k" {
				t.Fatalf("expected AAC re-encode fallback, got %v", got)
			}
		})
	}

	// Stream copy validates the tail against container logical_end when the
	// final packet carries a shorter duration than a full 1024-sample frame.
	trimmed := &sharedAudioManifest{
		Version: 2, Codec: "aac", Profile: "LC", SampleRate: 48000, Channels: 2, FrameSamples: 1024,
		TimeBase: "1/48000", VideoOrigin: "0", InputOffset: "0", EffectiveStart: "0", LogicalEnd: "1/32",
		DecodedSamples: 2048, OutputSamples: 2048, ExpectedPackets: 3,
		PrimingSamples: 1024, DiscardPadding: 0, SourceSHA256: strings.Repeat("0", 64),
	}
	fh := "#format: frame checksums\n#tb 0: 1/90000\n#tb 1: 1/48000\n#media_type 1: audio\n#codec_id 1: aac\n#sample_rate 1: 48000\n" +
		"0,0,0,3000,10,00000001\n" +
		"1,-1024,-1024,1024,10,00000001\n" +
		"1,0,0,1024,10,00000001\n" +
		"1,1024,1024,512,10,00000001\n"
	if count, err := countSharedPacketsMode(strings.NewReader(fh), "30/1", trimmed, true); err != nil || count != 1 {
		t.Fatalf("copied audio with trimmed final duration failed: count=%d err=%v", count, err)
	}
	if _, err := countSharedPacketsMode(strings.NewReader(fh), "30/1", trimmed, false); err == nil {
		t.Fatal("expected re-encoded mode to still enforce full output_samples tail")
	}
}

func TestSharedNativeExecutableWithoutInterpreterOnPath(t *testing.T) {
	job, profile, args := sharedTestInputs(t)
	job.Probe.AudioCodec = ""
	helper := os.Getenv("OPENLIST_MESON8B_SHARED_HELPER")
	if err := os.Chmod(helper, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := mesonSharedArgs(job, profile, 0, 60, "ffmpeg", args); got != nil {
		t.Fatal("non-executable shared helper was selected")
	}
	marker := filepath.Join(t.TempDir(), "observed")
	t.Setenv("OBSERVED", marker)
	t.Setenv("PATH", t.TempDir())
	script := `#!/bin/sh
printf '%s\n%s\n' "$1" "$2" >"$OBSERVED"
exit 2
`
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(helper, 0o700); err != nil {
		t.Fatal(err)
	}
	previous := runProcess
	t.Cleanup(func() { runProcess = previous })
	calls := 0
	runProcess = func(context.Context, string, []string, io.Writer) error { calls++; return nil }
	if err := runLocalTranscode(context.Background(), job, profile, 0, 60, "ffmpeg", args, io.Discard); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(marker); err != nil || string(got) != job.SourceURL+"\n--stream-ts\n" || calls != 1 {
		t.Fatalf("direct helper invocation/fallback: %q calls=%d err=%v", got, calls, err)
	}
}
