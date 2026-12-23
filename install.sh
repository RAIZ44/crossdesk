#!/bin/bash
# Run from Terminal, including when the script itself arrives on stdin.
set -euo pipefail
umask 077

label=io.github.raiz44.crossdesk
app="$HOME/Applications/Crossdesk.app"
bin="$app/Contents/MacOS/crossdesk"
config="$HOME/Library/Application Support/Crossdesk"
agent="$HOME/Library/LaunchAgents/$label.plist"
log="$HOME/Library/Logs/Crossdesk.log"

fail() {
    echo "Crossdesk: $*" >&2
    exit 1
}

stop_crossdesk() {
    local pid command
    launchctl bootout "gui/$UID/$label" 2>/dev/null || true
    # open -W and the app are separate processes. Stop only this installation.
    for pid in $(pgrep -u "$UID" -x crossdesk || true); do
        command=$(ps -ww -p "$pid" -o command= || true)
        if [[ "$command" == "$bin" || "$command" == "$bin "* ]]; then
            kill "$pid" 2>/dev/null || continue
            for _ in {1..50}; do
                kill -0 "$pid" 2>/dev/null || break
                sleep 0.1
            done
            if kill -0 "$pid" 2>/dev/null; then
                fail "Quit Crossdesk and try again."
            fi
        fi
    done
}

uninstall() {
    local answer
    stop_crossdesk
    rm -f "$agent" "$log"
    rm -rf "$app"
    if [[ -e "$config/key" || -e "$config/side" || -e "$config/layout.json" ]]; then
        read -r -p "Delete the pairing key and screen position too? [y/N] " answer </dev/tty
        case "$answer" in
            [Yy]|[Yy][Ee][Ss])
                rm -f "$config/key" "$config/side" "$config/layout.json" "$config/screens.json"
                rmdir "$config" 2>/dev/null || true
                ;;
        esac
    fi
    echo "Crossdesk uninstalled."
}

download() {
    local arch asset expected actual
    case "$(uname -m)" in
        arm64) arch=arm64 ;;
        x86_64) arch=amd64 ;;
        *) fail "This Mac's processor is not supported." ;;
    esac
    asset="crossdesk-macos-$arch.tar.gz"
    local base=https://github.com/RAIZ44/crossdesk/releases
    if [[ -n "${CROSSDESK_VERSION:-}" ]]; then
        base="$base/download/$CROSSDESK_VERSION"
    else
        base="$base/latest/download"
    fi

    echo "Downloading Crossdesk for macOS ($arch)..."
    curl -fsSL "$base/$asset" -o "$work/$asset" || fail "Could not download $asset."
    curl -fsSL "$base/checksums.txt" -o "$work/checksums.txt" || fail "Could not download checksums.txt."
    expected=$(awk -v name="$asset" '$2 == name { print $1 }' "$work/checksums.txt")
    actual=$(shasum -a 256 "$work/$asset" | awk '{ print $1 }')
    [[ -n "$expected" && "$expected" == "$actual" ]] || fail "SHA-256 check failed. Nothing was installed."
    tar -xzf "$work/$asset" -C "$work" Crossdesk.app
    [[ -x "$work/Crossdesk.app/Contents/MacOS/crossdesk" ]] || fail "The app is missing from the download."
    codesign --verify --deep --strict "$work/Crossdesk.app"
    xattr -dr com.apple.quarantine "$work/Crossdesk.app"
}

configure() {
    local answer=n side
    if [[ -s "$config/key" ]]; then
        read -r -p "Keep the existing pairing key? [Y/n] " answer </dev/tty
    fi
    case "$answer" in
        [Nn]|[Nn][Oo]) "$bin" --pair </dev/tty ;;
    esac

    echo "Where is the OTHER computer's screen relative to this Mac?"
    echo "  1) Right   2) Left   3) Above   4) Below"
    echo "  5) Don't know. Set it on the other computer."
    while true; do
        read -r -p "Choose 1-5: " answer </dev/tty
        case "$answer" in
            1) side=right ;;
            2) side=left ;;
            3) side=top ;;
            4) side=bottom ;;
            5) side=none ;;
            *) continue ;;
        esac
        "$bin" --save-side "$side"
        break
    done
}

start_crossdesk() {
    mkdir -p "$HOME/Library/LaunchAgents" "$HOME/Library/Logs"
    local plist="$work/$label.plist"
    plutil -create xml1 "$plist"
    plutil -insert Label -string "$label" "$plist"
    plutil -insert ProgramArguments -json '["/usr/bin/open", "-W", "-a"]' "$plist"
    plutil -insert ProgramArguments.3 -string "$app" "$plist"
    plutil -insert RunAtLoad -bool true "$plist"
    plutil -insert KeepAlive -bool true "$plist"
    plutil -insert ThrottleInterval -integer 10 "$plist"
    plutil -insert LimitLoadToSessionType -string Aqua "$plist"
    plutil -insert StandardOutPath -string "$log" "$plist"
    plutil -insert StandardErrorPath -string "$log" "$plist"
    mv -f "$plist" "$agent"
    launchctl bootstrap "gui/$UID" "$agent" || fail "Could not start Crossdesk. Run setup from Terminal while signed in."
}

main() {
    [[ "$(uname -s)" == Darwin ]] || fail "This installer requires macOS. On Windows use install.ps1."
    case "${1:-}" in
        --uninstall) uninstall; return ;;
        '') ;;
        *) fail "Usage: install.sh [--uninstall]" ;;
    esac

    work=$(mktemp -d)
    trap 'rm -rf "$work"' EXIT
    download
    mkdir -p "$HOME/Applications"
    stop_crossdesk
    rm -rf "$app"
    mv "$work/Crossdesk.app" "$app"
    configure
    start_crossdesk

    open 'x-apple.systempreferences:com.apple.preference.security?Privacy_Accessibility' || true
    echo "Crossdesk installed. In System Settings > Privacy & Security:"
    if (( $(sw_vers -productVersion | cut -d. -f1) >= 27 )); then
        echo "1. In System & App Protection Override, click + and choose ~/Applications/Crossdesk.app."
    else
        echo "1. In Accessibility, switch on Crossdesk."
    fi
    echo "2. In Input Monitoring, switch on Crossdesk."
    echo "Crossdesk waits and starts by itself within seconds once allowed."
    echo "Log: ~/Library/Logs/Crossdesk.log"
    echo "To drag the two screens into place, run:"
    echo "  ~/Applications/Crossdesk.app/Contents/MacOS/crossdesk --arrange"
}

main "$@"
