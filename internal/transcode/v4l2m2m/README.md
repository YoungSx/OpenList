# Stateful V4L2 transcoding / V4L2 转码

Use official unmodified FFmpeg. This fork selects standard `*_v4l2m2m` codecs;
`v4l2m2m` is an OpenList setting, not a value for FFmpeg's `-hwaccel` option.
It is tested on OneCloud S805 but contains no board-specific register logic.

## Quick start / 快速开始

1. Install a working stateful V4L2 driver on the host. Confirm the relevant
   FFmpeg decoder/encoder wrappers with `ffmpeg -decoders` and `-encoders`.
2. In Docker, map the actual codec nodes, for example
   `--device /dev/video0 --device /dev/video1`, and give the process access.
   Mapping grants access even when the application already supports V4L2.
3. Select `v4l2m2m` under hardware acceleration, or use `-hwaccel v4l2m2m` in
   the standalone worker. Default remains `none`.
4. Start with `transcode_rate_policy=warn` and peak/buffer fields blank.
   Device discovery and codec presence alone do not prove stream compatibility.

宿主先有可用驱动，容器映射实际设备，再选择V4L2。以官方FFmpeg为目标，
不依赖私有扩展；默认平均码率告警不限制网络带宽。

## Selection and scheduling

Discovery intersects stateful M2M compressed OUTPUT/CAPTURE formats with the
configured executable's decoder/encoder lists. Hardware encoding requires NV12
input; size limits use ENUM_FRAMESIZES or encoder TRY_FMT. Unknown source pixel
formats and 10-bit/4:2:2 input use software decoding; a suitable scaled output
may still use hardware encoding. Absent/unsupported devices select existing
software codecs. A running FFmpeg/device failure is reported; partially written
chunks are not silently retried with software. Stateless request API is absent.

Device cache identity includes inode; FFmpeg detection refreshes after executable
replacement. One hardware process runs per local manager or standalone worker,
including unknown-duration/whole-file paths. Seek cancels and waits for the old
process before the next begins; prefetch follows current-chunk completion.
Separate managers/workers must not share an exclusive hardware engine.

Detected Meson decoder/encoder drivers now carry standard FFmpeg queue options:
decoder CAPTURE24/OUTPUT2 before `-i`, encoder OUTPUT4 afterwards. Other drivers
retain defaults. The small decoder input queue bounds compressed-buffer CMA;
the spare capture frames avoid the previously observed upstream drain boundary.
This changes neither FFmpeg nor its software `scale` filter. Three bounded
60-frame H.264/AAC/HLS commands passed independent content/timeline checks.
Hardware encoders also use standard `-max_interleave_delta 1`: encoded packets
can retain V4L2 capture buffers while the muxer waits for another stream. The
default10-second interleave budget stalled a full HEVC run at188 decoded/183
encoded frames; a fixed12-second comparison with the explicit flush limit
completed360 output frames and passed host Y/U/V and audio/video checks.
A 60-second command completed1800/1800 in73.657s; independent host decoding,
all-frame Y/U/V quality and the AAC/HLS timeline passed. The minimum Y/U/V PSNR
was35.11/43.01/36.92dB, but speed was0.815x and1.3x is unmet. The requested4Mbps
video target saturated; actual muxed bitrate was11.05Mbps. This is bounded H.264
acceptance, not full codec/stability parity or a general waveform-quality result.
These working-tree changes have not replaced the production application image.

The final queue/interleave arguments were also checked with fixed60-second
H.264 and HEVC inputs, each1080p30 with stereo48kHz AAC. Both produced1800 frames
and30 HLS segments, passed independent host per-frame Y/U/V above30dB, continuous
audio/video timing and the fixed997Hz audio fixture. Total container wall time
was79.631/73.753s, so neither reached1.3x. These are bounded command checks, not
browser lifecycle or sustained stability acceptance. FFmpeg remains unmodified.

## HLS and rate policy

