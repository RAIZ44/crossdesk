<p align="center">
  <img src="docs/images/hero.svg" width="100%" alt="Crossdesk: a pointer glides from a Mac screen across the shared edge onto a Windows PC screen, with one keyboard and mouse driving both">
</p>

<p align="center">
  <a href="https://github.com/RAIZ44/crossdesk/releases/latest"><img src="https://img.shields.io/github/v/release/RAIZ44/crossdesk?label=release&color=22D3EE" alt="Latest release"></a>
  <a href="https://github.com/RAIZ44/crossdesk/actions/workflows/ci.yml"><img src="https://github.com/RAIZ44/crossdesk/actions/workflows/ci.yml/badge.svg" alt="CI status"></a>
  <img src="https://img.shields.io/badge/platforms-macOS%20%7C%20Windows-60A5FA" alt="Platforms: macOS and Windows">
  <img src="https://img.shields.io/badge/Go-standard%20library%20only-00ADD8?logo=go&logoColor=white" alt="Go, standard library only">
  <a href="LICENSE"><img src="https://img.shields.io/github/license/RAIZ44/crossdesk?color=A78BFA" alt="MIT license"></a>
  <a href="https://buymeacoffee.com/officialrae"><img src="https://img.shields.io/badge/Buy%20me%20a%20coffee-FFDD00?logo=buymeacoffee&logoColor=black" alt="Buy me a coffee"></a>
</p>

# Crossdesk

Use one keyboard and mouse with your Mac and Windows PC on the same local
network. Push the pointer through the edge of one screen and it appears on
the other. Your typing follows the pointer. You can drive both computers
from either desk.

<table>
  <tr>
    <td width="33%" valign="top">
      <img src="docs/images/icon-encrypted.svg" width="56" height="56" alt=""><br>
      <b>Encrypted connection</b><br>
      Keystrokes, mouse movements and shared content travel encrypted.
    </td>
    <td width="33%" valign="top">
      <img src="docs/images/icon-discovery.svg" width="56" height="56" alt=""><br>
      <b>Automatic discovery</b><br>
      The computers find each other on your network.
    </td>
    <td width="33%" valign="top">
      <img src="docs/images/icon-swap.svg" width="56" height="56" alt=""><br>
      <b>Cmd and Ctrl swap</b><br>
      Cmd+C copies on Windows from a Mac keyboard. Ctrl+C copies on the Mac from a PC keyboard.
    </td>
  </tr>
  <tr>
    <td width="33%" valign="top">
      <img src="docs/images/icon-clipboard.svg" width="56" height="56" alt=""><br>
      <b>Shared clipboard</b><br>
      Copy text, formatted text, images, files or folders, switch screens and paste.
    </td>
    <td width="33%" valign="top">
      <img src="docs/images/icon-drag.svg" width="56" height="56" alt=""><br>
      <b>Drag and drop</b><br>
      Drag files from Finder or Explorer across the screen edge and drop them on the other computer.
    </td>
    <td width="33%" valign="top">
      <img src="docs/images/icon-unlock.svg" width="56" height="56" alt=""><br>
      <b>You can't get locked out</b><br>
      A dropped connection releases local input. Press <b>Ctrl+Alt+Shift+Esc</b> to take back control immediately.
    </td>
  </tr>
</table>

<p align="center">
  <img src="docs/images/drag-drop.svg" width="100%" alt="A file is dragged from a Finder window on the Mac across the screen edge and dropped into an Explorer window on the PC">
</p>

## Install (2 minutes)

<p align="center">
  <img src="docs/images/pairing.svg" width="100%" alt="Three steps: run one command on each computer, create a pairing key on the first and type it on the second, then choose where the other screen sits">
</p>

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

<p align="center">
  <img src="docs/images/layout.svg" width="100%" alt="With the PC to the right of the Mac, choose right on the Mac and left on the PC">
</p>

Allow the permissions below. Crossdesk runs in the background and starts at
sign-in. Once both computers are ready, try moving the pointer across the edge.

To update, run the same commands again. Keep the existing key when asked. To install a specific release, set the `CROSSDESK_VERSION`
environment variable to its tag (`vX.Y.Z`) in each terminal first.

## Arrange your screens

Do the two screens sit at different heights, or is one much bigger? Drag them
into place on either computer:

**Mac**

```bash
~/Applications/Crossdesk.app/Contents/MacOS/crossdesk --arrange
```

**Windows**

```powershell
& "$env:LOCALAPPDATA\Crossdesk\crossdesk.exe" --arrange
```

<p align="center">
  <img src="docs/images/arrange.jpg" width="100%" alt="The arrange page: a Windows PC screen dragged above and to the right of a Mac with two screens, with the shared edge highlighted">
</p>

A page opens in your browser. Drag the other computer's screens to any side,
line them up and set their size. The pointer crosses where the screens touch,
at the height you see. Changes are saved as you make them, apply at once and
reach the other computer by themselves. Both computers need a version with
`--arrange`.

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
| `--arrange` | Drag the screens into place in your browser. |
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

<p align="center">
  <img src="docs/images/how-it-works.svg" width="100%" alt="Input is captured on one computer, sent through an encrypted connection and replayed on the other">
</p>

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
- The key is stored in `~/Library/Application Support/Crossdesk/key` on Mac (mode `0600`) or `%AppData%\Crossdesk\key` on Windows (protected by your account's file permissions). The `side`, `layout.json` and `screens.json` files beside it hold the screen arrangement.
- `--arrange` serves its page to this computer only (`127.0.0.1`), and only to the browser tab it opened. It stops when you click **Done** or a few minutes after you close the tab.

## Known limits

- **Windows privileges.** Running as administrator is required to control elevated windows. UAC secure desktop prompts, Ctrl+Alt+Del and Win+L stay local.
- **Mac password fields.** Secure keyboard input prevents switching while it hides keystrokes from Crossdesk.
- **Large transfers.** Copying starts when you cross the edge. Until it finishes, paste uses the previous clipboard. A drop waits for the file to arrive. Press Escape to cancel. Crossdesk skips items over `--max-transfer` and logs why.
- **Received files.** Pasting or dropping copies files out of a temporary cache in `~/Library/Caches/Crossdesk` or `%LocalAppData%\Crossdesk`. Crossdesk cleans up old transfers after a day.
- **Versions.** Run the same Crossdesk version on both computers.

## Support Crossdesk

Crossdesk is free and open source. If it saves you from reaching for a
second keyboard, you can buy me a coffee.

<a href="https://buymeacoffee.com/officialrae"><img src="https://cdn.buymeacoffee.com/buttons/v2/default-yellow.png" alt="Buy Me a Coffee" height="50"></a>

## License

[MIT](LICENSE) © 2026 RAIZ44
