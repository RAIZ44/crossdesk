# Crossdesk architecture

Original, from-scratch software KVM: one keyboard + mouse driving a Mac and a
Windows PC over the LAN. Whichever machine's physical mouse/keyboard you touch
drives the session; pushing the cursor off the configured screen edge moves it
onto the other machine.

One Go module (`crossdesk`, Go 1.27, **standard library only** — no third-party
modules). The Windows binary is cross-compiled on the Mac with
`GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build ./cmd/crossdesk`, so the
Windows platform code must be pure Go (`syscall` / `unsafe`, no cgo). The macOS
platform code uses cgo against CoreGraphics / AppKit / ApplicationServices.

## Packages and ownership

| Path | Contents |
|---|---|
| `internal/platform/platform.go` | **Fixed contract.** `Platform` interface, `Event`, `Point`, `Rect`, `Button`. Read it — every convention (units, scroll sign, HID codes, threading) is documented there. |
| `internal/platform/darwin*.go` (+ optional `darwin.m`/`.h`) | macOS implementation, `//go:build darwin`, `func New() (Platform, error)`. |
| `internal/platform/windows*.go` | Windows implementation, `//go:build windows`, `func New() (Platform, error)`. |
| `internal/platform/stub.go` | Other OSes. |
| `internal/keymap/` | Pure-Go translation tables, no build tags (testable everywhere). |
| `internal/proto/` | **Fixed.** Message structs + binary encoding. |
| `internal/netlink/` | Discovery, authenticated encrypted transport, heartbeats, reconnect. |
| `internal/core/` | Screen geometry + the switching state machine. Platform- and network-agnostic; fully unit tested with fakes. |
| `cmd/crossdesk/` | CLI flags, wiring, signal handling. |

## keymap API (all codes are USB HID Keyboard page 0x07 usages)

```go
func MacToHID(keycode uint16) (hid uint16, ok bool)          // macOS virtual keycode (kVK_*) -> HID
func HIDToMac(hid uint16) (keycode uint16, ok bool)
func WinToHID(scan uint16, extended bool) (hid uint16, ok bool) // Set-1 scancode + E0 flag -> HID
func HIDToWin(hid uint16) (scan uint16, extended bool, ok bool)
func HIDToWinVK(hid uint16) (vk uint16, ok bool)             // for keys best injected by VK
func IsModifier(hid uint16) bool                             // 0xE0..0xE7
// Modifier HIDs: LeftCtrl 0xE0, LeftShift 0xE1, LeftAlt 0xE2, LeftGUI 0xE3,
//                RightCtrl 0xE4, RightShift 0xE5, RightAlt 0xE6, RightGUI 0xE7.
```
Cover at least: letters, digits, punctuation (incl. ISO `IntlBackslash` 0x64,
JIS keys where they exist), F1–F20, arrows, Home/End/PgUp/PgDn/Insert/Delete,
Enter/Esc/Backspace/Tab/Space/CapsLock, keypad incl. keypad Enter (E0 1C) and
keypad `/` (E0 35), PrintScreen, ScrollLock, Pause, Menu/Application, all 8
modifiers, Mac "fn"-less Help=Insert. Tables must be bijective where possible
and tested both directions.

## netlink API

```go
type Config struct {
    Passphrase string        // shared secret; required, >= 8 chars
    Port       int           // TCP listen port (default 24800); UDP discovery uses Port+1
    Peer       string        // optional "host" or "host:port"; if set, dial it (no discovery needed)
    Name       string        // human name for logs (hostname)
    Discovery  bool          // UDP broadcast beacons + auto-dial
    Logf       func(format string, args ...any)
}
type Session interface {
    Send(m proto.Message) error          // safe for concurrent use; never blocks (a stalled peer closes the session)
    Recv() (proto.Message, error)        // single reader; returns error after Close / peer loss
    Close() error
    Done() <-chan struct{}               // closed when the session ends for any reason
    PeerName() string
    RemoteAddr() string
}
func Start(ctx context.Context, cfg Config) (*Link, error)
func (l *Link) Sessions() <-chan Session  // each newly authenticated session; at most one live at a time
func (l *Link) Close() error
```
Requirements:
- Each node always listens on TCP `Port`. With `Discovery`, each node broadcasts a
  UDP beacon on `Port+1` every 1s to 255.255.255.255 and every interface's
  directed broadcast address. Beacon = magic `"MSHR"`, version, random 16-byte
  NodeID (per process), TCP port, and an HMAC-SHA256 tag over those fields keyed
  by a key derived from the passphrase — so nodes ignore strangers and passphrase
  mismatches. Never put the passphrase or user data in the beacon in clear.
