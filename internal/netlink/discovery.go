package netlink

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"net"
	"strconv"
	"strings"
	"time"
)

// Beacon layout (63 bytes, big-endian):
//
//	magic "MSHR"(4) | version(1) | NodeID(16) | TCP port(2) | seq(8) | HMAC-SHA256(32)
//
// The tag covers every preceding byte and is keyed by a passphrase-derived
// key, so beacons from strangers or from nodes with a different passphrase
// are silently ignored. seq is a per-process strictly increasing counter
// seeded from the wall clock; receivers drop any beacon whose seq is not
// greater than the last one seen from that NodeID, so a captured beacon
// replayed later is ignored while the real node is still announcing itself.
// This is defense in depth only: a replayed beacon can at worst trigger a
// dial, and the dial then fails the handshake because the replayer does not
// know the passphrase. No passphrase material or user data is in the clear.
const (
	beaconHdrLen = 4 + 1 + nodeIDLen + 2 + 8
	beaconLen    = beaconHdrLen + sha256.Size
	maxSeqPeers  = 32
)

var beaconMagic = [4]byte{'M', 'S', 'H', 'R'}

// buildBeacon writes a beacon into dst using mac (keyed with the beacon key).
func buildBeacon(dst *[beaconLen]byte, mac hash.Hash, id nodeID, port uint16, seq uint64) {
	copy(dst[0:4], beaconMagic[:])
	dst[4] = protoVersion
	copy(dst[5:5+nodeIDLen], id[:])
	binary.BigEndian.PutUint16(dst[21:23], port)
	binary.BigEndian.PutUint64(dst[23:31], seq)
	mac.Reset()
	mac.Write(dst[:beaconHdrLen])
	mac.Sum(dst[beaconHdrLen:beaconHdrLen])
}

// parseBeacon validates b and returns its fields. tagBuf is scratch space so
// the receive path does not allocate per packet.
func parseBeacon(b []byte, mac hash.Hash, tagBuf *[sha256.Size]byte) (id nodeID, port uint16, seq uint64, ok bool) {
	if len(b) != beaconLen || !bytes.Equal(b[0:4], beaconMagic[:]) || b[4] != protoVersion {
		return id, 0, 0, false
	}
	mac.Reset()
	mac.Write(b[:beaconHdrLen])
	tag := mac.Sum(tagBuf[:0])
	if !hmac.Equal(tag, b[beaconHdrLen:]) { // constant time
		return id, 0, 0, false
	}
	copy(id[:], b[5:5+nodeIDLen])
	port = binary.BigEndian.Uint16(b[21:23])
	seq = binary.BigEndian.Uint64(b[23:31])
	if port == 0 {
		return id, 0, 0, false
	}
	return id, port, seq, true
}

// seqTracker remembers the highest beacon seq seen per NodeID.
type seqTracker struct{ m map[nodeID]uint64 }

func (t *seqTracker) accept(id nodeID, seq uint64) bool {
	if t.m == nil {
		t.m = make(map[nodeID]uint64)
	}
	last, seen := t.m[id]
	if seen && seq <= last {
		return false
	}
	if !seen && len(t.m) >= maxSeqPeers {
		// Only authenticated nodes get here, so the table only fills when
		// many nodes restart; evicting an arbitrary entry is fine.
		for k := range t.m {
			delete(t.m, k)
			break
		}
	}
	t.m[id] = seq
	return true
}

// directedBroadcast returns the IPv4 directed broadcast address of ip/mask.
func directedBroadcast(ip net.IP, mask net.IPMask) (net.IP, bool) {
	ip4 := ip.To4()
	if ip4 == nil {
		return nil, false
	}
	if len(mask) == net.IPv6len {
		mask = mask[12:]
	}
	if len(mask) != net.IPv4len {
		return nil, false
	}
	if ones, bits := mask.Size(); bits != 32 || ones >= 31 {
		// /31 and /32 have no broadcast address (point-to-point links).
		return nil, false
	}
	b := make(net.IP, net.IPv4len)
	for i := range b {
		b[i] = ip4[i] | ^mask[i]
	}
	return b, true
}

