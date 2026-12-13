#!/bin/sh
# The SDK supplies its own glibc loader and libraries; the image uses musl.
set -eu
sdk=/opt/meson8b-gst-sdk
export GST_PLUGIN_SYSTEM_PATH=
export GST_PLUGIN_SYSTEM_PATH_1_0=
export GST_PLUGIN_PATH="$sdk/plugins"
export GST_PLUGIN_PATH_1_0="$sdk/plugins"
export GST_REGISTRY=/var/cache/openlist-gstreamer/registry.bin
export GST_REGISTRY_1_0="$GST_REGISTRY"
export GST_REGISTRY_FORK=no
exec "$sdk/ld-linux-armhf.so.3" --library-path "$sdk/lib" "$sdk/bin/meson8b-gst-stream" "$@"
