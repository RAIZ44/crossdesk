// Command probe is a debugging aid for the platform layer. It prints the
// displays and cursor position, then every captured input event for a few
// seconds. Optional flags exercise grabbing and injection.
//
//	probe                 # print events for 10 s
//	probe -secs 3         # ... for 3 s
//	probe -grab           # also grab input for the first 3 s (cursor frozen + hidden)
//	probe -inject         # type one test key and move the cursor in a small square
//	probe -clip           # read clipboard formats and sizes, then exit
//	probe -dragwatch -secs 5 # watch physical file drags for 5 s (read-only)
//
// It uses only platform.New() so it builds on every supported OS.
package main

import (
	"errors"
	"flag"
	"fmt"
	"math"
	"os"
	"os/signal"
	"slices"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
)

func main() {
	code := 0
	if err := platform.Main(func() error {
		code = run()
		return nil
	}); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		code = 1
	}
	os.Exit(code)
}

func run() int {
	secs := flag.Float64("secs", 10, "how many seconds to capture events")
	grab := flag.Bool("grab", false, "grab (suppress + freeze + hide cursor) for 3 seconds at the start")
	inject := flag.Bool("inject", false, "inject a test key tap and move the cursor in a small square")
	key := flag.Uint("key", 0x04, "HID usage of the test key for -inject (default 0x04 = 'a')")
	square := flag.Float64("square", 40, "side of the -inject cursor square in native units")
	clip := flag.Bool("clip", false, "print clipboard formats, byte sizes and file paths (read-only)")
	dragwatch := flag.Bool("dragwatch", false, "print file drag changes for -secs seconds (read-only)")
	flag.Parse()
	if math.IsNaN(*secs) || math.IsInf(*secs, 0) || *secs < 0 || *secs >= float64(math.MaxInt64)/float64(time.Second) {
		fmt.Fprintln(os.Stderr, "probe: -secs must be a finite, non-negative duration")
		return 1
	}
	if (*clip || *dragwatch) && (*grab || *inject) {
		fmt.Fprintln(os.Stderr, "probe: -clip and -dragwatch are read-only; do not combine them with -grab or -inject")
		return 1
	}

	p, err := platform.New()
	if err != nil {
		fmt.Fprintln(os.Stderr, "probe: platform.New:", err)
		return 1
	}
	defer p.Close()
	if *clip {
		c, err := p.ReadClipboard()
		if err != nil {
			fmt.Fprintln(os.Stderr, "probe: ReadClipboard:", err)
			return 1
		}
		printClipboard(c)
		if !*dragwatch {
			return 0
		}
	}
	if *dragwatch {
		return watchDrags(p, time.Duration(*secs*float64(time.Second)))
	}

	fmt.Printf("os: %s\n", p.OS())
	if ds, err := p.Displays(); err != nil {
		fmt.Printf("displays: error: %v\n", err)
	} else {
		for i, d := range ds {
			fmt.Printf("display %d: x=[%g,%g) y=[%g,%g) %gx%g\n", i, d.MinX, d.MaxX, d.MinY, d.MaxY, d.W(), d.H())
		}
	}
	start, err := p.CursorPos()
	if err != nil {
		fmt.Printf("cursor: error: %v\n", err)
	} else {
		fmt.Printf("cursor: (%.1f, %.1f)\n", start.X, start.Y)
	}

	// The handler runs on the capture thread and must never block: hand
	// events to the printer through a buffered channel and count drops.
	events := make(chan platform.Event, 4096)
	var dropped atomic.Int64
	handler := func(e platform.Event) {
		select {
		case events <- e:
		default:
			dropped.Add(1)
		}
	}

	if sr, ok := p.(platform.SecureInputReporter); ok {
		fmt.Printf("secure input: %v\n", sr.SecureInputEnabled())
	}

	startErr := p.Start(handler)
	if startErr != nil {
		fmt.Fprintln(os.Stderr, "probe: Start:", startErr)
		if !*inject {
			return 1
		}
		fmt.Fprintln(os.Stderr, "probe: continuing with -inject only (no capture)")
	} else {
		fmt.Printf("capture started; printing events for %gs (Ctrl+C to stop)\n", *secs)
	}

	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)

	done := make(chan struct{})
	printed := make(chan struct{})
	go func() {
		defer close(printed)
		t0 := time.Now()
		for {
			select {
			case e := <-events:
				fmt.Printf("%8.3fs %s\n", time.Since(t0).Seconds(), describe(e))
			case <-done:
				return
			}
		}
	}()

	if *inject {
		injectTest(p, uint16(*key), start, *square)
	}

	var ungrab <-chan time.Time
	if *grab && startErr == nil {
		park := start
		fmt.Printf("grabbing for 3s at (%.1f, %.1f): local input is suppressed, events still print\n", park.X, park.Y)
		if err := p.SetGrab(true, park); err != nil {
			fmt.Fprintln(os.Stderr, "probe: SetGrab(true):", err)
			if errors.Is(err, platform.ErrSecureInput) {
				fmt.Fprintln(os.Stderr, "probe: close the password prompt or turn off Secure Keyboard Entry in your terminal, then retry")
			}
		} else {
			ungrab = time.After(3 * time.Second)
		}
	}

	deadline := time.After(time.Duration(*secs * float64(time.Second)))
	if startErr != nil {
		deadline = time.After(0)
	}