Local and standalone workers share arguments and source/profile types. They keep
rational source rates as CFR (valid range1–240; absent rates are resolved by FFmpeg), align GOP/keyframes
to segments, use actual playlist durations and preserve sought timestamps.
Audio `copy` becomes AAC; subtitle/data streams are excluded. Hardware encoders
receive NV12 without software preset/High-profile options. The master omits
CODECS rather than guessing a hardware profile.

| Setting | V4L2 behavior |
| --- | --- |
| `transcode_rate_policy=warn` | Default: send target `-b:v`; report measured average overshoot and continue playback. |
| `transcode_rate_policy=downscale` | With peak/buffer blank, probe output and keep one chosen size for the job. |
| `transcode_rate_policy=fail` | Reject: checked official wrappers do not forward native peak/CPB controls. |
| `transcode_peak_bitrate` / `transcode_buffer_size` | Explicit values are rejected on V4L2; other native backends keep maxrate/bufsize behavior. Units are bps / bits. |

The checked official wrappers forward target bitrate, QP, GOP and frame period;
no private capability probe runs. They do not forward peak/CPB controls.
Direct V4L2 clients can still use a driver's standard controls.

Downscale probes up to six media seconds within a shared90-second wall-time
budget. It preserves aspect ratio, never upscales, and tries requested geometry
then smaller widths1280/854/640/426/320. Complete HLS output must average within
125% of target video+audio, allowing mux overhead. Probe files are cleaned and
the selected geometry survives chunking/reactivation. Future scenes may exceed
that rate: this is measured average selection, not a CPB or network cap.

Master bandwidth uses the greater of requested audio+video and highest measured
segment rate; average bandwidth uses total bytes/media duration, including mux
overhead. Responses cache for two seconds. After three segments, local average
overshoot above125% produces an admin warning and one log message.
The sibling read-token `status` endpoint reports preparation/profile/warnings and
redacted errors without source URLs or worker secrets. The player waits through
bounded preparation and disposes replaced HLS instances.

## Output resolution limit / 输出分辨率上限

`transcode_output_resolution` caps the displayed width, including FFmpeg's
90°/270° autorotation. Smaller sources are not enlarged; wider sources scale
proportionally, with even output dimensions. The height in the preset label
is not a separate bound, so portrait video may remain taller than it.
`source` preserves the previous unscaled behavior.

Playback starts from storage size and extension settings without running
ffprobe. Codec/bitrate filters need optional source metadata and do not block
unprobed playback. FFmpeg resolves unknown geometry in the scale filter while
transcoding; the playlist grows until completion when duration is unknown.
Known metadata still uses the existing geometry and capability checks.

Explicit V4L2 hardware encoding remains selected when the device declares the
output codec, with real geometry negotiated by FFmpeg and the device. Unknown
source codec/pixel format retains the existing software decoding fallback.
Rate-policy output trials, budgets and candidate order are preserved, and can
resolve unknown geometry without a separate source probe. Thumbnail hardware
acceleration and scaling remain independent of the output resolution setting.

中文：转码入口不再运行 ffprobe，按文件大小、后缀和输出设置直接开始转码。
源编码、码率未知时不阻止任务；分辨率上限由 FFmpeg 在转码时计算，不放大小源，
保持宽度上限和偶数尺寸。未知时长使用逐步增长的播放列表，结束后变为完整列表。
V4L2 硬件编码按设备支持的编码选择，实际尺寸由 FFmpeg 与设备协商；源编码与
像素格式未知时保留软解回退。码率策略的预算、候选顺序与输出验证保持原规则，
无需额外探源；缩略图硬件加速与缩放不受影响。

## Current image and limits

The recorded production image is
`youngsx/openlist-onecloud:v4.2.10-official-ffmpeg-a845b34-clean`:
backend code`6c77764f`, frontend`a845b34`, original base FFmpeg8.1.3 unchanged.
Latest branch heads may include later documentation. The OneCloud driver is
`5fedae9`; driver source/build/rollback live in a separate repository.

