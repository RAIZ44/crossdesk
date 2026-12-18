# Rich clipboard, file copy-paste and drag-and-drop

Extends Crossdesk (see ARCHITECTURE.md) beyond plain-text clipboard:

1. **Rich clipboard**: text, HTML, RTF and images (PNG) follow you across.
2. **File copy-paste**: copy files/folders in Finder, cross, paste in Explorer
   (and the reverse).
3. **Drag-and-drop**: drag files from Finder/Explorer across the shared edge
   and drop them in any folder or app on the other machine.

Standard library only. Windows code stays pure Go (no cgo).

## Decisions

- **Eager transfer with a limit.** When you leave a machine and its clipboard
  changed, it sends the clipboard right away, in the background. Files and
  images go over a separate encrypted stream (netlink `Stream`), never over the
  input session, so input is never delayed. The default limit is 2 GiB per
  clipboard/drag (`--max-transfer`). Over the limit: text formats still sync,
  and the files are skipped with a log line. A newer clipboard cancels an
  older one that's still transferring.
- **Received files** land in `os.UserCacheDir()/Crossdesk/incoming/<stamp>-<id>/`
  (macOS `~/Library/Caches/...`, Windows `%LocalAppData%\...`), and the
  clipboard or drag points at them. Pasting or dropping makes the app copy
  them. Prune: keep the newest 10 bundles, delete anything older than 24h
  (startup and after each receive), but never the bundle currently on the
  clipboard or in a drag.
- **Inline vs stream:** a clipboard with no PNG and no Files, and with
  `len(Text)+len(HTML)+len(RTF) <= proto.MaxText`, is sent inline as
  `proto.TClipboard{Text, HTML, RTF}`. Everything else goes as a stream with
  purpose `clip`.
- **Drag-and-drop is a real OS drag on the receiving machine.** The drop lands
  wherever you release (folder, desktop, app). Files stream while you are
  still dragging. If you release before the transfer finishes, the drop is held
  (cursor frozen, progress logged) and happens the moment the transfer
  completes. Escape cancels.

## Contracts (already in the tree; do not change them)

- `proto.ClipData` (aliased as `platform.ClipData`): Text, HTML, RTF, PNG, Files.
- `proto.TClipboard` carries Text, HTML and RTF. New `proto.TDragStart{XferID}` and
  `proto.TXferCancel{XferID, Text=reason}`. `proto.Version` is 2.
- `platform.Platform` gains: `ClipboardSeq`, `ReadClipboard`, `WriteClipboard`,
  `DraggedFiles`, `CancelLocalDrag`, `BeginDrag`, `CancelDrag`, plus the
  package-level `platform.Main(f)`. Read the doc comments in platform.go.
- `netlink.Session` gains `OpenStream(ctx, id)` and `Streams()`; new `netlink.Stream`
  interface. Read session.go.

## netlink streams

- A stream is a new TCP connection from the opener to the peer's listen
  port. Each side must therefore know the peer's listen port: add it to the
  handshake hello, bump the handshake version, and keep the
  version-mismatch message clear.
- Stream handshake (no PBKDF2, no ECDH): opener sends `magic|ver|streamID u64|32B nonce`.
  Both sides derive keys with
  HKDF(session's secret key material, salt = sessionTranscriptHash||nonce, info = "crossdesk stream"
  + direction). Use per-direction AES-256-GCM with counter nonces, the same frame
  format as sessions, and a key-confirmation frame. The listener matches it to
  the live session from the same peer (by transcript hash or a session tag in
  the hello), otherwise it rejects it. Streams count toward the handshake limiter.
- Frames carry up to 64 KiB of data. A zero-length "fin" frame signals
  CloseWrite. Read returns io.EOF after fin. TCP handles flow control: there
  are no app-level acks, and Write blocks when the socket is full, which is fine
  because streams run on their own goroutines.
