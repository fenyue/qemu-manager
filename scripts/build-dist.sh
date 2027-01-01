#!/usr/bin/env bash
# Build portable release directories for macOS/Linux/Windows on arm64/amd64.
# QEMU itself is not committed; run `qemu-manager install-qemu` after unpacking,
# or set BUNDLE_HOST_QEMU=1 to include the host's Homebrew QEMU for the host target.
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DIST="$ROOT/dist"
VERSION="${VERSION:-$(git -C "$ROOT" describe --tags --always --dirty 2>/dev/null || echo dev)}"
COMMIT="${COMMIT:-$(git -C "$ROOT" rev-parse --short HEAD 2>/dev/null || echo dev)}"
DATE="${DATE:-$(date -u +%Y-%m-%dT%H:%M:%SZ)}"
LDFLAGS="-s -w -X main.version=$VERSION -X main.commit=$COMMIT -X main.buildDate=$DATE"

rm -rf "$DIST"
mkdir -p "$DIST"

targets=(
  "darwin arm64"
  "darwin amd64"
  "linux arm64"
  "linux amd64"
  "windows arm64"
  "windows amd64"
)

for target in "${targets[@]}"; do
    read -r goos goarch <<<"$target"
    name="qemu-manager-$goos-$goarch"
    stage="$DIST/$name"
    mkdir -p "$stage"
    bin="qemu-manager"
    if [[ "$goos" == "windows" ]]; then bin="qemu-manager.exe"; fi

    echo "==> $goos/$goarch"
    (cd "$ROOT" && CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch" \
        go build -trimpath -ldflags "$LDFLAGS" -o "$stage/$bin" ./cmd/qemu-manager)

    cp "$ROOT/config.example.json" "$stage/config.example.json"
    cp "$ROOT/config.example.json" "$stage/config.json"
    if [[ "$goos" == "windows" ]]; then
        cp "$ROOT/start.cmd" "$stage/start.cmd"
    else
        cp "$ROOT/start.sh" "$stage/start.sh"
        chmod +x "$stage/start.sh"
    fi
    cp "$ROOT/README.md" "$stage/README.md"
    if [[ "$goos" != "windows" ]]; then
        cp "$ROOT/部署说明.txt" "$stage/部署说明.txt"
    fi
    if [[ "$goos" == "darwin" && -f "$ROOT/scripts/enable-bridged-network.sh" ]]; then
        cp "$ROOT/scripts/enable-bridged-network.sh" "$stage/enable-bridged-network.sh"
        chmod +x "$stage/enable-bridged-network.sh"
    fi
    if [[ -d "$ROOT/drivers" ]]; then
        cp -R "$ROOT/drivers" "$stage/drivers"
        rm -f "$stage/drivers/.gitignore" "$stage/drivers/.DS_Store"
    fi
    if [[ -d "$ROOT/licenses" ]]; then
        cp -R "$ROOT/licenses" "$stage/licenses"
    fi

    # The host target may carry a fully relocatable QEMU prefix. On macOS use
    # the pinned --auto build: copying the developer's Homebrew QEMU can ship
    # 11.x, whose HVF guard crash this release exists to avoid.
    if [[ "${BUNDLE_HOST_QEMU:-0}" == "1" && "$goos" == "$(go env GOOS)" && "$goarch" == "$(go env GOARCH)" ]]; then
        if [[ "$goos" == "darwin" ]]; then
            "$stage/$bin" install-qemu --auto --dest "$stage/qemu" || {
                echo "警告：install-qemu --auto 失败，$name 不含 QEMU" >&2
            }
        else
            "$stage/$bin" install-qemu --dest "$stage/qemu" || {
                echo "警告：install-qemu 失败，$name 不含 QEMU" >&2
            }
        fi
    fi

    go run "$ROOT/scripts/zipdir.go" "$stage" "$DIST/$name.zip"
    echo "    $DIST/$name.zip"
done

echo
echo "完成。产物在 $DIST"
