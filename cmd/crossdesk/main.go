// Command crossdesk shares one keyboard and mouse between a Mac and a
// Windows PC on the same network. Run it on both machines with the same
// passphrase; push the cursor off the configured screen edge to switch.
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
	"unicode/utf8"

	"github.com/RAIZ44/crossdesk/internal/core"
	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
)

var version = "dev"

func main() {
	if f := backgroundLog(); f != nil {
		defer f.Close()
		log.SetOutput(io.MultiWriter(f, os.Stderr))
	}
	if err := command(); err != nil {
		fmt.Fprintln(log.Writer(), "crossdesk:", err)
		os.Exit(1)
	}
}

// open -W waits for the app but does not forward its stderr to launchd.
func backgroundLog() *os.File {
	if runtime.GOOS != "darwin" || os.Getenv("CROSSDESK_LOG") == "-" || platform.IsTerminal(os.Stderr) {
		return nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return nil
	}
	dir := filepath.Join(home, "Library", "Logs")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(dir, "Crossdesk.log"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		fmt.Fprintln(os.Stderr, "crossdesk: cannot open log:", err)
		return nil
	}
	return f
}

func command() error {
	var (
		showVersion = flag.Bool("version", false, "print the Crossdesk version and exit")
		pair        = flag.Bool("pair", false, "set up the pairing key interactively and exit")
		arrange     = flag.Bool("arrange", false, "open a page where you drag the two computers' screens into place, then exit")
		saveSide    = flag.String("save-side", "", "save the other screen's position (left|right|top|bottom, or none to clear) and exit")
		passphrase  = flag.String("passphrase", "", "shared secret, same on both machines (or set CROSSDESK_PASSPHRASE)")
		peerSide    = flag.String("peer-side", "", "where the OTHER computer's screen is relative to this one: left|right|top|bottom (only needed on one machine)")
		peer        = flag.String("peer", "", "connect directly to host[:port] instead of relying on auto-discovery")
		port        = flag.Int("port", netlink.DefaultPort, "TCP port (UDP discovery uses port+1)")
		name        = flag.String("name", "", "name for this computer in logs (default: hostname)")
		noDiscovery = flag.Bool("no-discovery", false, "disable LAN auto-discovery (requires --peer on one side)")
		speed       = flag.Float64("speed", 1.0, "pointer speed multiplier for incoming motion from the other computer")
		noSwap      = flag.Bool("no-swap", false, "don't swap Cmd and Ctrl between macOS and Windows")
		noClipboard = flag.Bool("no-clipboard", false, "don't sync the clipboard when switching")
		noFiles     = flag.Bool("no-files", false, "sync clipboard text only: no images, files or drag-and-drop")
		maxTransfer = flag.String("max-transfer", "2GB", "largest copy or drag (files and images) to send, e.g. 500MB, 2GB, 10GB")
		scrollSpeed = flag.Float64("scroll-speed", 1.0, "scroll speed multiplier for incoming scrolling from the other computer")
		quiet       = flag.Bool("quiet", false, "only log errors, warnings and connection changes")
		genKey      = flag.Bool("gen-key", false, "print a new random pairing key (use it on both computers) and exit")
		saveKey     = flag.String("save-key", "", "store this key in the per-user key file (so it needn't be passed again) and exit")
	)
	flag.Usage = func() {
		fmt.Fprintf(os.Stderr, `Crossdesk: one keyboard and mouse for your Mac and Windows PC.

Usage:
  crossdesk --peer-side right     # on the Mac, if the PC sits to its right
  crossdesk                       # on the PC (learns its side from the Mac)

Run "crossdesk --pair" on each computer to set up the same key on both.
Run "crossdesk --arrange" on either computer to drag the screens into place,
or "crossdesk --save-side right" to choose just the side.
Emergency: Ctrl+Alt+Shift+Esc returns control to the machine you're typing on
(press it again to jump to the other one).

Flags:
`)
		flag.PrintDefaults()
	}
	flag.Parse()

	// Setup commands need only a terminal, even when AppKit is unavailable.
	if *showVersion {
		fmt.Println("crossdesk", version)
		return nil
	}
	if *pair {
		if !platform.IsTerminal(os.Stdin) {
			return fmt.Errorf("pairing requires a terminal. Run crossdesk --pair yourself in Terminal or PowerShell")
		}
		return pairComputers(os.Stdin, os.Stdout)
	}
	given := make(map[string]bool)
	flag.Visit(func(f *flag.Flag) { given[f.Name] = true })
	if given["save-side"] {
		if err := writeSideFile(*saveSide); err != nil {
			return err
		}
		if err := saveSideLayout(*saveSide); err != nil {
			return err
		}
		if strings.EqualFold(*saveSide, "none") {
			fmt.Println("From its next start, Crossdesk takes the position from the other computer.")
		}
		return nil
	}
	if *arrange {
		return runArrange()
	}
	if *genKey {
		fmt.Println(netlink.GenerateKey())
		return nil
	}
	if given["save-key"] {
		path, err := writeKeyFile(*saveKey)
		if err != nil {
			return err
		}
		fmt.Println("saved key to", path)
		return nil
	}

	pass := *passphrase
	if pass == "" {
		pass = os.Getenv("CROSSDESK_PASSPHRASE")
	}
	if pass == "" {
		pass = readKeyFile()
	}
	if utf8.RuneCountInString(pass) < 8 {
		return fmt.Errorf("a key of at least 8 characters is required: run \"crossdesk --pair\" on both computers (or set CROSSDESK_PASSPHRASE)")
	}
	side, err := peerPosition(*peerSide, given["peer-side"])
	if err != nil {
		return err
	}
	if *speed <= 0 || *speed > 20 {
		return fmt.Errorf("--speed must be between 0 and 20")
	}
	if *scrollSpeed <= 0 || *scrollSpeed > 20 {
		return fmt.Errorf("--scroll-speed must be between 0 and 20")
	}
	if *noDiscovery && *peer == "" {
		log.Println("note: discovery is off and --peer is not set; this machine will only accept incoming connections")
	}
	maxBytes, err := parseSize(*maxTransfer)
	if err != nil {
		return fmt.Errorf("--max-transfer: %w", err)
	}
	nodeName := *name
	if nodeName == "" {
		nodeName, _ = os.Hostname()
	}

	// Logging must never block input handling: a stalled console (e.g. a
	// Windows console in selection mode) would otherwise freeze the core
	// while input is grabbed. Lines are queued and dropped if the queue fills.
	logger := newAsyncLogger(log.New(log.Writer(), "", log.Ltime))
	defer logger.Close()
	logf := logger.Printf
	// --quiet hides routine state changes but never errors or warnings.
	quietf := func(format string, args ...any) {
		if *quiet {
			line := strings.ToUpper(fmt.Sprintf(format, args...))
			if !strings.Contains(line, "ERROR") && !strings.Contains(line, "WARNING") {
				return
			}
		}
		logger.Printf(format, args...)
	}
	if w := netlink.PassphraseStrengthWarning(pass); w != "" {
		logf("WARNING: %s (run crossdesk --gen-key to create a strong key)", w)
	}

	network := netlink.Config{
		Passphrase: pass,
		Port:       *port,
		Peer:       *peer,
		Name:       nodeName,
		Discovery:  !*noDiscovery,
		Logf:       logf,
	}
	cfg := core.DefaultConfig()
	cfg.PeerSide = side
	cfg.PinSide = given["peer-side"] && side != proto.SideNone
	dir, err := configDir()
	if err != nil {
		return err
	}
	if cfg.Layout, err = loadLayout(dir); err != nil {
		logf("WARNING: ignoring the saved screen arrangement: %v", err)
	}
	cfg.Speed = *speed
	cfg.ScrollSpeed = *scrollSpeed
	cfg.SwapCmdCtrl = !*noSwap
	cfg.ClipboardSync = !*noClipboard
	cfg.Files = !*noFiles
	cfg.MaxTransfer = maxBytes
	cfg.Name = nodeName
	cfg.Logf = quietf

	// platform.Main keeps the process main thread for the OS UI loop that
	// drag-and-drop needs on macOS, and runs run() alongside it.
	return platform.Main(func() error { return run(network, cfg, dir) })
}

