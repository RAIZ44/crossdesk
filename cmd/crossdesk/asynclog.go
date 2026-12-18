package main

import (
	"fmt"
	"log"
	"sync/atomic"
	"time"
)

// asyncLogger formats on the caller's goroutine (cheap) and writes on its own
// goroutine, so a blocked stderr can never stall the caller. When the queue
// is full, lines are dropped and counted. Safe to call after Close (no-op).
type asyncLogger struct {
	l       *log.Logger
	ch      chan string
	dropped atomic.Int64
	closed  atomic.Bool
}

func newAsyncLogger(l *log.Logger) *asyncLogger {
	a := &asyncLogger{l: l, ch: make(chan string, 512)}
	go func() {
		for s := range a.ch {
			if n := a.dropped.Swap(0); n > 0 {
				a.l.Printf("(%d log lines dropped)", n)
			}
			a.l.Print(s)
		}
	}()
	return a
}

func (a *asyncLogger) Printf(format string, args ...any) {
	if a.closed.Load() {
		return
	}
	s := fmt.Sprintf(format, args...)
	select {
	case a.ch <- s:
	default:
		a.dropped.Add(1)
	}
}

// Close stops accepting lines and gives queued ones a moment to flush. The
// channel is never closed, so late callers on other goroutines can't panic.
func (a *asyncLogger) Close() {
	a.closed.Store(true)
	deadline := time.Now().Add(500 * time.Millisecond)
	for len(a.ch) > 0 && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let the last dequeued line finish writing
}
