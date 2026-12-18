#!/bin/sh
# Wrap a compiled Crossdesk binary in a background app for Launch Services.
set -eu
if [ "$#" -ne 3 ] || [ ! -f "$1" ] || [ -z "$3" ]; then
    echo "Usage: $0 <path-to-crossdesk-binary> <version> <out-dir>" >&2
    exit 1
fi
binary=$1
version=$2
app="$3/Crossdesk.app"
identifier=io.github.raiz44.crossdesk
case "$version" in
    ''|*[!a-zA-Z0-9.+_-]*) echo "Invalid version: $version" >&2; exit 1 ;;
esac

rm -rf "$app"
mkdir -p "$app/Contents/MacOS"
cp "$binary" "$app/Contents/MacOS/crossdesk"
chmod 755 "$app/Contents/MacOS/crossdesk"
cat > "$app/Contents/Info.plist" <<PLIST
<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
    <key>CFBundleIdentifier</key><string>$identifier</string>
    <key>CFBundleName</key><string>Crossdesk</string>
    <key>CFBundleDisplayName</key><string>Crossdesk</string>
    <key>CFBundleExecutable</key><string>crossdesk</string>
    <key>CFBundlePackageType</key><string>APPL</string>
    <key>CFBundleShortVersionString</key><string>$version</string>
    <key>CFBundleVersion</key><string>$version</string>
    <key>LSMinimumSystemVersion</key><string>12.0</string>
    <key>LSUIElement</key><true/>
</dict>
</plist>
PLIST
codesign --force --deep -s - --identifier "$identifier" "$app"
codesign --verify --deep --strict "$app"
