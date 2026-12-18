package share

import (
	"context"
	"errors"
	"io"
	"math"
	"path/filepath"
	"strings"
	"time"

	"github.com/RAIZ44/crossdesk/internal/netlink"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/xfer"
)

const maxTransfers = 64

// Input heartbeats do not establish bulk-stream progress. A silent sender
// must not hold placeholders or a pending drop indefinitely.
const receiveStallTimeout = 30 * time.Second

type progressReader struct {
	r       io.Reader
	timer   *time.Timer
	timeout time.Duration
}

func (r progressReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	if n > 0 {
		r.timer.Reset(r.timeout)
	}
	return n, err
}

func (s *state) send(t *transfer, clip proto.ClipData) {
	session, sessionContext, m, progress := s.session, s.ctx, s.m, s.progress(t.id)
	go func() {
		entries, skipped, total, err := xfer.Plan(clip.Files)
		for _, name := range skipped {
			m.log("share: skipped symlink or special file %q", name)
		}
		if err == nil && (total > math.MaxInt64-int64(len(clip.PNG)) || total+int64(len(clip.PNG)) > m.cfg.MaxBytes) {
			err = errors.New("share: transfer exceeds MaxBytes")
		}
		if err != nil && t.purpose == xfer.PurposeClipboard {
			m.log("share: files/PNG skipped: %v", err)
			clip.Files, clip.PNG = nil, nil
			m.post(command{kind: "fallback", transfer: t, clip: clip})
			return
		}
		if err == nil && t.purpose == xfer.PurposeDrag && len(entries) == 0 {
			err = errors.New("share: no transferable files in drag")
		}
		if err == nil {
			err = t.ctx.Err()
		}
		if err == nil {
			var stream netlink.Stream
			stream, err = session.OpenStream(t.ctx, t.id)
			if err == nil {
				stop := context.AfterFunc(t.ctx, func() { _ = stream.Close() })
				manifest := xfer.Manifest{ID: t.id, Purpose: t.purpose, Text: clip.Text, HTML: clip.HTML, RTF: clip.RTF, PNGSize: int64(len(clip.PNG)), Entries: entries, TotalBytes: total + int64(len(clip.PNG))}
				err = xfer.Send(t.ctx, stream, manifest, clip.PNG, clip.Files, progress)
				if err == nil {
					err = stream.CloseWrite()
				}
				// CloseWrite is the successful end of a unidirectional bundle.
				// Close would reset a peer that has not drained buffered bytes.
				if err != nil {
					_ = stream.Close()
				} else {
					// The receiver closes after it has consumed FIN. Reading
					// that close releases our socket without resetting its data.
					go func() {
						ctx, cancel := context.WithTimeout(sessionContext, 30*time.Second)
						defer cancel()
						stop := context.AfterFunc(ctx, func() { _ = stream.Close() })
						defer stop()
						var extra [1]byte
						_, _ = stream.Read(extra[:])
						_ = stream.Close()
					}()
				}
				stop()
			}
		}
		m.post(command{kind: "sent", transfer: t, err: err})
	}()
}

