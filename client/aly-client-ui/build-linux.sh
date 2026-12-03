#!/usr/bin/env bash
# Build Linux updater (aly-client) + MyGo native UI (aly-client-linuxui) for
# amd64/arm64 INSIDE the golang:1.27.4-bookworm container (--rm, use-once).
#
# Requirements: WSL/WSL2 docker available (or any Linux host with docker);
# image present (override with ALY_GO_IMAGE); host module cache so the build
# can run offline. Container toolchain is pinned via GOTOOLCHAIN=local.
#
# Outputs: dist/linux-<arch>/aly-client + dist/linux-<arch>/aly-client-ui
# (artifact names and layout unchanged).
set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ALY_CLIENT_ROOT="$SCRIPT_DIR/../aly-client"
UI_ROOT="$SCRIPT_DIR/aly-client-linuxui"
DIST="$SCRIPT_DIR/dist"
IMAGE="${ALY_GO_IMAGE:-golang:1.27.4-bookworm}"

# Windows CRLF safety: rewrite self to LF in a temp copy if needed, then run
# that copy (bash chokes on \r in shebang/lines). The repo file stays as-is.
# The copy cleans itself up via a trap set inside the re-exec'd process.
if grep -q $'\r' "$0" 2>/dev/null; then
  TMP_SELF="$(mktemp)"
  tr -d '\r' < "$0" > "$TMP_SELF"
  chmod +x "$TMP_SELF"
  exec bash -c "trap 'rm -f \"$TMP_SELF\"' EXIT; source '$TMP_SELF' --self-run" -- "$@"
fi

# Host module cache: needed offline (GOPROXY=off). Order: $ALY_GOMODCACHE,
# $GOMODCACHE, $HOME/go/pkg/mod. On WSL point ALY_GOMODCACHE at the Windows
# cache, e.g. ALY_GOMODCACHE=/mnt/c/Users/<user>/go/pkg/mod.
HOST_GOMODCACHE="${ALY_GOMODCACHE:-${GOMODCACHE:-$HOME/go/pkg/mod}}"
if [ ! -d "$HOST_GOMODCACHE" ]; then
  echo "host module cache not found: $HOST_GOMODCACHE (run 'go mod download' once, or set ALY_GOMODCACHE)" >&2
  exit 1
fi

# Sanity: docker available and image present.
docker version --format '{{.Server.Version}}' >/dev/null
if ! docker image inspect "$IMAGE" --format '{{.Id}}' >/dev/null 2>&1; then
  echo "image not found: $IMAGE (docker pull $IMAGE)" >&2
  exit 1
fi

mkdir -p "$DIST"

# Shared container env: offline build, caches inside the container, toolchain
# pinned to the image's own Go (go.mod files declare go 1.27.4).
ENV_ARGS=(
  -e HOME=/tmp -e GOCACHE=/tmp/gocache -e GOTOOLCHAIN=local
  -e GOPROXY=off -e CGO_ENABLED=0 -e GOPATH=/go
)

# 1) Linux updater (aly-client, no extension) — GOPATH mode, GO111MODULE=off.
#    The aly-client tree is copied into a temp GOPATH because the module-less
#    build needs the classic src/aly/client layout (XP-track source shared).
tmp_gp="$(mktemp -d)"
tmp_out="$(mktemp -d)"
trap 'rm -rf "$tmp_gp" "$tmp_out"' EXIT
mkdir -p "$tmp_gp/src/aly/client"
cp -a "$ALY_CLIENT_ROOT" "$tmp_gp/src/aly/client/aly-client"

for arch in amd64 arm64; do
  mkdir -p "$DIST/linux-$arch"
  docker run --rm --network none \
    "${ENV_ARGS[@]}" \
    -e GO111MODULE=off -e GOPATH=/gp -e GOOS=linux -e GOARCH="$arch" \
    -w /gp/src/aly/client \
    -v "$tmp_gp:/gp:ro" \
    -v "$HOST_GOMODCACHE:/go/pkg/mod" \
    -v "$tmp_out:/out" \
    "$IMAGE" \
    go build -trimpath -o /out/aly-client aly/client/aly-client
  # Container wrote as root; fix ownership of the single artifact before copy.
  # chown is a no-op on drvfs mounts and may fail there — keep it best-effort.
  docker run --rm -v "$tmp_out:/d" -v "$DIST:/dist" "$IMAGE" \
    sh -c "cp /d/aly-client /dist/linux-$arch/aly-client && chmod 0755 /dist/linux-$arch/aly-client && (chown $(id -u):$(id -g) /dist/linux-$arch/aly-client || true)"
done

# 2) MyGo native UI — vet + test, then go tool mygo build (module build).
#    All containers mount the source tree READ-ONLY (repo must stay untouched):
#    mygo emits packaging resources next to the executable inside its -o
#    staging (/out), never into /src.
#    The module cache mount must be READ-WRITE: `go tool` compiles the mygo
#    tool binary itself on first use — the tool runs on the container's native
#    arch, so GOARCH must stay unset here (mygo's -platform switches the
#    target arch internally; setting GOARCH=arm64 makes the tool itself an
#    arm64 binary that cannot exec on the amd64 container).
docker run --rm --network none \
  "${ENV_ARGS[@]}" \
  -w /src \
  -v "$UI_ROOT:/src:ro" \
  -v "$HOST_GOMODCACHE:/go/pkg/mod" \
  "$IMAGE" \
  sh -c 'go vet ./... && go test ./... -count=1'
mygo_out="$(mktemp -d)"
docker run --rm --network none \
  "${ENV_ARGS[@]}" \
  -w /src \
  -v "$UI_ROOT:/src:ro" \
  -v "$HOST_GOMODCACHE:/go/pkg/mod" \
  -v "$mygo_out:/out" \
  "$IMAGE" \
  go tool mygo build -platform linux/amd64,linux/arm64 -o /out

# mygo writes linux-<arch>/ under the -o dir (binary + deb/tar.gz packaging);
# copy the binary to dist and fix ownership (container runs as root).
for arch in amd64 arm64; do
  src="$mygo_out/linux-$arch/aly-client-ui"
  [ -f "$src" ] || { echo "missing $src" >&2; exit 1; }
  out="$DIST/linux-$arch"
  mkdir -p "$out"
  docker run --rm -v "$mygo_out:/d" -v "$DIST:/dist" "$IMAGE" \
    sh -c "cp /d/linux-$arch/aly-client-ui /dist/linux-$arch/aly-client-ui && chmod 0755 /dist/linux-$arch/aly-client-ui && (chown -R $(id -u):$(id -g) /dist/linux-$arch || true)"
done
# Clean the staging dir contents (the mount point itself cannot be removed).
docker run --rm -v "$mygo_out:/d" "$IMAGE" sh -c 'rm -rf /d/* /d/.[!.]* 2>/dev/null || true'
rm -rf "$mygo_out"

echo "Built:"
find "$DIST" -maxdepth 3 -type f -print
