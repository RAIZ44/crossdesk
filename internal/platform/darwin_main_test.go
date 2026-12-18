//go:build darwin

package platform

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// A normal testing function runs on a worker. A subprocess initializer is
// needed to exercise Main on the actual process main thread without changing
// the real clipboard, installing hooks, or synthesizing user input.
func init() {
	mode := os.Getenv("CROSSDESK_TEST_MAIN_HELPER")
	if mode == "" {
		return
	}
	want := errors.New("Main callback result")
	err := Main(func() error {
		if mode == "delayed" {
			time.Sleep(25 * time.Millisecond)
		}
		return want
	})
	if errors.Is(err, want) {
		os.Exit(0)
	}
	fmt.Fprintln(os.Stderr, err)
	if err != nil && strings.Contains(err.Error(), "WindowServer") {
		os.Exit(77)
	}
	os.Exit(1)
}

func TestDarwinMainReturnsCallbackError(t *testing.T) {
	for _, mode := range []string{"immediate", "delayed"} {
		t.Run(mode, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^$")
			cmd.Env = append(os.Environ(), "CROSSDESK_TEST_MAIN_HELPER="+mode)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if errors.As(err, &exit) && exit.ExitCode() == 77 {
				t.Skipf("AppKit unavailable: %s", out)
			}
			if err != nil {
				t.Fatalf("Main did not return callback error: %v (context: %v)\n%s", err, ctx.Err(), out)
			}
		})
	}
}