func run(network netlink.Config, cfg core.Config, dir string) error {
	logf := network.Logf
	plat, err := platform.New()
	if err != nil {
		return err
	}
	defer plat.Close() // restores cursor / unhooks even on error paths

	// SIGHUP: closing the terminal window must still run the cleanup above.
	ctx, cancel := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()

	// macOS: wait for the privacy permissions before going online, so the
	// other computer never connects to a Mac that cannot capture input.
	if w, ok := plat.(interface {
		WaitForPermissions(<-chan struct{}, time.Duration, func(string, ...any)) error
	}); ok {
		if err := w.WaitForPermissions(ctx.Done(), 2*time.Minute, logf); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			return err
		}
	}

	link, err := netlink.Start(ctx, network)
	if err != nil {
		return err
	}
	defer link.Close()

	files := newScreenFiles(dir, plat.OS(), cfg.Name, logf)
	cfg.OnLayout, cfg.OnScreens = files.saveLayout, files.saveScreens
	c := core.New(plat, cfg)
	defer files.start(c.SetLayout, cfg.Layout)()

	logf("Crossdesk %s on %s (port %d). Waiting for the other computer… (Ctrl+C to quit)", cfg.Name, plat.OS(), network.Port)
	if hint := platformHint(plat.OS()); hint != "" {
		logf("%s", hint)
	}
	err = c.Run(ctx, link.Sessions())
	if ctx.Err() != nil {
		logf("shutting down")
		return nil
	}
	return err
}

