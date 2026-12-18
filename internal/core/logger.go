package core

import (
	"fmt"
	"sync"
	"sync/atomic"
	"time"
)

// asyncLog decouples the core goroutine from Config.Logf, which may block
// (e.g. a Windows console in QuickEdit "Select" mode blocks every write to
// it). The core must never stall while input is grabbed, so lines are
// formatted by the caller, queued without blocking and written by a separate
// goroutine; when the queue is full they are dropped and counted.
type asyncLog struct {
	out     func(string, ...any)
	ch      chan string
	dropped atomic.Uint64

	startOnce sync.Once
	running   atomic.Bool
	stopOnce  sync.Once
	stop      chan struct{}
	done      chan struct{}
}

func newAsyncLog(out func(string, ...any), size int) *asyncLog {
	return &asyncLog{
		out:  out,
		ch:   make(chan string, size),
		stop: make(chan struct{}),
		done: make(chan struct{}),
	}
}

// printf formats and queues a line. It never blocks. Safe for concurrent use,
// also before start and after close (lines are then buffered or dropped).
func (l *asyncLog) printf(format string, args ...any) {
	if l.out == nil {
		return
	}
	select {
	case l.ch <- fmt.Sprintf(format, args...):
	default:
		l.dropped.Add(1)
	}
}

// start launches the writer goroutine (idempotent).
func (l *asyncLog) start() {
	if l.out == nil {
		return
	}
	l.startOnce.Do(func() {
		l.running.Store(true)
		go l.run()
	})
}

func (l *asyncLog) run() {
	defer close(l.done)
	for {
		select {
		case s := <-l.ch:
			l.write(s)
		case <-l.stop:
			for {
				select {
				case s := <-l.ch:
					l.write(s)
				default:
					l.reportDropped()
					return
				}
			}
		}
	}
}

func (l *asyncLog) write(s string) {
	l.reportDropped()
	l.out("%s", s)
}

func (l *asyncLog) reportDropped() {
	if n := l.dropped.Swap(0); n > 0 {
		l.out("core: %d log line(s) dropped because log output was blocked", n)
	}
}

// close asks the writer to flush what is queued and exit, waiting at most
// wait for it (the output may be the very thing that is blocked).
func (l *asyncLog) close(wait time.Duration) {
	l.startOnce.Do(func() {}) // a logger closed before start never starts
	if !l.running.Load() {
		return
	}
	l.stopOnce.Do(func() { close(l.stop) })
	t := time.NewTimer(wait)
	defer t.Stop()
	select {
	case <-l.done:
	case <-t.C:
	}
}