- Closing the session closes all of its streams. No heartbeats on streams
  (the session's heartbeat covers liveness). Use a 30s write-progress stall
  timeout.
- Tests: open both directions, 64 MiB round trip with checksum, CloseWrite and
  EOF semantics, wrong-session rejection, the stream dies when the session
  closes, and a stream opened right after reconnect binds to the new session.

## Package `internal/xfer`: bundle wire format (pure Go, no platform import)

```go
type Purpose uint8 // 1 = clipboard, 2 = drag
type Entry struct { Path string; Dir bool; Size int64; Mode uint32; ModTime int64 } // Path: slash-separated, relative
type Manifest struct {
    ID uint64; Purpose Purpose
    Text, HTML string; RTF []byte; PNGSize int64   // clipboard formats (empty for drags)
    Entries []Entry; TotalBytes int64               // TotalBytes = PNGSize + sum(file sizes)
}
// Plan walks the local paths (files/folders) without following symlinks
// (symlinks and special files are skipped and reported), producing entries
// whose first path component is the top-level item's base name.
func Plan(paths []string) (entries []Entry, skipped []string, total int64, err error)
// Send writes: "MSXF" | ver u8 | u32 len | manifest JSON | PNG bytes | each
// regular file's bytes in manifest order | "DONE" | u64 total. It aborts with
// an error if a file's size changed (never sends more or fewer bytes than
// declared). progress may be nil.
func Send(ctx context.Context, w io.Writer, m Manifest, png []byte, localPaths []string, progress func(done, total int64)) error
type ReceiveOptions struct {
    Root      string // parent dir; Receive creates Root/<stamp>-<id>/
    MaxBytes  int64  // reject before writing if manifest TotalBytes exceeds it
    OnManifest func(m Manifest, topLevel []string) // called after placeholders exist
    Progress  func(done, total int64)
}
type Result struct { Manifest Manifest; Dir string; TopLevel []string; PNG []byte }
func Receive(ctx context.Context, r io.Reader, opt ReceiveOptions) (Result, error)
func Prune(root string, keep int, maxAge time.Duration, protect ...string) error
```

Receiver safety is mandatory and must be tested:
- Sanitize every component. Reject `..`, empty components, absolute paths, drive
  letters, NUL and control characters. Replace characters that are invalid on
  this OS: on Windows `<>:"|?*\` and trailing dots/spaces, and append `_` to
  reserved names such as CON/PRN/AUX/NUL/COM1-9/LPT1-9 (`runtime.GOOS` decides).
  Reject duplicates after sanitizing, compared case-insensitively.
- Never create symlinks. Never write outside Root/<dir>. Enforce `MaxBytes` and the
  declared sizes exactly. Cap the number of entries (1,000,000) and the manifest
  length (64 MiB).
- Create all directories and EMPTY placeholder files first. Then call
  OnManifest (drag needs the paths early), then stream the data into the
  placeholders, then apply mtimes and permission bits (masked to 0o777, never
  setuid). On any error, remove the whole bundle dir.

## Package `internal/share`: clipboard and transfer orchestration (pure Go)

Imports proto, netlink (interfaces only) and xfer. No platform import.

```go
type Clipboard interface { // satisfied by platform.Platform
    ClipboardSeq() uint64
    ReadClipboard() (proto.ClipData, error)
    WriteClipboard(proto.ClipData) error
}
type Session interface { // subset of netlink.Session
    Send(proto.Message) error
    OpenStream(ctx context.Context, id uint64) (netlink.Stream, error)
    Streams() <-chan netlink.Stream
    Done() <-chan struct{}
}
type Config struct {
    Clipboard bool   // sync clipboard at all
    Files     bool   // include images + files (and allow drags)
    MaxBytes  int64  // default 2 GiB
    Root      string // default os.UserCacheDir()/Crossdesk/incoming
    OS        string // this machine's runtime.GOOS (line-ending normalization)
    Logf      func(string, ...any)
}
type EventKind int // DragReady, DragDone
type Event struct { Kind EventKind; ID uint64; Paths []string; Err error }
func New(cb Clipboard, cfg Config) *Manager
func (m *Manager) SetSession(s Session)            // nil when down; cancels transfers of the old session
func (m *Manager) UserLeft()                       // user is leaving this machine: sync clipboard if ClipboardSeq changed since last sync/write
func (m *Manager) Handle(msg proto.Message)        // TClipboard, TXferCancel
func (m *Manager) StartDrag(paths []string) (uint64, error) // source: start streaming a drag bundle; returns XferID for TDragStart
func (m *Manager) ExpectDrag(id uint64)            // target: the stream with this ID is a drag (it may arrive before or after)
func (m *Manager) Cancel(id uint64, reason string) // cancel locally and tell the peer (TXferCancel)
func (m *Manager) Events() <-chan Event            // DragReady{ID, Paths=top-level placeholders}, DragDone{ID, Err}
func (m *Manager) Close()
```

Rules:
- Every method is non-blocking for the caller (the core goroutine). Clipboard
  I/O and transfers run on the Manager's own goroutines.
- No echo: after writing a received clipboard, record the new
  `ClipboardSeq()` as "synced", so `UserLeft` won't send it back. Also don't
  resend an unchanged clipboard.
- Line endings: text and HTML are normalized at the receiver (CRLF on windows,
  LF on darwin).
- A clipboard stream on the receiver writes `ClipData{Text, HTML, RTF, PNG,
  Files: TopLevel}` once it completes. A newer clipboard (inline or stream)
  from either side supersedes and cancels an older incoming one.
- Limits: the sender skips files/PNG over MaxBytes (and still sends the text
  formats inline). The receiver also enforces it.
- Drag streams: the receiver emits DragReady as soon as the placeholders exist,
  and DragDone when the bundle completes or fails. The sender reports
  failures with TXferCancel. Clipboard streams never produce events.
- Tests: use a fake Clipboard and an in-memory Session pair with a real
  `xfer`-over-`io.Pipe` Stream fake. Cover the inline path, a big text over
  the limit going to a stream, PNG+files, no echo, supersede, limits, a drag
  happy path, a drag cancelled mid-way, and session loss mid-transfer.

## Platform work

### macOS (cgo, darwin files only)
- `Main`: lock the main goroutine to the main thread in `init`. Main runs f on a
  goroutine and runs `NSApplication` (accessory activation policy, so no Dock
  icon) on the main thread. When f returns, it stops the app and returns f's
  error. AppKit objects are created on the main thread via
  `dispatch_sync`/`dispatch_async(main)`. Everything else (tap thread etc.) stays
  as is.
- `ClipboardSeq`: `[NSPasteboard generalPasteboard].changeCount`.
- `ReadClipboard`: public.utf8-plain-text, public.html, public.rtf, PNG (if only TIFF is present,
  convert to PNG via NSBitmapImageRep), file URLs
  (`readObjectsForClasses:@[NSURL] options:@{NSPasteboardURLReadingFileURLsOnlyKey:@YES}`).
- `WriteClipboard`: clearContents, then one item with string/html/rtf/png(+tiff)
  when there are no Files. With Files, `writeObjects:` the file NSURLs and also
  set the plain string on the pasteboard if Text is non-empty.
- `DraggedFiles`: record the `NSPasteboardNameDrag` changeCount at every physical
  left-button down (record on the Go side when the event is seen, never inside the C tap).
  While the left button is held, if the drag pasteboard's changeCount advanced
  and it contains file URLs, return them.
- `CancelLocalDrag`: inject a tagged Escape down/up locally (the tap ignores
  our tagged events, and the dragging app sees them).
- `BeginDrag(paths)`: on the main thread, show a borderless non-activating
  NSPanel (about 48x48, floating/status level, `acceptsFirstMouse` YES) centred on the cursor,
  with a view that fills itself with an almost transparent colour so it
  receives clicks. Inject a tagged left-button down at the cursor. In the
  view's `mouseDown:`, call `beginDraggingSessionWithItems:event:source:` with
  one NSDraggingItem per path (pasteboard writer = file NSURL, image = the
  NSWorkspace icon). `sourceOperationMaskForDraggingContext` returns Copy. On
  `draggingSession:endedAtPoint:operation:`, order the panel out. BeginDrag
  returns once the session started (1s timeout; on timeout inject a left-up
  and return an error). Mark the left button as injected-down so
  core's later `InjectButton(BtnLeft,false)` posts the matching up (a LeftMouseUp
  at the cursor), and injected moves while it is held are LeftMouseDragged.
- `CancelDrag`: tagged Escape, then left up if still down, then hide the panel.

### Windows (pure Go)
- `Main`: just calls f (windows_main.go).
- `ClipboardSeq`: `GetClipboardSequenceNumber`.
- `ReadClipboard`: CF_UNICODETEXT; "HTML Format" (CF_HTML: parse the
  StartFragment/EndFragment byte offsets, UTF-8); "Rich Text Format";
  "PNG" (registered) else CF_DIBV5/CF_DIB converted to PNG in Go (handle
  BI_RGB 24/32 bpp and BI_BITFIELDS 32 bpp, both bottom-up and top-down;
  alpha only if the bitmap has any non-zero alpha); CF_HDROP via DragQueryFileW.
- `WriteClipboard`: one OpenClipboard/EmptyClipboard session that sets every
  present format. HTML is wrapped as CF_HTML with correct offsets. PNG is set as
  the registered "PNG" plus CF_DIB (32 bpp BI_RGB top-down=false conversion).
  Files are set as CF_HDROP (DROPFILES{pFiles=20, fWide=1} plus a double-NUL
  UTF-16 list) plus "Preferred DropEffect"=DROPEFFECT_COPY (1).
- `DraggedFiles`: OLE drag-and-drop source detection. On first call while the
  left button is physically held, show (on an OLE STA thread with its own
  message loop, `OleInitialize`) a small topmost, layered (alpha 1/255),
  non-activating window (WS_EX_TOOLWINDOW|WS_EX_TOPMOST|WS_EX_LAYERED|WS_EX_NOACTIVATE)
  centred under the cursor, registered with `RegisterDragDrop` and an
  IDropTarget implemented in Go (vtable of syscall.NewCallback functions;
  QueryInterface/AddRef/Release/DragEnter/DragOver/DragLeave/Drop; mind the
  by-value POINTL argument, which is one 8-byte register value on amd64/arm64
  and two stack words on 386). In DragEnter, call `IDataObject::GetData(CF_HDROP,
  TYMED_HGLOBAL)`, read the paths with DragQueryFileW, `ReleaseStgMedium`, and set
  *pdwEffect = DROPEFFECT_NONE. Later calls return those paths. Hide the
  window when the left button is released, or when DraggedFiles hasn't been
  called for 300ms.
- `CancelLocalDrag`: inject an Escape down/up locally (tagged), then hide the
  detector window.
- `BeginDrag(paths)`: on the OLE STA thread, move a small transparent topmost
  window under the cursor and inject a tagged left down onto it. In its
  WM_LBUTTONDOWN handler, build the data object with
  `SHCreateDataObject(folderPIDL, n, childPIDLs, nil, &IID_IDataObject)`
  (PIDLs via `ILCreateFromPathW` and `ILFindLastID`; all paths share the bundle
  dir as parent) and call `SHDoDragDrop(hwnd, pdo, nil /*default drop source*/,
  DROPEFFECT_COPY, &effect)`. That call is modal and returns after the drop or
  cancel. Signal BeginDrag once the loop is entered (1s timeout). Free the PIDLs
  (ILFree), Release the data object, hide the window.
- `CancelDrag`: tagged Escape, then left up if still down.
- Put COM/IDropTarget/clipboard-format conversion logic that doesn't need
  syscalls (DIB<->PNG, CF_HTML wrap/parse, DROPFILES encode) in untagged
  files with unit tests that run on macOS.

### Fake platform (core tests)
`internal/core/fakes_test.go` must implement the new methods (record
calls, scriptable DraggedFiles).

## Core integration (internal/core)
- Replace the text-only clipboard path with `share.Manager`. On session up call
  `SetSession(s)`, on down call `SetSession(nil)`. Wherever core currently
  syncs the clipboard because the user leaves this machine, call `UserLeft()`.
  Route TClipboard and TXferCancel to `Handle`.
- **Drag source (Local):** with only the left button held, the cursor on the
  peer edge and the session ready, poll `DraggedFiles()` on every event, plus
  a 50ms ticker while in that situation, for up to 1s. If it returns ok and
  `Files` is enabled: enter the peer *despite the held button*: SetGrab,
  Enter, `id := StartDrag(paths)`, send `DragStart{id}`, then
  `CancelLocalDrag()`. Treat the left button as forwarded-down, so its physical
  up is forwarded as a Button up. If StartDrag fails, don't cross.
- **Drag target (Controlled):** on DragStart, call `ExpectDrag(id)`. On
  `DragReady`, call `BeginDrag(paths)`; the left button now counts as
  injected-down. On a forwarded left-button up: if the transfer is done, call
  `InjectButton(BtnLeft,false)`; otherwise hold the drop (ignore MouseMove
  until then) and inject the up on `DragDone{ok}`. On DragDone with an
  error, TXferCancel, a forwarded Escape down, session loss, or a Leave while
  dragging: call `CancelDrag()` and `Cancel(id)` as appropriate, and log
  clearly. If the button-up arrives before DragReady, BeginDrag on ready, then
  wait for done, then drop.
- If the cursor returns to the source while dragging, cancel the remote drag.
  The local drag was already cancelled when it crossed, so the drag simply
  ends; log it.
- New Config fields: `Files bool` (default true), `MaxTransfer int64` (default 2 GiB).
  Core builds the share.Manager itself from its Config.