func platformHint(os string) string {
	switch os {
	case "darwin":
		return "macOS: allow Crossdesk in System Settings > Privacy & Security (Accessibility and Input Monitoring). On macOS 27 and later, use System & App Protection Override and Input Monitoring."
	case "windows":
		return platform.WindowsUIPIHint
	}
	return ""
}

// parseSize parses sizes like "500MB", "2GB", "1.5GB", "1048576" (bytes).
// Units are binary (1KB = 1024 bytes).
func parseSize(s string) (int64, error) {
	t := strings.ToUpper(strings.TrimSpace(s))
	mult := float64(1)
	for _, u := range []struct {
		suf string
		m   float64
	}{{"TB", 1 << 40}, {"GB", 1 << 30}, {"MB", 1 << 20}, {"KB", 1 << 10}, {"B", 1}} {
		if strings.HasSuffix(t, u.suf) {
			t, mult = strings.TrimSpace(strings.TrimSuffix(t, u.suf)), u.m
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v <= 0 || v*mult > 1<<50 {
		return 0, fmt.Errorf("invalid size %q (use e.g. 500MB or 2GB)", s)
	}
	return int64(v * mult), nil
}

func pairComputers(in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	ask := func(prompt string) (string, error) {
		fmt.Fprint(out, prompt+" ")
		if scanner.Scan() {
			return strings.TrimSpace(scanner.Text()), nil
		}
		if err := scanner.Err(); err != nil {
			return "", err
		}
		return "", fmt.Errorf("pairing cancelled")
	}
	for {
		answer, err := ask("Is this the first computer you're setting up? [Y/n]")
		if err != nil {
			return err
		}
		switch strings.ToLower(answer) {
		case "", "y", "yes":
			key := netlink.GenerateKey()
			if _, err := writeKeyFile(key); err != nil {
				return err
			}
			fmt.Fprintf(out, "\nType this key on your other computer\n\n    %s\n\n", key)
			return nil
		case "n", "no":
			for {
				input, err := ask("Enter the key shown on your other computer:")
				if err != nil {
					return err
				}
				key, ok := netlink.ParsePairingKey(input)
				if !ok {
					fmt.Fprintln(out, "Check the key and try again. It has seven groups of four characters.")
					continue
				}
				if _, err := writeKeyFile(key); err != nil {
					return err
				}
				fmt.Fprintln(out, "Pairing key saved.")
				return nil
			}
		default:
			fmt.Fprintln(out, "Please enter Y or N.")
		}
	}
}

// The key and side live in ~/Library/Application Support/Crossdesk on
// macOS and %AppData%\Crossdesk on Windows.
func configPath(name string) (string, error) {
	dir, err := configDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, name), nil
}

func configDir() (string, error) {
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "Crossdesk"), nil
}

func peerPosition(side string, given bool) (proto.Side, error) {
	if !given {
		path, err := configPath("side")
		if err != nil {
			return proto.SideNone, err
		}
		data, err := os.ReadFile(path)
		if err != nil && !os.IsNotExist(err) {
			return proto.SideNone, err
		}
		side = strings.TrimSpace(string(data))
	}
	return proto.ParseSide(strings.ToLower(side))
}

func writeSideFile(side string) error {
	path, err := configPath("side")
	if err != nil {
		return err
	}
	side = strings.ToLower(side)
	switch side {
	case "none":
		if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	case "left", "right", "top", "bottom":
		return writeConfigFile(path, side)
	default:
		return fmt.Errorf("--save-side must be left, right, top, bottom or none")
	}
}

func readKeyFile() string {
	p, err := configPath("key")
	if err != nil {
		return ""
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(b))
}

func writeKeyFile(key string) (string, error) {
	key = strings.TrimSpace(key)
	if utf8.RuneCountInString(key) < 8 {
		return "", fmt.Errorf("key too short")
	}
	p, err := configPath("key")
	if err != nil {
		return "", err
	}
	return p, writeConfigFile(p, key)
}

func writeConfigFile(path, value string) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	// Replace only after a complete write. CreateTemp uses mode 0600 even
	// when the old file had more permissive settings.
	f, err := os.CreateTemp(dir, ".crossdesk-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if _, err := f.WriteString(value + "\n"); err != nil {
		f.Close()
		return err
	}
	if err := f.Close(); err != nil {
		return err
	}
	return os.Rename(f.Name(), path)
}
