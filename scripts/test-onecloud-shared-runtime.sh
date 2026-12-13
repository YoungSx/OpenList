#!/usr/bin/env bash
# Check the Alpine/Python and isolated glibc SDK runtime without codec hardware.
set -euo pipefail
if [[ $# != 3 ]]; then
    printf 'Usage: %s IMAGE DRIVER_SCRIPTS SDK_BUNDLE\n' "$0" >&2
    exit 2
fi
image=$1
producer=$(realpath "$2")
sdk=$(realpath "$3")
test -s "$producer/shared-transcode.py"
test -s "$producer/cma-budget.py"
(cd "$sdk" && sha256sum -c SHA256SUMS >/dev/null)
docker run --rm --pull=never --platform linux/arm/v7 --read-only \
    --user 1001:1001 --cap-drop ALL --security-opt no-new-privileges \
    --tmpfs /var/cache/openlist-gstreamer:uid=1001,gid=1001,mode=700 \
    --mount "type=bind,src=$producer,dst=/opt/meson8b-vcodec/current/scripts,readonly" \
    --mount "type=bind,src=$sdk,dst=/opt/meson8b-gst-sdk,readonly" \
    --entrypoint /bin/sh "$image" -eu -c '
        python3 /opt/meson8b-vcodec/current/scripts/shared-transcode.py --help >/dev/null
        python3 - <<PY
import runpy
producer = runpy.run_path("/opt/meson8b-vcodec/current/scripts/shared-transcode.py")
producer["validate_stream_launcher"]("openlist-meson8b-gst-stream")
PY
        export GST_PLUGIN_SYSTEM_PATH= GST_PLUGIN_SYSTEM_PATH_1_0=
        export GST_PLUGIN_PATH=/opt/meson8b-gst-sdk/plugins
        export GST_PLUGIN_PATH_1_0=$GST_PLUGIN_PATH
        export GST_REGISTRY=/var/cache/openlist-gstreamer/registry.bin
        export GST_REGISTRY_1_0=$GST_REGISTRY GST_REGISTRY_FORK=no
        for plugin in qtdemux h264parse h265parse mpegtsmux video4linux2; do
            /opt/meson8b-gst-sdk/ld-linux-armhf.so.3 \
                --library-path /opt/meson8b-gst-sdk/lib \
                /opt/meson8b-gst-sdk/bin/gst-inspect-1.0 "$plugin" >/dev/null
        done
        python3 --version
        ffmpeg -version | head -1
        printf "Read-only shared runtime passed; no codec hardware was exercised.\n"
    '