- Duplicate-connection rule: the node with the lexicographically **smaller**
  NodeID dials (via discovery). With `Peer` set, that node dials regardless. If two
  sessions end up live, keep the one whose dialer has the smaller NodeID (NodeIDs
  are exchanged in the handshake), close the other. Only ever surface one live
  session; when it dies, redial with backoff (250ms → 5s max).
- Handshake & crypto (stdlib only: `crypto/pbkdf2`, `crypto/hkdf`, `crypto/aes`,
  `crypto/cipher`, `crypto/hmac`, `crypto/sha256`, `crypto/rand`):
  master = PBKDF2-SHA256(passphrase, salt="crossdesk-v1", 210000 iters, 32B), computed once.
  Each side sends `magic|version(2)|NodeID|32B random nonce|ephemeral X25519
  public key` (`crypto/ecdh`; magic and version are read first so a version
  mismatch is reported as such). Session keys = HKDF-SHA256(ikm = master ||
  ECDH shared secret, salt = both hellos ordered dialer, listener) → separate
  AES-256-GCM keys for each direction (forward secrecy). Frames: `u32 length |
  ciphertext`, GCM nonce = 96-bit per-direction counter (never reused; close on
  overflow). First encrypted frame each way is a key-confirmation token; the
  dialer confirms first and the listener answers only after verifying it (on
  failure it sends a reject marker); failure = wrong passphrase → log clearly
  ("passphrase mismatch with <addr>") and close. Max frame 8 MiB. Beacons and
  confirm frames still allow offline passphrase guessing (no PAKE in the
  stdlib): `GenerateKey()` makes a 140-bit pairing key and
  `PassphraseStrengthWarning()` flags weak passphrases.
- Unauthenticated connections: at most 2 handshakes per source IP and 8 in
  total; when full, the oldest pending one is evicted (silent ones first)
  instead of refusing the newcomer. The peer's hello must arrive within 1s,
  the whole handshake within 5s.
- TCP_NODELAY on, keepalive on. Heartbeat: internal ping every 500ms; if nothing
  received for 2s, the session is dead (close, Done fires). Pings never surface
  from Recv. Internal 1-byte frame kinds inside the encrypted envelope:
  0=app payload, 1=ping, 2=pong, 3=key confirmation, 4=bulk chunk, 5=chunk ack.
- Priorities (see `conn.go`): every message except Clipboard is high priority
  and keeps its order; pending MouseMove/Scroll messages are merged (DX/DY
  summed). Clipboard is bulk: only the newest is kept, it is sent as 16 KiB
  chunks interleaved with input, flow controlled (4 unacknowledged chunks),
  and may be overtaken by later input. A peer clipboard still arriving when
  a local Clipboard is queued is dropped (the local one is newer).
- Fully unit tested on loopback: success, wrong passphrase, tampered frame,
  heartbeat timeout, duplicate-connection resolution, reconnection.

## core

### Geometry (`core/geometry.go`)
- `OnEdge(displays []platform.Rect, p Point, side proto.Side) bool` — true when
  p is on the outer `side` edge of the display containing it (within 1 unit:
  e.g. for right, `p.X >= r.MaxX-1`) AND no other display continues past that
  edge at p's other coordinate. Edges shared between local displays are not
  edges.
- `EdgeFrac(displays, p, side) float64` — position along that side in [0,1]
  relative to the union bounding box extent on the perpendicular axis.
- `EntryPoint(displays, side, frac) Point` — a point 1–2 units inside the
  outermost `side` edge at the perpendicular coordinate implied by frac; if no
  display spans that coordinate on that side, use the nearest one that does.
- `Clamp(displays, p) Point` — nearest point inside some display.
- Corners: `OnEdge` returns false within `cornerGuard` (default 8 units) of the
  ends of the edge segment so hot corners / menubar corners don't trigger.

### Arrangement (`core/arrange.go`, `proto/layout.go`)
- `proto.Layout{Side, Auto, Offset, Scale, Rev}` places the peer's bounding box
  against mine. Lengths are in units of my primary display's height, with both
  primary displays equally tall at `Scale` 1. `Inverse()` is the peer's view.
- `crossing(p)` replaces `EdgeFrac` for every outgoing `Enter` and `Leave`. It
  gives the position along the *peer's* edge, and says whether the peer's
  screens touch mine at `p`. Where they don't, the edge is a wall. The receiver
  is unchanged: it still passes `Frac` to `EntryPoint`.
