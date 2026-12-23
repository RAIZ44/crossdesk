package core

import (
	"time"

	"github.com/RAIZ44/crossdesk/internal/platform"
	"github.com/RAIZ44/crossdesk/internal/proto"
	"github.com/RAIZ44/crossdesk/internal/share"
	"github.com/RAIZ44/crossdesk/internal/xfer"
)

const (
	dragPollInterval = 50 * time.Millisecond
	dragPollLimit    = time.Second
	// A live input session does not imply a live bulk stream. Bound the
	// frozen-cursor phase even if no stream or completion event ever arrives.
	dragDropTimeout = 30 * time.Second
)

// dragState belongs to the core goroutine. A source retains its ID after
// button-up: the fixed protocol has no drop acknowledgement, and Escape or
// session loss must still cancel a target waiting for the transfer to finish.
type dragState struct {
	id          uint64
	source      bool
	ready       bool
	done        bool
	dropPending bool
	dropAt      time.Time
}

func (c *Core) pollDragTimeout() {
	if c.drag.id != 0 && !c.drag.source && c.drag.ready {
		if r, ok := c.p.(interface{ DragEnded() bool }); ok && r.DragEnded() {
			c.abortDrag("OS drag session ended before drop", true)
			return
		}
	}
	if c.drag.id != 0 && !c.drag.source && c.drag.dropPending && c.now().Sub(c.drag.dropAt) >= dragDropTimeout {
		c.abortDrag("drop timed out waiting for transfer after 30s", true)
	}
}

func (c *Core) pollDragSource() {
	buttons := c.physBtns
	buttons[platform.BtnLeft] = false
	eligible := c.state == StateLocal && c.cfg.Files && c.canSwitch() && c.armed &&
		c.physBtns[platform.BtnLeft] && !buttons.any()
	if !eligible {
		c.probeActive = false
		return
	}
	if !c.lastValid {
		// A button/key event can start polling while the cursor is already
		// on the edge, before core has observed its first mouse move.
		p, err := c.p.CursorPos()
		if err != nil {
			c.probeActive = false
			return
		}
		c.lastPos, c.lastValid = p, true
	}
	frac, meets := c.crossing(c.lastPos)
	if !meets || !OnEdge(c.displays, c.lastPos, c.side) {
		c.probeActive = false
		return
	}
	if !c.probeActive {
		c.probeActive, c.probeAt = true, c.now()
	}
	if c.now().Sub(c.probeAt) >= dragPollLimit {
		return
	}
	paths, ok := c.p.DraggedFiles()
	if !ok || len(paths) == 0 {
		return
	}
	c.enterPeerWithDrag(c.lastPos, frac, "file drag", true, 0, paths)
}

// The manager's fixed API returns only an ID. Obtain the human-readable size
// off the input goroutine; the manager independently plans and enforces limits.
func (c *Core) logDrag(paths []string) {
	paths = append([]string(nil), paths...)
	peer := c.peerName
	go func() {
		entries, _, total, err := xfer.Plan(paths)
		if err != nil {
			c.logf("core: dragging %d items to %s (size unavailable: %v)", len(paths), peer, err)
			return
		}
		files := 0
		for _, entry := range entries {
			if !entry.Dir {
				files++
			}
		}
		c.logf("core: dragging %d files (%.1f MB) to %s", files, float64(total)/1e6, peer)
	}()
}

func (c *Core) onDragStart(id uint64) {
	if id == 0 || !c.cfg.Files || c.state != StateControlled {
		c.mgr.Cancel(id, "file drag unavailable")
		if c.state == StateControlled {
			c.takeover("file drag unavailable")
		}
		return
	}
	if c.drag.id == id && !c.drag.source {
		return
	}
	c.cancelDrag("replaced by a new drag", true)
	c.drag = dragState{id: id}
	c.mgr.ExpectDrag(id)
}

func (c *Core) onDragEvent(e share.Event) {
	if c.state != StateControlled || c.drag.source || c.drag.id == 0 || c.drag.id != e.ID {
		return
	}
	switch e.Kind {
	case share.DragReady:
		if c.drag.ready {
			return
		}
		// BeginDrag may fail after injecting its down. Track that down even
		// on failure so cancellation always attempts a matching release.
		c.injBtns[platform.BtnLeft] = true
		if err := c.p.BeginDrag(e.Paths); err != nil {
			c.abortDrag("cannot begin drag: "+err.Error(), true)
			return
		}
		c.drag.ready = true
		c.dropDrag()
	case share.DragDone:
		if e.Err != nil {
			c.abortDrag(e.Err.Error(), true)
			return
		}
		c.drag.done = true
		c.logf("core: drag transfer complete")
		c.dropDrag()
	}
}

func (c *Core) dropDrag() {
	if !c.drag.ready || !c.drag.done || !c.drag.dropPending {
		return
	}
	if r, ok := c.p.(interface{ DragEnded() bool }); ok && r.DragEnded() {
		c.abortDrag("OS drag session ended before drop", true)
		return
	}
	if err := c.p.InjectButton(platform.BtnLeft, false); err != nil {
		c.abortDrag("cannot drop: "+err.Error(), true)
		return
	}
	c.injBtns[platform.BtnLeft] = false
	c.drag = dragState{}
	// Do not Cancel a successful drop: the receiving app may still be copying
	// from this bundle. Manager retains it under its normal retention policy.
}

func (c *Core) cancelDrag(reason string, tell bool) {
	d := c.drag
	if d.id == 0 {
		return
	}
	c.drag = dragState{}
	c.logf("core: drag cancelled: %s", reason)
	if d.source {
		// Never send a synthetic drop while abandoning a drag. The target
		// must see cancellation before any release could commit its drop.
		c.fwdBtns[platform.BtnLeft] = false
		c.heldBtns[platform.BtnLeft] = false
		c.localBtnUps[platform.BtnLeft] = true
	} else {
		if err := c.p.CancelDrag(); err != nil {
			c.logf("core: cancel OS drag: %v", err)
		}
		if c.injBtns[platform.BtnLeft] {
			if err := c.p.InjectButton(platform.BtnLeft, false); err != nil {
				c.logf("core: release drag button: %v", err)
			} else {
				c.injBtns[platform.BtnLeft] = false
			}
		}
	}
	if tell {
		c.mgr.Cancel(d.id, reason)
	}
}

func (c *Core) abortDrag(reason string, tell bool) {
	c.cancelDrag(reason, tell)
	switch c.state {
	case StateControlling:
		c.exitControlling(nil, true, "drag cancelled")
	case StateControlled:
		c.releaseInjected()
		c.send(proto.Message{Type: proto.TLeave, Frac: leaveTakeover})
		c.returnToLocal("drag cancelled: " + reason)
	}
}