loop:
	for {
		select {
		case <-ungrab:
			ungrab = nil
			if err := p.SetGrab(false, platform.Point{}); err != nil {
				fmt.Fprintln(os.Stderr, "probe: SetGrab(false):", err)
			}
			fmt.Println("ungrabbed")
		case <-deadline:
			break loop
		case s := <-sig:
			fmt.Printf("got %v, stopping\n", s)
			break loop
		}
	}

	// Close ungrabs and removes the hook before we stop printing.
	if err := p.Close(); err != nil {
		fmt.Fprintln(os.Stderr, "probe: Close:", err)
	}
	close(done)
	<-printed
	if n := dropped.Load(); n > 0 {
		fmt.Printf("dropped %d events (printer too slow)\n", n)
	}
	if startErr != nil {
		return 1
	}
	return 0
}

func printClipboard(c platform.ClipData) {
	fmt.Println("clipboard (byte sizes; absent formats omitted):")
	for _, format := range []struct {
		name string
		size int
	}{{"text", len(c.Text)}, {"HTML", len(c.HTML)}, {"RTF", len(c.RTF)}, {"PNG", len(c.PNG)}} {
		if format.size != 0 {
			fmt.Printf("  %s: %d bytes\n", format.name, format.size)
		}
	}
	if len(c.Files) != 0 {
		fmt.Printf("  files: %d\n", len(c.Files))
		for _, path := range c.Files {
			fmt.Printf("    %q\n", path)
		}
	}
	if c.Empty() {
		fmt.Println("  no supported formats")
	}
}

func watchDrags(p platform.Platform, duration time.Duration) int {
	// Capture is needed only to observe physical left-button transitions.
	// Disable permission prompts: this mode never asks to change permissions.
	if err := os.Setenv("CROSSDESK_NO_PROMPT", "1"); err != nil {
		fmt.Fprintln(os.Stderr, "probe:", err)
		return 1
	}
	if err := p.Start(func(platform.Event) {}); err != nil {
		fmt.Fprintln(os.Stderr, "probe: Start:", err)
		return 1
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	defer signal.Stop(sig)
	tick := time.NewTicker(25 * time.Millisecond)
	defer tick.Stop()
	deadline := time.NewTimer(duration)
	defer deadline.Stop()
	fmt.Printf("watching file drags for %gs (read-only; Ctrl+C to stop)\n", duration.Seconds())
	var previous []string
	previousOK, first := false, true
	for {
		paths, ok := p.DraggedFiles()
		if first || ok != previousOK || !slices.Equal(paths, previous) {
			fmt.Printf("DraggedFiles: ok=%v paths=%q\n", ok, paths)
			previous, previousOK, first = slices.Clone(paths), ok, false
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return 0
		case <-sig:
			return 0
		}
	}
}

func injectTest(p platform.Platform, hid uint16, start platform.Point, side float64) {
	fmt.Printf("injecting key tap HID 0x%02X\n", hid)
	if err := p.InjectKey(hid, true); err != nil {
		fmt.Fprintln(os.Stderr, "probe: InjectKey down:", err)
	}
	time.Sleep(30 * time.Millisecond)
	if err := p.InjectKey(hid, false); err != nil {
		fmt.Fprintln(os.Stderr, "probe: InjectKey up:", err)
	}

	fmt.Printf("moving the cursor in a %g-unit square from (%.1f, %.1f)\n", side, start.X, start.Y)
	const steps = 10
	corners := []platform.Point{
		{X: start.X + side, Y: start.Y},
		{X: start.X + side, Y: start.Y + side},
		{X: start.X, Y: start.Y + side},
		{X: start.X, Y: start.Y},
	}
	from := start
	for _, to := range corners {
		for i := 1; i <= steps; i++ {
			f := float64(i) / steps
			pt := platform.Point{X: from.X + (to.X-from.X)*f, Y: from.Y + (to.Y-from.Y)*f}
			if err := p.MoveCursor(pt); err != nil {
				fmt.Fprintln(os.Stderr, "probe: MoveCursor:", err)
				return
			}
			time.Sleep(15 * time.Millisecond)
		}
		from = to
	}
	if pos, err := p.CursorPos(); err == nil {
		fmt.Printf("cursor after square: (%.1f, %.1f)\n", pos.X, pos.Y)
	}
}

func describe(e platform.Event) string {
	switch e.Type {
	case platform.EvMouseMove:
		return fmt.Sprintf("move   pos=(%.1f, %.1f) delta=(%+.2f, %+.2f)", e.X, e.Y, e.DX, e.DY)
	case platform.EvButton:
		return fmt.Sprintf("button %s %s at (%.1f, %.1f)", buttonName(e.Button), upDown(e.Down), e.X, e.Y)
	case platform.EvScroll:
		return fmt.Sprintf("scroll dx=%+.1f dy=%+.1f (120 = one notch; +dy up, +dx right)", e.DX, e.DY)
	case platform.EvKey:
		rep := ""
		if e.Repeat {
			rep = " (repeat)"
		}
		return fmt.Sprintf("key    HID 0x%02X %s%s", e.HID, upDown(e.Down), rep)
	}
	return fmt.Sprintf("unknown event %+v", e)
}

func buttonName(b platform.Button) string {
	switch b {
	case platform.BtnLeft:
		return "left"
	case platform.BtnRight:
		return "right"
	case platform.BtnMiddle:
		return "middle"
	case platform.BtnBack:
		return "back"
	case platform.BtnForward:
		return "forward"
	}
	return fmt.Sprintf("#%d", b)
}

func upDown(down bool) string {
	if down {
		return "down"
	}
	return "up"
}