Bounded actual browser playback, forward/backward seeks and cancellation pass;
buffering occurs. Neither realtime1080p nor long-running production stability
is guaranteed. Legacy codec tails/content and the driver's second LAN outage
remain open. [Dated evidence](evidence/README.md) preserves exact versions,
including retired experiments which are not compatibility instructions.

中文：自动发现、单任务调度、分数帧率、跳转时间线和实测HLS带宽已实现；
`downscale`只按短探测平均码率选尺寸，不能保证未来峰值。最新干净镜像通过
有界浏览器播放/跳转/取消，仍有缓冲；驱动实机与应用测试分别记录。

## Rebuild after cloning

The image build prepares all 23 frontend languages from the checked-in official
v4.2.9 translation source asset, with English and Simplified Chinese overrides
for this fork's transcoding and thumbnail controls. It validates the asset hash,
generates every dictionary entry, and checks modern and legacy language maps.
The frontend source archive includes these prepared dictionaries and
`I18N_PROVENANCE.json`, so rebuilding it keeps the same language inputs. The
packaged browser check switches English to Simplified Chinese and back, checks
translated settings, and verifies that the choice survives a page reload.
See the [translation input record](../../../config/onecloud-i18n/README.md).

中文：镜像构建包含 23 种语言，并补齐转码和缩略图选项的中英文文案。
固定语言包随源码保存、校验后生成字典入口；源码包包含实际使用的全部语言。
打包后的浏览器验收检查中英文切换、刷新后的语言保持和中文设置文案。

The [OneCloud ARMv7 image workflow](../../../.github/workflows/onecloud-image.yml)
pins the frontend commit and Node version, uses the Go toolchain from
`go.mod` and the pnpm version from the frontend manifest. It builds a
fresh frontend from the lockfile and embeds it in the statically linked
backend. It checks that the image contains that backend and that both
FFmpeg executables are byte-identical to those in the pinned official base.
The workflow starts the packaged image with a disposable library. It checks
segment timestamps, short-tail playback, seeks, cancellation and reopening.
Chromium exercises the embedded player, including replacement during playback.

Ordinary branch builds attach the image, worker, source archives, licenses,
provenance and checksums to the workflow run. A `onecloud-v*` tag publishes
the verified assets as a versioned GitHub Release. To load the image,
download the release assets, run `sha256sum -c SHA256SUMS`, then run
`docker load --input openlist-onecloud-armv7.tar.gz`. `PROVENANCE` records
the image ID and the exact backend and frontend commits.

For a local image build, place the two checkouts at those commits, install
the versions from the workflow and run this from the backend checkout.

```sh
mkdir -p build
bash scripts/build-onecloud-image.sh ../OpenList-Frontend build/onecloud-release v4.2.10-onecloud.1
python3 scripts/test-onecloud-playback.py openlist-onecloud:v4.2.10-onecloud.1
```

### Building just the binaries

Use Go from `go.mod` and the matching frontend branch, rather than the upstream
frontend release selected by default in `build.sh`. In a fresh backend checkout:

```sh
# Build the companion frontend first: pnpm install --frozen-lockfile && pnpm build
# Use an empty public/dist; stale assets must not survive frontend replacement.
find public/dist -mindepth 1 ! -name README.md -delete
cp -a /path/to/OpenList-Frontend/dist/. public/dist/
mkdir -p build/local
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath \
  -tags=jsoniter,netgo,osusergo -o build/local/openlist .
CGO_ENABLED=0 GOOS=linux GOARCH=arm GOARM=7 go build -trimpath \
  -tags=jsoniter,netgo,osusergo -o build/local/worker ./cmd/worker
```

The image includes the isolated SDK launcher. The driver package supplies
the static Rust producer, so the shared runtime needs no Python interpreter. It copies the embedded-frontend backend into
`/opt/openlist/openlist` of official base
`docker.io/openlistteam/openlist@sha256:a33e7616190fd95e575d9c3b5d3214027887b2a18886615eb9eebdd7830d75f8`
with owner1001:1001 and mode755. It does not replace FFmpeg/ffprobe, and the
build compares both binaries with the original base. The SDK is an optional
read-only mount; the image remains usable with ordinary FFmpeg without it.
Set provenance/version labels for the actual new source; do not reuse an old
acceptance tag. An existing image archive is the exact-rollback artifact,
not a promise of bit-identical output from a new toolchain.

