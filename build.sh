#!/bin/sh
# Builds Crossdesk for this Mac and for Windows into ./dist.
set -eu
cd "$(dirname "$0")"
export PATH="$PATH:/opt/homebrew/bin:/usr/local/go/bin"
# Match both the Go object and the cgo link to LSMinimumSystemVersion.
export MACOSX_DEPLOYMENT_TARGET=12.0
macflags="-macos $MACOSX_DEPLOYMENT_TARGET"
version=${1:-dev}
flags="-s -w -X main.version=$version"
mkdir -p dist
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

host=$(go env GOHOSTARCH)
for arch in arm64 amd64; do
    echo "• macOS ($arch)"
    case "$arch" in
        arm64) cc="clang -arch arm64" ;;
        amd64) cc="clang -arch x86_64" ;;
    esac
    GOOS=darwin GOARCH=$arch CC="$cc" CGO_ENABLED=1 \
        go build -trimpath -ldflags "$flags $macflags" -o "$work/crossdesk" ./cmd/crossdesk
    out="$work/$arch"
    if [ "$arch" = "$host" ]; then
        out=dist
    fi
    packaging/macos/make-app.sh "$work/crossdesk" "$version" "$out"
    COPYFILE_DISABLE=1 tar -C "$out" -czf "dist/crossdesk-macos-$arch.tar.gz" Crossdesk.app
done

for arch in amd64 arm64; do
    echo "• Windows ($arch)"
    GOOS=windows GOARCH=$arch CGO_ENABLED=0 \
        go build -trimpath -ldflags "$flags" -o "dist/crossdesk-windows-$arch.exe" ./cmd/crossdesk
done

echo "• Diagnostic probe (macOS + Windows x64)"
GOOS=darwin GOARCH=arm64 CC="clang -arch arm64" CGO_ENABLED=1 \
    go build -trimpath -ldflags "-s -w $macflags" -o dist/crossdesk-probe-macos-arm64 ./cmd/probe
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 \
    go build -trimpath -ldflags "-s -w" -o dist/crossdesk-probe-windows-amd64.exe ./cmd/probe

cd dist
shasum -a 256 crossdesk-macos-arm64.tar.gz crossdesk-macos-amd64.tar.gz \
    crossdesk-windows-amd64.exe crossdesk-windows-arm64.exe \
    crossdesk-probe-macos-arm64 crossdesk-probe-windows-amd64.exe > checksums.txt
echo "Built Crossdesk $version in dist/"
