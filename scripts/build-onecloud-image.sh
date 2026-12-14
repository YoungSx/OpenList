#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 3 || ! $3 =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[a-zA-Z0-9.-]+)?$ ]]; then
    printf 'Usage: %s FRONTEND_CHECKOUT NEW_OUTPUT_DIRECTORY VERSION\n' "$0" >&2
    exit 2
fi

root=$(git -C "$(dirname "$0")/.." rev-parse --show-toplevel)
frontend=$(realpath "$1")
output=$(realpath -m "$2")
version=$3
image="openlist-onecloud:$version"
base=docker.io/openlistteam/openlist@sha256:a33e7616190fd95e575d9c3b5d3214027887b2a18886615eb9eebdd7830d75f8
platform=linux/arm/v7
backend_sha=$(git -C "$root" rev-parse HEAD)
frontend_sha=$(git -C "$frontend" rev-parse HEAD)
mkdir -- "$output"
work=$(mktemp -d)
base_container=
image_container=
cleanup() {
    if [[ -n $base_container ]]; then docker rm "$base_container" >/dev/null || true; fi
    if [[ -n $image_container ]]; then docker rm "$image_container" >/dev/null || true; fi
    rm -rf -- "$work"
}
trap cleanup EXIT

git -C "$root" archive --prefix=OpenList/ "$backend_sha" | gzip -n >"$output/backend-source.tar.gz"
git -C "$frontend" archive --prefix=OpenList-Frontend/ "$frontend_sha" | gzip -n >"$work/frontend-base.tar.gz"
tar -xzf "$output/backend-source.tar.gz" -C "$work"
tar -xzf "$work/frontend-base.tar.gz" -C "$work"

# Translations are generated inputs ignored by the frontend Git tree. Prepare
# the pinned source data before Vite evaluates its locale globs, then publish
# the exact prepared frontend sources so offline rebuilds keep every language.
python3 "$work/OpenList/scripts/prepare-onecloud-i18n.py" "$work/OpenList-Frontend"
(cd "$work/OpenList-Frontend" && node scripts/i18n.mjs)
python3 "$work/OpenList/scripts/test-onecloud-i18n.py" --frontend "$work/OpenList-Frontend" --source-only
tar --sort=name --mtime=@0 --owner=0 --group=0 --numeric-owner --mode=u=rwX,go=rX \
    -C "$work" -cf - OpenList-Frontend | gzip -n >"$output/frontend-source.tar.gz"
i18n_sha=$(python3 -c 'import json,sys; print(json.load(open(sys.argv[1]))["source_archive_sha256"])' \
    "$work/OpenList-Frontend/I18N_PROVENANCE.json")
i18n_locales=$(python3 -c 'import json,sys; print(",".join(json.load(open(sys.argv[1]))["locales"]))' \
    "$work/OpenList-Frontend/I18N_PROVENANCE.json")

(
    cd "$work/OpenList-Frontend"
    pnpm_version=$(pnpm --version)
    test "$pnpm_version" = "$(node -p 'require("./package.json").packageManager.split("@")[1]')"
    printf '%s\n' "$pnpm_version" >"$work/pnpm-version"
    pnpm install --frozen-lockfile
    pnpm build
    test -s dist/index.html
)
python3 "$work/OpenList/scripts/test-onecloud-i18n.py" --frontend "$work/OpenList-Frontend"
mkdir "$work/image"
(
    cd "$work/OpenList"
    rm -rf public/dist
    cp -a "$work/OpenList-Frontend/dist" public/dist
    export GOOS=linux GOARCH=arm GOARM=7 CGO_ENABLED=0
    flags="-s -w -X github.com/OpenListTeam/OpenList/v4/internal/conf.Version=$version"
    flags+=" -X github.com/OpenListTeam/OpenList/v4/internal/conf.GitCommit=$backend_sha"
    flags+=" -X github.com/OpenListTeam/OpenList/v4/internal/conf.WebVersion=$frontend_sha"
    go build -buildvcs=false -mod=readonly -trimpath -tags=jsoniter,netgo,osusergo \
        -ldflags "$flags" -o "$work/image/openlist" .
    go build -buildvcs=false -mod=readonly -trimpath -tags=jsoniter,netgo,osusergo \
        -ldflags '-s -w' -o "$output/openlist-worker-armv7" ./cmd/worker
    go env GOVERSION >"$work/go-version"
)
cp "$work/OpenList/LICENSE" "$output/backend-LICENSE"
cp "$work/OpenList-Frontend/LICENSE" "$output/frontend-LICENSE"
cp "$work/OpenList/scripts/meson8b-gst-stream.sh" "$work/image/meson8b-gst-stream"