## Optional Meson8b shared stream

Shared input is enabled by default for complete local MP4 H.264/HEVC files
with optional AAC, constant frame rate and a supported profile. The driver
producer admits the whole stream before opening the consumer; the consumer is
the image's unmodified FFmpeg, which copies video into the existing audio/HLS
pipeline. Set `OPENLIST_MESON8B_SHARED=false` to disable this path. Seeking,
partial chunks and unsupported input retain ordinary FFmpeg; the Meson decoder
is excluded from that fallback while shared CAPTURE is active or unreadable.
The producer also declines display transforms and low-rate SW_MIX before READY.
For admitted complete files, producer EOS bounds both HLS and packet verification;
the shared consumer removes the ordinary chunk's output-duration limit so it
cannot truncate HLS while the verification output still counts the final frame.

Use a matching, validated driver installation and the separately built
`meson8b-gst-stream` protocol 3 SDK. The SDK provides its own glibc loader and
complete library closure, so it runs as a separate process in this musl image.
The image launcher reads SDK plugins from `/opt/meson8b-gst-sdk` and writes only
its registry to `/var/cache/openlist-gstreamer`. Keep SDK/helper mounts read-only;
do not use a bundle launcher that writes its registry into the SDK directory.

Mount the runtime package’s `scripts/` directory with execute permission.
OpenList runs `shared-transcode` directly. A custom
`OPENLIST_MESON8B_SHARED_HELPER` must support both `--stream-ts` and
`--sha256-stdin`. OpenList passes the already-open file on standard input
for the independent audio identity checks. Upgrade the backend and mounted
helper together. An absent or non-executable helper leaves ordinary FFmpeg available.

Select the actual nodes by their `/sys/class/video4linux/*/name` values:
`meson-video-decoder` and `meson-video-encoder`. GE2D may move the encoder from
`video1` to `video2`; the following paths are placeholders for discovered nodes.
The process needs the nodes' numeric groups and readable Docker-default sysfs,
including codec names and `/sys/module/meson_vdec/parameters`. No privileged
mode or host root bind is required.

```sh
DECODER=/dev/video0
ENCODER=/dev/video2
DRIVER_SCRIPTS=/path/to/validated-driver/scripts
GST_SDK=/path/to/validated-gstreamer-sdk
OPENLIST_DATA=/path/to/openlist-data
LIBRARY=/path/to/media
IMAGE=openlist-onecloud:v0.0.0-ci.example

# Run this host-only check before mapping any codec devices.
bash scripts/test-onecloud-shared-runtime.sh "$IMAGE" "$DRIVER_SCRIPTS" "$GST_SDK"

docker run --name openlist -p 5244:5244 \
  --user 1001:1001 \
  --cap-drop ALL --security-opt no-new-privileges \
  --device "$DECODER:$DECODER:rwm" --device "$ENCODER:$ENCODER:rwm" \
  --group-add "$(stat -c %g "$DECODER")" --group-add "$(stat -c %g "$ENCODER")" \
  --mount "type=bind,src=$DRIVER_SCRIPTS,dst=/opt/meson8b-vcodec/current/scripts,readonly" \
  --mount "type=bind,src=$GST_SDK,dst=/opt/meson8b-gst-sdk,readonly" \
  --mount "type=bind,src=$OPENLIST_DATA,dst=/opt/openlist/data" \
  --mount "type=bind,src=$LIBRARY,dst=/media,readonly" \
  "$IMAGE"
```

The writable data directory must belong to uid1001. Only one manager/worker
may own these codec engines. Host runtime checks prove Python imports, the
protocol2 contract and plugin loading through the isolated loader. They do
not prove hardware content, throughput, CMA margin, API/player integration or
production stability. The shared image has not passed WanOS deployment
acceptance; the full 1800-frame/1.3x benchmark remains outstanding.
