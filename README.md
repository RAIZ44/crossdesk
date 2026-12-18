# Crossdesk

Use one keyboard and mouse with your Mac and Windows PC on the same local
network. Push the pointer through the edge of one screen and it appears on
the other. Your typing follows the pointer. You can drive both computers
from either desk.

- **Encrypted connection.** Keystrokes, mouse movements and shared content travel encrypted.
- **Automatic discovery.** The computers find each other on your network.
- **Cmd and Ctrl swap.** Cmd+C copies on Windows from a Mac keyboard. Ctrl+C copies on the Mac from a PC keyboard.
- **Shared clipboard.** Copy text, formatted text, images, files or folders, switch screens and paste.
- **Drag and drop.** Drag files from Finder or Explorer across the screen edge and drop them on the other computer.
- **You can't get locked out.** A dropped connection releases local input. Press **Ctrl+Alt+Shift+Esc** to take back control immediately.

## Install (2 minutes)

Connect both computers to the same trusted network. Start on either computer.
Run **one command on each** in your normal user account. The commands download
and run the [Mac](install.sh) and [Windows](install.ps1) installers.

**Mac** — open Terminal and paste

```bash
curl -fsSL https://raw.githubusercontent.com/RAIZ44/crossdesk/main/install.sh | bash
```

**Windows** — open PowerShell and paste

```powershell
irm https://raw.githubusercontent.com/RAIZ44/crossdesk/main/install.ps1 | iex
```

1. On the **first computer**, press Enter to create a pairing key. Leave
   the window open so you can read it.
2. On the **second computer**, answer **n** and type that key. Uppercase,
   spaces and dashes are optional.
3. On each computer, choose where the **other screen** sits. If the PC
   is on the right, choose **right** on the Mac and **left** on the PC.
   Choose **5** on one computer to learn its side from the other.

Allow the permissions below. Crossdesk runs in the background and starts at
sign-in. Once both computers are ready, try moving the pointer across the edge.

To update or change the layout, run the same commands again. Keep the existing
key when asked. To install a specific release, set the `CROSSDESK_VERSION`
environment variable to its tag (`vX.Y.Z`) in each terminal first.

## Allow permissions on the Mac

Open **System Settings > Privacy & Security**. Crossdesk needs permission to
read and send keyboard and mouse input.

- **macOS 26 and earlier** — switch on **Crossdesk** under both **Accessibility** and **Input Monitoring**.
- **macOS 27 and later** — open **System & App Protection Override**, click **+** and select `~/Applications/Crossdesk.app`. Then switch on **Crossdesk** under **Input Monitoring**.

If you need to find the app in a file picker, press **Cmd+Shift+G** and paste
`~/Applications`. Allow incoming connections if prompted. Crossdesk waits
and starts automatically within seconds of approval. It has no Dock icon.

The Mac builds are ad-hoc signed. They have no Developer ID signature or
notarization, so macOS may ask again after each update. If an old permission
stops working, remove the old entry and add the updated app.

## Windows firewall

When Windows asks, select **Private networks** and click **Allow**. If your
trusted home network is marked Public, open **Settings > Network & Internet**,
choose **Wi-Fi** or **Ethernet**, select your connection and set **Network
profile type** to **Private**. Leave untrusted networks public.

## Everyday use

| To do this | Use this |
|---|---|
| Move to the other computer | Push the pointer through the shared edge. |
| Come back | Push it back through the matching edge. |
| Jump across without the mouse or get unstuck | Press **Ctrl+Alt+Shift+Esc**. On a Mac, Alt is Option. |
| Take back the computer in front of you | Move its own mouse or press a key on its keyboard. |
| Quit a manual run | Press **Ctrl+C** in its terminal. The installer sets up automatic restarts for background runs. |

## Options

Use `crossdesk --help` for all options. The installed commands are
`~/Applications/Crossdesk.app/Contents/MacOS/crossdesk` on Mac and
`& "$env:LOCALAPPDATA\Crossdesk\crossdesk.exe"` in PowerShell.
Pairing and screen position are saved for the next start. Other options
apply to a manual run.

| Option | Effect |
|---|---|
| `--pair` | Create or enter a shared pairing key interactively, save it and exit. |
| `--save-side right` | Remember `left`, `right`, `top` or `bottom`. Use `none` to clear the saved position. |
| `--peer-side left` | Override the saved position for this run. |
| `--version` | Print the installed version and exit. |
| `--speed 1.5` | Adjust pointer speed when the other computer controls this one. |
| `--scroll-speed 2` | Adjust incoming scroll speed. |
| `--no-swap` | Keep Cmd and Ctrl unchanged. Useful with a keyboard in Mac mode plugged into the PC. |
| `--no-clipboard` | Turn off clipboard sync. |
| `--no-files` | Sync text only and disable images, files and drag-and-drop. |
| `--max-transfer 10GB` | Limit the largest copy or drag to send. The default is 2GB. |
| `--peer <ip>` | Connect directly to the other computer's local IP address if discovery is blocked. |
| `--quiet` | Reduce logging to errors, warnings and connection changes. |