docker pull --platform "$platform" "$base"
base_container=$(docker create --platform "$platform" "$base")
docker build --platform "$platform" --tag "$image" --provenance=false \
    --label "org.opencontainers.image.source=https://github.com/YoungSx/OpenList" \
    --label "org.opencontainers.image.revision=$backend_sha" \
    --label "org.opencontainers.image.version=$version" \
    --label "org.opencontainers.image.base.name=$base" \
    --label "org.openlist.frontend.revision=$frontend_sha" \
    --label "org.openlist.i18n.archive.sha256=$i18n_sha" \
    --label "org.openlist.i18n.locales=$i18n_locales" \
    -f - "$work/image" <<DOCKERFILE
FROM $base
USER root
RUN apk add --no-cache python3 \\
    && mkdir -p /var/cache/openlist-gstreamer \\
    && chown 1001:1001 /var/cache/openlist-gstreamer
COPY --chown=1001:1001 --chmod=755 openlist /opt/openlist/openlist
COPY --chmod=755 meson8b-gst-stream /usr/local/bin/openlist-meson8b-gst-stream
ENV OPENLIST_MESON8B_GST_LAUNCH=/usr/local/bin/openlist-meson8b-gst-stream
USER 1001:1001
DOCKERFILE

test "$(docker image inspect --format '{{.Os}}/{{.Architecture}}/{{.Variant}}' "$image")" = "$platform"
image_container=$(docker create --platform "$platform" "$image")
mkdir "$work/base" "$work/built"
for binary in ffmpeg ffprobe; do
    docker cp -L "$base_container:/usr/bin/$binary" "$work/base/$binary"
    docker cp -L "$image_container:/usr/bin/$binary" "$work/built/$binary"
    cmp "$work/base/$binary" "$work/built/$binary"
done
docker cp -L "$image_container:/opt/openlist/openlist" "$work/built/openlist"
cmp "$work/image/openlist" "$work/built/openlist"
docker cp -L "$image_container:/usr/bin/python3" "$work/built/python3"
docker cp -L "$image_container:/usr/local/bin/openlist-meson8b-gst-stream" "$work/built/meson8b-gst-stream"
cmp "$work/image/meson8b-gst-stream" "$work/built/meson8b-gst-stream"
(cd "$work/built" && sha256sum ffmpeg ffprobe openlist python3 meson8b-gst-stream) >"$output/runtime-binaries.sha256"
docker save "$image" | gzip -n -1 >"$output/openlist-onecloud-armv7.tar.gz"

{
    printf 'image=%s\nbase=%s\nplatform=%s\n' "$image" "$base" "$platform"
    printf 'image_id=%s\n' "$(docker image inspect --format '{{.Id}}' "$image")"
    printf 'backend=%s\nfrontend=%s\n' "$backend_sha" "$frontend_sha"
    printf 'i18n_archive_sha256=%s\ni18n_locales=%s\n' "$i18n_sha" "$i18n_locales"
    printf 'go=%s\nnode=%s\npnpm=%s\n' "$(cat "$work/go-version")" "$(node --version)" "$(cat "$work/pnpm-version")"
} >"$output/PROVENANCE"
(
    cd "$output"
    sha256sum PROVENANCE backend-LICENSE frontend-LICENSE backend-source.tar.gz frontend-source.tar.gz \
        openlist-onecloud-armv7.tar.gz openlist-worker-armv7 runtime-binaries.sha256 >SHA256SUMS
    sha256sum -c SHA256SUMS
)