- Edges are matched end to end, as without an arrangement, when only a side was
  chosen (`Auto`), when the peer's displays are unknown (older version), or
  when too little would touch (`minContact`). Contact is measured on the screens'
  real outer edges, not on the bounding boxes, and both machines reach the same
  answer. Otherwise the pointer could cross one way and not get back.
- Each side sends its layout in Hello. The newer one wins (`Layout.Newer`: `Rev`,
  the edit time, then content), and the other side adopts the inverse and saves
  it. Adopting sends nothing back, with one exception: an `Auto` layout with the
  same side as an exact one keeps the exact one, which is returned as newer.
- A layout's side takes precedence over the saved side. `--peer-side` pins the
  side for one run (`Hello.Pinned`): both machines use that side and the pinning
  machine's layout, and layouts with another side are ignored until then.

`crossdesk --arrange` (`cmd/crossdesk/arrange.go`) is a separate process that
serves one page on `127.0.0.1` with a random port and token. It shares two files
in the config directory with the running app: `layout.json` (written by both,
polled by the app every 500ms) and `screens.json` (both computers' displays,
written by the app, touched every 5s to show it is running). The geometry in
`arrange.html` must match `core/arrange.go` (`TestArrangePageGeometry` compares them).

### State machine (`core/core.go`)
```go
type Config struct {
    PeerSide       proto.Side // where the peer is relative to me; SideNone = learn from peer's Hello (use Opposite of their PeerSide)
    Speed          float64    // extra multiplier for incoming relative motion (default 1)
    SwapCmdCtrl    bool       // default true, see below
    ClipboardSync  bool       // default true
    Name           string
    Logf           func(string, ...any)
}
func New(p platform.Platform, cfg Config) *Core
func (c *Core) Run(ctx context.Context, sessions <-chan netlink.Session) error
```
`Core` must only depend on `netlink.Session` as an interface (define a local
interface with the same method set so tests can fake it) and on the
`platform.Platform` interface.

States: **Local** (my cursor is mine, nothing grabbed), **Controlling** (I am
grabbed and forwarding to peer), **Controlled** (peer drives my cursor via
injection).

The platform `Handler` must never block: it pushes events into a buffered
channel (e.g. 4096); a single core goroutine owns all state. If the channel is
full, drop mouse-move events (never drop key/button events — use a separate
priority path or a large enough buffer and count drops).

Transitions:
1. Local → Controlling: physical EvMouseMove where `OnEdge(..., PeerSide)` is
   true, the move points outward (or the cursor just arrived on the edge), a
   session is live, Hello exchange done, and **no mouse button is held**.
   Actions: record locally-held keys; `SetGrab(true, edgePoint)`; send
   `Enter{Frac}`; if ClipboardSync and local clipboard text changed since last
   sync, send `Clipboard` (async read so the hook path is never blocked).
2. Controlling: forward EvMouseMove as `MouseMove{DX,DY}`, buttons, scroll, keys.
   Keys that were already down locally when the grab started and are released
   during the grab are NOT forwarded; instead inject the key-up locally after
   ungrabbing (so nothing sticks locally). Track keys/buttons forwarded down.
3. Controlling → Local on `Leave{Frac>=0}`: send up-events for anything still
   forwarded-down, `SetGrab(false)`, `WarpCursor(EntryPoint(PeerSide, Frac))`.
   On `Leave{Frac<0}` (peer user took over): same, but don't warp.
4. Local → Controlled on `Enter{Frac}`: `WarpCursor(EntryPoint(PeerSide, Frac))`
   (peer enters through MY PeerSide edge), virtual cursor position = that point.
5. Controlled: `MouseMove{DX,DY}` → scale by `Speed * myScreenH / peerScreenH`,
   accumulate in float, propose new position. If the proposed point is outside
   all displays and the cursor is on my PeerSide edge moving outward → send
   `Leave{EdgeFrac}`, release everything I injected, go Local. Otherwise
   `Clamp` and `MoveCursor`. Buttons/scroll/keys → inject (apply Cmd/Ctrl swap).
   Track everything injected-down.
6. Controlled → Local takeover: physical local EvMouseMove with |delta| sum ≥ 4
   units within 100ms, or any physical key/button → release injected input,
   send `Leave{Frac:-1}`, go Local.