// broadcastDests lists 255.255.255.255 plus the directed broadcast address of
// every up, broadcast-capable, non-loopback IPv4 network. The limited
// broadcast alone is not enough: macOS and Windows send it only out of the
// interface owning the default route, so a direct Ethernet cable between
// the two machines (often 169.254/16) would otherwise never see a beacon.
func broadcastDests(port int) []*net.UDPAddr {
	dests := []*net.UDPAddr{{IP: net.IPv4bcast, Port: port}}
	seen := map[string]bool{net.IPv4bcast.String(): true}
	ifs, err := net.Interfaces()
	if err != nil {
		return dests
	}
	for _, ifi := range ifs {
		if ifi.Flags&net.FlagUp == 0 || ifi.Flags&net.FlagBroadcast == 0 || ifi.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifi.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			b, ok := directedBroadcast(ipn.IP, ipn.Mask)
			if !ok || seen[b.String()] {
				continue
			}
			seen[b.String()] = true
			dests = append(dests, &net.UDPAddr{IP: b, Port: port})
		}
	}
	return dests
}

// beaconSendLoop announces this node every beaconInterval.
func (l *Link) beaconSendLoop() {
	defer l.wg.Done()
	mac := hmac.New(sha256.New, l.beaconKey)
	var pkt [beaconLen]byte
	tcpPort := uint16(l.tcpPort())
	udpPort := l.cfg.Port + 1
	var dests []*net.UDPAddr
	var refreshAt time.Time
	var seq uint64
	failed := make(map[string]bool) // log each failing destination once
	tk := time.NewTicker(l.t.beaconInterval)
	defer tk.Stop()
	for {
		now := time.Now()
		if l.t.beaconDests != nil {
			dests = dests[:0]
			for _, d := range l.t.beaconDests() {
				if ua, err := net.ResolveUDPAddr("udp4", d); err == nil {
					dests = append(dests, ua)
				}
			}
		} else if now.After(refreshAt) {
			// Interfaces come and go (Wi-Fi roaming, cables), so re-enumerate
			// periodically rather than once at start.
			dests = broadcastDests(udpPort)
			refreshAt = now.Add(10 * time.Second)
		}
		// Wall-clock seed keeps seq increasing across restarts with the same
		// NodeID (not that NodeIDs survive restarts); the max() keeps it
		// strictly increasing even if the clock steps backwards.
		seq = max(seq+1, uint64(now.UnixNano()))
		buildBeacon(&pkt, mac, l.id, tcpPort, seq)
		for _, d := range dests {
			if _, err := l.udp.WriteTo(pkt[:], d); err != nil {
				if l.ctx.Err() != nil {
					return
				}
				// macOS often rejects the limited broadcast 255.255.255.255
				// ("no route to host") while directed broadcasts work, so
				// only report it when it's the sole destination.
				if k := d.String(); !failed[k] && !(len(dests) > 1 && strings.HasPrefix(k, "255.255.255.255:")) {
					failed[k] = true
					l.logf("discovery: beacon to %s failed: %v", k, err)
				}
			}
		}
		select {
		case <-tk.C:
		case <-l.ctx.Done():
			return
		}
	}
}

// beaconRecvLoop listens for peers' beacons. When a valid beacon comes from a
// node with a larger NodeID, this node is the designated dialer and records
// the address for dialLoop.
func (l *Link) beaconRecvLoop() {
	defer l.wg.Done()
	mac := hmac.New(sha256.New, l.beaconKey)
	var tagBuf [sha256.Size]byte
	var seqs seqTracker
	buf := make([]byte, 512)
	known := make(map[nodeID]bool)
	for {
		n, from, err := l.udp.ReadFrom(buf)
		if err != nil {
			if l.ctx.Err() != nil || errors.Is(err, net.ErrClosed) {
				return
			}
			// Windows reports ICMP port-unreachable from an earlier send as
			// WSAECONNRESET on the next UDP read; it is harmless. Back off a
			// little so a persistent error cannot spin.
			select {
			case <-time.After(50 * time.Millisecond):
			case <-l.ctx.Done():
				return
			}
			continue
		}
		id, port, seq, ok := parseBeacon(buf[:n], mac, &tagBuf)
		if !ok || id == l.id || !seqs.accept(id, seq) {
			continue
		}
		ua, ok := from.(*net.UDPAddr)
		if !ok {
			continue
		}
		addr := net.JoinHostPort(ua.IP.String(), strconv.Itoa(int(port)))
		if !known[id] {
			if len(known) > maxSeqPeers {
				clear(known)
			}
			known[id] = true
			l.logf("discovery: found peer node %x at %s", id[:4], addr)
		}
		if bytes.Compare(l.id[:], id[:]) < 0 && l.peerAddr == "" {
			l.setDiscovered(addr)
		}
	}
}
