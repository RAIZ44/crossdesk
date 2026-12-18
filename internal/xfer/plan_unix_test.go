//go:build darwin || linux || freebsd || openbsd || netbsd

package xfer

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestPlanSkipsSpecialFiles(t *testing.T) {
	dir := t.TempDir()
	fifo := filepath.Join(dir, "fifo")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatal(err)
	}
	entries, skipped, total, err := Plan([]string{dir})
	if err != nil || len(entries) != 1 || len(skipped) != 1 || skipped[0] != fifo || total != 0 {
		t.Fatalf("Plan: %v %v %d %v", entries, skipped, total, err)
	}
}

func TestSourceReplacedByFIFODoesNotBlock(t *testing.T) {
	name := filepath.Join(t.TempDir(), "file")
	if err := syscall.Mkfifo(name, 0o600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		f, err := source("file", []string{name})
		if f != nil {
			_ = f.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("accepted FIFO as regular file")
		}
	case <-time.After(time.Second):
		// Release an incorrectly blocking open before failing the test.
		f, _ := os.OpenFile(name, os.O_RDWR|syscall.O_NONBLOCK, 0)
		if f != nil {
			defer f.Close()
		}
		t.Fatal("source open blocked on a substituted FIFO")
	}
}