7. On session loss in any state: release injected input, `SetGrab(false)`,
   go Local. **The user must never lose their local mouse.**
8. Emergency/toggle hotkey Ctrl+Alt+Shift+Escape (HID E0,E2,E1,0x29; left or
   right variants): while Controlling → return to Local immediately (send
   ReleaseAll + Leave semantics locally, warp cursor to screen center). While
   Local with a live session → enter peer at frac 0.5. The hotkey's own key
   events are never forwarded.

Cmd/Ctrl swap: applied by the RECEIVER when `SwapCmdCtrl` and exactly one of
the two OSes is darwin: swap LeftCtrl↔LeftGUI and RightCtrl↔RightGUI. (Mac
keyboard driving Windows: Cmd+C → Ctrl+C. Windows keyboard driving Mac:
Ctrl+C → Cmd+C.)

`ReleaseAll` received → release everything injected so far.

Hello: on each new session send `Hello{Version, Name, OS, PeerSide, ScreenH, Displays, Layout, Pinned}`,
and again when the displays or the layout change. The last three are an optional trailing section that older versions ignore and omit.
Until the peer's Hello arrives, never enter Controlling. If both sides
configured PeerSide and they aren't opposites, log a loud warning and use mine.
If neither configured it, log an error telling the user to pass `--peer-side`
and never switch.

Core tests use a fake Platform (records injections, lets the test emit
events, fixed displays) and a fake Session pair (in-memory channels), and must
cover every transition above, stuck-key prevention, hotkey, disconnect while
controlling, and the swap.

## Platform implementation notes

### macOS
- Capture: `CGEventTapCreate(kCGHIDEventTap or kCGSessionEventTap, kCGHeadInsertEventTap, kCGEventTapOptionDefault, mask for mouse moved/dragged, all button down/up, scroll, keyDown/keyUp/flagsChanged)` on a dedicated
  `runtime.LockOSThread` goroutine running a CFRunLoop. Re-enable the tap on
  `kCGEventTapDisabledByTimeout` / `ByUserInput`. Return NULL to suppress while grabbed.
- Permissions: check `AXIsProcessTrustedWithOptions` (prompt) and
  `CGPreflightListenEventAccess` / `CGRequestListenEventAccess`; return a clear
  error naming System Settings → Privacy & Security → Accessibility and Input Monitoring.
- Self-injection filtering: injected events are created from a private
  `CGEventSource` and tagged with `kCGEventSourceUserData` = a magic constant;
  the tap ignores events carrying it.
- Grab: suppress events in the tap, use `kCGMouseEventDeltaX/Y` for relative
  motion, `CGAssociateMouseAndMouseCursorPosition(false)` + warp to park,
  `CGDisplayHideCursor` (to hide while in background also set the
  "SetsCursorInBackground" CGS connection property via `dlsym`, best effort,
  never crash if unavailable). Warps must not trigger the 0.25s local event
  suppression (`CGEventSourceSetLocalEventsSuppressionInterval(src, 0)` / use
  `CGWarpMouseCursorPosition` then `CGAssociateMouseAndMouseCursorPosition`).
- Keys: `kCGKeyboardEventKeycode` → `keymap.MacToHID`. flagsChanged events →
  derive down/up of the specific modifier keycode (compare the modifier's
  device-dependent flag bits / previous state); CapsLock toggles. Injection:
  `CGEventCreateKeyboardEvent` + `CGEventSetFlags` with the currently injected
  modifier state (track it) so shortcuts work. Autorepeat key-downs
  (`kCGKeyboardEventAutorepeat`) are delivered with `Event.Repeat` set (injected
  keys are not auto-repeated by the receiving OS); an injected down for a key
  already injected down is posted with the autorepeat field set. Media keys
  (NSSystemDefined subtype 8) are suppressed while grabbed and volume/mute are
  forwarded as HID 0x7F-0x81. Caps Lock pressed while grabbed has the Mac's own
  lock state restored (IOHIDSetModifierLockState). SetGrab(true) is refused
  with `platform.ErrSecureInput` under Secure Event Input.
- Mouse injection: `CGEventCreateMouseEvent` with Moved / LeftDragged /
  RightDragged / OtherDragged depending on held injected buttons, set delta
  fields, double-click via `kCGMouseEventClickState` (track click count by
  time/distance using the system double-click interval).