## Uninstall

Run the command on each computer you want to remove Crossdesk from.
The uninstaller asks before deleting your pairing key and screen position.

**Mac (Terminal)**

```bash
curl -fsSL https://raw.githubusercontent.com/RAIZ44/crossdesk/main/install.sh | bash -s -- --uninstall
```

**Windows (PowerShell)**

```powershell
& ([scriptblock]::Create((irm https://raw.githubusercontent.com/RAIZ44/crossdesk/main/install.ps1))) -Uninstall
```

## Troubleshooting

Look for **`session up`** in the logs on both computers.

| Computer | Log |
|---|---|
| Mac | `~/Library/Logs/Crossdesk.log` |
| Windows | `%LocalAppData%\Crossdesk\crossdesk.log` |

**No `session up`?**

1. Check that both computers are awake, on the same LAN and running the same Crossdesk version. Guest Wi-Fi may isolate devices.
2. Check Mac permissions and the Windows Private network profile. Allow Crossdesk through both firewalls on TCP 24800 and UDP 24801.
3. If the keys differ or you lost the first key, rerun both installers. Decline to keep the old key and pair again.
4. If discovery is blocked, try a direct connection with `--peer <ip>`.

**To try a direct connection on the Mac**, stop automatic restarts in Terminal
with `launchctl bootout gui/$UID/io.github.raiz44.crossdesk`. Quit Crossdesk
in Activity Monitor if it is still running. Replace `<ip>` with the PC's local
address before running this command.

```bash
~/Applications/Crossdesk.app/Contents/MacOS/crossdesk --peer <ip>
```

Terminal may need input permissions. Press Ctrl+C, then sign out and back in
to restore automatic startup.

**Connected but the pointer won't cross?** Check that at least one computer has
a side set. Try the hotkey, close any focused Mac password field and check the
permissions above.

**Check input events.** Download the matching probe from the
[release files](https://github.com/RAIZ44/crossdesk/releases/latest).
Run `./crossdesk-probe-macos-arm64 -secs 10` on Apple silicon or
`.\crossdesk-probe-windows-amd64.exe -secs 10` in PowerShell on x64 Windows.
On Mac, use `chmod +x crossdesk-probe-macos-arm64` if needed. The probe prints
keyboard and mouse events. Avoid typing passwords while it runs.

## Build from source

On a Mac with Go 1.27+ (see [go.mod](go.mod)) and Xcode Command Line Tools, run

```bash
./build.sh
```

The build uses the Go standard library and cgo for macOS. It creates a signed
`dist/Crossdesk.app` for this Mac, Mac archives and Windows executables for
ARM64 and x64, two diagnostic probes and `dist/checksums.txt`. Pass a release
tag as the first argument to embed a version. Local builds default to `dev`.

## How it works

- **Capture.** Crossdesk reads input with a CGEventTap on macOS and the
  WH_MOUSE_LL and WH_KEYBOARD_LL hooks on Windows. It maps keys to shared
  USB HID codes.
- **Transport.** The two computers discover each other over UDP and send encrypted input over TCP.
- **Replay.** The receiving computer recreates input with CGEvent or SendInput.

See [the architecture guide](docs/ARCHITECTURE.md) for details.

## Security notes

- Use Crossdesk on a trusted **LAN only**. Never expose TCP port **24800** to the internet.
- Crossdesk derives a secret from the pairing key with PBKDF2 and combines
  it with a fresh X25519 exchange. AES-256-GCM protects session traffic.
- Keep the generated key private. Anyone with the key and network access can control your computer.
- The key is stored in `~/Library/Application Support/Crossdesk/key` on Mac (mode `0600`) or `%AppData%\Crossdesk\key` on Windows (protected by your account's file permissions). The `side` file sits beside it.

## Known limits

- **Windows privileges.** Running as administrator is required to control elevated windows. UAC secure desktop prompts, Ctrl+Alt+Del and Win+L stay local.
- **Mac password fields.** Secure keyboard input prevents switching while it hides keystrokes from Crossdesk.
- **Large transfers.** Copying starts when you cross the edge. Until it finishes, paste uses the previous clipboard. A drop waits for the file to arrive. Press Escape to cancel. Crossdesk skips items over `--max-transfer` and logs why.
- **Received files.** Pasting or dropping copies files out of a temporary cache in `~/Library/Caches/Crossdesk` or `%LocalAppData%\Crossdesk`. Crossdesk cleans up old transfers after a day.
- **Versions.** Run the same Crossdesk version on both computers.

## License

[MIT](LICENSE) © 2026 RAIZ44