func (s *state) receive(stream netlink.Stream, pruned <-chan struct{}) {
	// Completed streams that arrived without DragStart cannot grow state
	// forever. Keep the newest records while preserving the active drag.
	if len(s.transfers) >= maxTransfers {
		var oldest *transfer
		for _, t := range s.transfers {
			if t.done && (!s.hasExpected || s.expected != t.id) && (oldest == nil || t.order < oldest.order) {
				oldest = t
			}
		}
		if oldest != nil {
			s.cancelID(oldest.id, errors.New("share: unclaimed drag expired"), false)
		}
	}
	if _, exists := s.transfers[stream.ID()]; exists || s.cancelled[stream.ID()] != nil || len(s.transfers) >= maxTransfers || s.m.rootErr != nil {
		go stream.Close()
		s.m.log("share: rejected duplicate stream, transfer limit, or unavailable cache")
		s.cancelID(stream.ID(), errors.New("share: stream rejected"), true)
		return
	}
	t := s.makeTransfer(stream.ID(), true, 0)
	if s.hasExpected && s.expected == t.id {
		t.purpose = xfer.PurposeDrag
	}
	m, progress := s.m, s.progress(t.id)
	go func() {
		defer stream.Close()
		stall := time.AfterFunc(receiveStallTimeout, func() { _ = stream.Close() })
		defer stall.Stop()
		stop := context.AfterFunc(t.ctx, func() { _ = stream.Close() })
		defer stop()
		select {
		case <-pruned:
		case <-t.ctx.Done():
			return
		}
		var seq uint64
		if m.cb != nil {
			m.clipIO.Lock()
			seq = m.cb.ClipboardSeq()
			m.clipIO.Unlock()
		}
		m.disk.RLock()
		var dir string
		result, err := xfer.Receive(t.ctx, progressReader{stream, stall, receiveStallTimeout}, xfer.ReceiveOptions{
			Root: m.cfg.Root, MaxBytes: m.cfg.MaxBytes, Progress: progress,
			OnManifest: func(manifest xfer.Manifest, paths []string) {
				// There may be no entries in an image/text-only bundle. The
				// root still needs protection until its clipboard write finishes.
				if len(paths) > 0 {
					dir = filepath.Dir(paths[0])
				} // Empty bundles are protected by the disk read lock until completion.
				m.protect(dir)
				ack := make(chan bool, 1)
				if !m.post(command{kind: "manifest", transfer: t, manifest: manifest, paths: paths, reason: dir, ack: ack, seq: seq}) {
					t.cancel()
					return
				}
				select {
				case <-ack:
				case <-t.ctx.Done():
				}
			},
		})
		if err == nil {
			dir = result.Dir
			m.protect(dir)
		} else {
			m.unprotect(dir)
		}
		m.disk.RUnlock()
		ack := make(chan bool, 1)
		if !m.post(command{kind: "received", transfer: t, result: result, err: err, ack: ack, seq: seq}) {
			if err == nil {
				m.discard(dir)
			}
			return
		}
		accepted := false
		select {
		case accepted = <-ack:
		case <-t.ctx.Done():
			// The actor may have accepted ownership immediately before a
			// new drag or session change cancelled this transfer's context.
			select {
			case accepted = <-ack:
			default:
			}
		}
		if !accepted && err == nil {
			m.discard(dir)
		}
	}()
}

func (m *Manager) protect(dir string) {
	if dir == "" {
		return
	}
	m.protectMu.Lock()
	m.protected[dir] = true
	m.protectMu.Unlock()
}

func (m *Manager) unprotect(dir string) {
	m.protectMu.Lock()
	delete(m.protected, dir)
	m.protectMu.Unlock()
}

func (m *Manager) discard(dir string) {
	if dir == "" {
		return
	}
	go func() {
		m.disk.Lock()
		defer m.disk.Unlock()
		if m.cb != nil {
			m.clipIO.Lock()
			defer m.clipIO.Unlock()
			clip, err := m.cb.ReadClipboard()
			if err != nil {
				m.log("share: cleanup deferred; clipboard unavailable: %v", err)
				return
			}
			for _, name := range clip.Files {
				if m.bundleFor(name) == dir {
					m.protect(dir)
					return // even a failed clipboard write may have installed files
				}
			}
		}
		m.unprotect(dir)
		// Successful bundles may carry read-only directories or files.
		// Restore owner access without descending through symlinks.
		if err := xfer.RemoveBundle(dir); err != nil {
			m.log("share: remove cancelled bundle: %v", err)
		}
	}()
}

func (m *Manager) diskPrune() {
	m.disk.Lock()
	defer m.disk.Unlock()
	var protect []string
	if m.cb != nil {
		m.clipIO.Lock()
		defer m.clipIO.Unlock()
		clip, err := m.cb.ReadClipboard()
		if err != nil {
			m.log("share: prune deferred; clipboard unavailable: %v", err)
			return
		}
		// A user can copy an older received bundle without crossing screens.
		// Protect the OS clipboard snapshot as well as our tracked bundles.
		protect = append(protect, clip.Files...)
	}
	m.protectMu.Lock()
	for dir := range m.protected {
		protect = append(protect, dir)
	}
	m.protectMu.Unlock()
	if err := xfer.Prune(m.cfg.Root, 10, 24*time.Hour, protect...); err != nil {
		m.log("share: prune: %v", err)
	}
}

func (m *Manager) bundleFor(name string) string {
	root, err := filepath.Abs(m.cfg.Root)
	if err != nil {
		return ""
	}
	name, err = filepath.Abs(name)
	if err != nil {
		return ""
	}
	rel, err := filepath.Rel(root, name)
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return ""
	}
	first, _, _ := strings.Cut(rel, string(filepath.Separator))
	return filepath.Join(root, first)
}