- Scroll: read `kCGScrollWheelEventPointDeltaAxis1/2` (pixels, continuous) or
  line deltas `kCGScrollWheelEventDeltaAxis1/2`; convert to wheel units (one Mac
  line = 40 = one Windows line, so 3 lines = one 120 notch; 1 px = 1.2 units, so
  a 100 px swipe ≈ one notch ≈ 100 px on Windows). Inject with
  `CGEventCreateScrollWheelEvent2`: whole multiples of 40 units as LINE-unit
  events, anything else as pixels (units / 1.2, fractional remainders kept).
  The constants live in one block in `darwin_logic.go`.
  Axis1 is vertical (positive = up), axis2 horizontal (positive = LEFT on macOS — negate for our +right convention).
- Displays: `CGGetActiveDisplayList` + `CGDisplayBounds`. Cursor:
  `CGEventGetLocation(CGEventCreate(NULL))`.
- Clipboard: NSPasteboard via a tiny Objective-C file (or `pbcopy`/`pbpaste` exec).

### Windows (pure Go syscall; cross-compiled; cannot be run in this environment)
- First thing: `SetProcessDpiAwarenessContext(DPI_AWARENESS_CONTEXT_PER_MONITOR_AWARE_V2 = -4)`
  with fallback to `SetProcessDPIAware`.
- Capture: `SetWindowsHookExW(WH_MOUSE_LL=14)` and `(WH_KEYBOARD_LL=13)` on a
  dedicated locked OS thread that runs a `GetMessageW` loop. Callbacks via
  `syscall.NewCallback`; keep them tiny. Return 1 to suppress while grabbed,
  else `CallNextHookEx`. Ignore events whose `dwExtraInfo` equals our magic
  constant (set on everything we `SendInput`).
- Struct layouts must be exactly right for amd64 AND 386 AND arm64 (MSLLHOOKSTRUCT,
  KBDLLHOOKSTRUCT, INPUT union with MOUSEINPUT/KEYBDINPUT — INPUT is 40 bytes on
  64-bit, 28 on 32-bit). Add compile-time size assertions or tests.
- Mouse: `WM_MOUSEMOVE` pt is absolute; delta = pt − last pt. When grabbed,
  park the cursor (`SetCursorPos`) at the park point and compute deltas from it;
  suppress. Hide while grabbed: replace system cursors with a blank one via
  `SetSystemCursor` for every OCR_* id, restore with
  `SystemParametersInfoW(SPI_SETCURSORS=0x57)` on ungrab, on Close, on
  SIGINT/console-close (`SetConsoleCtrlHandler`) and once at startup (in case
  of a previous crash).
- Wheel: `mouseData` high word is signed WHEEL_DELTA units; WM_MOUSEWHEEL → DY,
  WM_MOUSEHWHEEL → DX (positive = right). X buttons via HIWORD(mouseData).
- Mouse injection: `SendInput` with `MOUSEEVENTF_MOVE|MOUSEEVENTF_ABSOLUTE|MOUSEEVENTF_VIRTUALDESK`,
  normalized to 0..65535 over the virtual screen
  (`GetSystemMetrics(SM_XVIRTUALSCREEN/…)`), avoiding pointer-acceleration.
- Keys: KBDLLHOOKSTRUCT scanCode + `LLKHF_EXTENDED` → `keymap.WinToHID`.
  Injection: `KEYEVENTF_SCANCODE` (+`KEYEVENTF_EXTENDEDKEY`), `KEYEVENTF_KEYUP`;
  for keys without a reliable scancode use `HIDToWinVK`. Note: Pause and
  PrintScreen are special — handle them.
- Displays: `EnumDisplayMonitors` + `GetMonitorInfoW` (rcMonitor). Cursor:
  `GetCursorPos`.
- Clipboard: `OpenClipboard`/`GetClipboardData(CF_UNICODETEXT=13)`/
  `SetClipboardData` with `GlobalAlloc(GMEM_MOVEABLE)`; retry OpenClipboard a few
  times if busy. Convert CRLF↔LF? No: send as-is; receiver on Windows converts
  lone `\n` to `\r\n`, receiver on mac converts `\r\n` to `\n`.
- Note: input cannot be injected into elevated (admin) windows unless
  Crossdesk itself runs elevated (UIPI) — log a hint. SetGrab(true) takes the
  foreground with an invisible grab window and is refused with
  `platform.ErrElevatedForeground` if an elevated window keeps it. A watchdog
  (GetLastInputInfo vs. hook activity) ends a grab whose hooks went blind;
  the core sees it through the optional `platform.GrabLossReporter` and the
  next SetGrab returns `platform.ErrInputHookLost`.
