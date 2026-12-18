package netlink

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"testing"
	"time"
)

func streamPipe(t *testing.T) (*stream, *stream) {
	t.Helper()
	a, b := net.Pipe()
	tu := testTuning()
	tu.streamWriteStall = 100 * time.Millisecond
	da, la := nodeID{1}, nodeID{2}
	secret, tag := [32]byte{3}, [32]byte{4}
	s1 := newSession(a, bufio.NewReader(a), &hsResult{peerID: la, dialerID: da, streamSecret: secret, transcriptHash: tag}, &tu, func(string, ...any) {})
	s2 := newSession(b, bufio.NewReader(b), &hsResult{peerID: da, dialerID: da, streamSecret: secret, transcriptHash: tag}, &tu, func(string, ...any) {})
	t.Cleanup(func() { _ = s1.Close(); _ = s2.Close() })
	h := testStreamHello(t, s1, 42)
	out, err := s1.newStream(a, s1.br, h, true)
	if err != nil {
		t.Fatal(err)
	}
	in, err := s2.newStream(b, s2.br, h, false)
	if err != nil {
		t.Fatal(err)
	}
	if err := s1.addStreamConn(a); err != nil {
		t.Fatal(err)
	}
	if err := s2.addStreamConn(b); err != nil {
		t.Fatal(err)
	}
	return out, in
}

func TestStreamFrameBounds(t *testing.T) {
	out, in := streamPipe(t)
	p := bytes.Repeat([]byte{'x'}, 2*streamPayload+3)
	done := make(chan error, 1)
	go func() {
		_, err := out.Write(p)
		if err == nil {
			err = out.CloseWrite()
		}
		done <- err
	}()
	for i, size := range []int{streamPayload, streamPayload, 3, 0} {
		kind, p, err := readFrame(in.br, in.recvCS, streamFrameLen)
		wantKind := byte(streamData)
		if size == 0 {
			wantKind = streamFin
		}
		if err != nil || kind != wantKind || len(p) != size {
			t.Fatalf("frame %d: kind %d, size %d: %v", i, kind, len(p), err)
		}
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestStreamRejectsMalformedFrames(t *testing.T) {
	for _, name := range []string{"empty-data", "fin-with-data", "unknown-kind", "tampered", "oversize", "tiny-length", "huge-length", "short-header", "short-body", "no-fin"} {
		t.Run(name, func(t *testing.T) {
			out, in := streamPipe(t)
			kind, p := byte(streamData), []byte("abc")
			switch name {
			case "empty-data":
				p = nil
			case "fin-with-data":
				kind = streamFin
			case "unknown-kind":
				kind = framePing
			case "oversize":
				p = make([]byte, streamPayload+1)
			}
			frame, err := out.sendCS.appendFrame(nil, kind, p)
			if err != nil {
				t.Fatal(err)
			}
			switch name {
			case "tampered":
				frame[len(frame)-1] ^= 1
			case "tiny-length":
				frame = binary.BigEndian.AppendUint32(nil, minFrameLen-1)
			case "huge-length":
				frame = []byte{255, 255, 255, 255}
			case "short-header":
				frame = frame[:2]
			case "short-body":
				frame = frame[:len(frame)-1]
			case "no-fin":
				frame = nil
			}
			done := make(chan struct{})
			go func() { _ = writeStreamHandshake(out.conn, frame); _ = out.conn.Close(); close(done) }()
			if n, err := in.Read(make([]byte, streamPayload)); n != 0 || err == nil || err == io.EOF {
				t.Fatalf("invalid frame: %d %v", n, err)
			}
			<-done
			if !in.closed() {
				t.Fatal("bad stream left open")
			}
			if in.owner.isDone() {
				t.Fatal("bad stream closed input session")
			}
		})
	}
}

func TestStreamCloseInterruptsIO(t *testing.T) {
	for _, operation := range []string{"read", "write"} {
		t.Run(operation, func(t *testing.T) {
			out, _ := streamPipe(t)
			done := make(chan error, 1)
			go func() {
				var err error
				if operation == "read" {
					_, err = out.Read(make([]byte, 1))
				} else {
					_, err = out.Write(make([]byte, streamPayload))
				}
				done <- err
			}()
			_ = out.Close()
			select {
			case err := <-done:
				if err == nil || err == io.EOF {
					t.Fatalf("Close returned %v", err)
				}
			case <-time.After(time.Second):
				t.Fatal("Close did not interrupt I/O")
			}
		})
	}
}

func TestStreamWriteStall(t *testing.T) {
	out, _ := streamPipe(t)
	start := time.Now()
	n, err := out.Write(make([]byte, streamPayload))
	if n != 0 || !isTimeout(err) || !out.closed() {
		t.Fatalf("stalled Write: %d %v closed=%v", n, err, out.closed())
	}
	if elapsed := time.Since(start); elapsed > time.Second {
		t.Fatalf("stall timeout took %v", elapsed)
	}
	if out.owner.isDone() {
		t.Fatal("stalled stream killed input session")
	}
}

func TestStreamWritePartialCount(t *testing.T) {
	out, in := streamPipe(t)
	type result struct {
		n   int
		err error
	}
	done := make(chan result, 1)
	go func() { n, err := out.Write(make([]byte, 2*streamPayload)); done <- result{n, err} }()
	if _, _, err := readFrame(in.br, in.recvCS, streamFrameLen); err != nil {
		t.Fatal(err)
	}
	select {
	case r := <-done:
		if r.n != streamPayload || !isTimeout(r.err) {
			t.Fatalf("partial Write: %d %v", r.n, r.err)
		}
	case <-time.After(time.Second):
		t.Fatal("partial write did not time out")
	}
}

func TestStreamPeerCloseIsNotEOF(t *testing.T) {
	out, in := streamPipe(t)
	done := make(chan error, 1)
	go func() { _, err := in.Read(make([]byte, 1)); done <- err }()
	_ = out.Close()
	select {
	case err := <-done:
		if err == nil || err == io.EOF {
			t.Fatalf("peer Close: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("peer Close did not interrupt Read")
	}
}

func TestStreamNonceExhaustion(t *testing.T) {
	out, _ := streamPipe(t)
	out.sendCS.exhausted = true
	if n, err := out.Write([]byte("x")); n != 0 || !errors.Is(err, errNonceExhaust) {
		t.Fatalf("nonce exhaustion: %d %v", n, err)
	}
	if !out.closed() {
		t.Fatal("exhausted stream stayed open")
	}
}

func TestStreamKeysSeparated(t *testing.T) {
	out, _ := streamPipe(t)
	owner := out.owner
	h := testStreamHello(t, owner, 1)
	base, err := owner.newStream(out.conn, out.br, h, true)
	if err != nil {
		t.Fatal(err)
	}
	ref, err := base.sendCS.appendFrame(nil, streamData, []byte("probe"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nonce", "session-secret", "session-transcript", "opener-role", "direction"} {
		t.Run(name, func(t *testing.T) {
			copyOwner := &session{t: owner.t, streamSecret: owner.streamSecret, transcriptHash: owner.transcriptHash, peerID: owner.peerID, dialerID: owner.dialerID}
			hello := h
			opener := true
			switch name {
			case "nonce":
				hello[streamNonceOff] ^= 1
			case "session-secret":
				copyOwner.streamSecret[0] ^= 1
			case "session-transcript":
				copyOwner.transcriptHash[0] ^= 1
			case "opener-role":
				copyOwner.dialerID = copyOwner.peerID
			case "direction":
				opener = false
			}
			st, err := copyOwner.newStream(out.conn, out.br, hello, opener)
			if err != nil {
				t.Fatal(err)
			}
			got, err := st.sendCS.appendFrame(nil, streamData, []byte("probe"))
			if err != nil {
				t.Fatal(err)
			}
			if bytes.Equal(got, ref) {
				t.Fatal("stream keys not separated")
			}
		})
	}
}

func TestStreamNonceCache(t *testing.T) {
	out, _ := streamPipe(t)
	s := out.owner
	nonce := [32]byte{1}
	if err := s.reserveStreamNonce(nonce); err != nil {
		t.Fatal(err)
	}
	if err := s.reserveStreamNonce(nonce); !errors.Is(err, errStreamReplay) {
		t.Fatal("duplicate pending nonce accepted")
	}
	s.releaseStreamNonce(nonce)
	if len(s.streamNonces) != 0 {
		t.Fatal("failed confirmation retained nonce")
	}
	if err := s.reserveStreamNonce(nonce); err != nil {
		t.Fatal(err)
	}
	s.streamNonces[nonce] = true
	s.releaseStreamNonce(nonce)
	if err := s.reserveStreamNonce(nonce); !errors.Is(err, errStreamReplay) {
		t.Fatal("authenticated nonce replay accepted")
	}
	for i := 0; len(s.streamNonces) < maxStreamNonces; i++ {
		var n [32]byte
		binary.BigEndian.PutUint64(n[:8], uint64(i))
		s.streamNonces[n] = true
	}
	if err := s.reserveStreamNonce([32]byte{255}); err == nil {
		t.Fatal("nonce cache exceeded bound")
	}
}

func TestStreamPeerHost(t *testing.T) {
	addr := func(ip string, port int) net.Addr { return &net.TCPAddr{IP: net.ParseIP(ip), Port: port} }
	if !sameStreamHost(addr("127.0.0.1", 1), addr("127.0.0.1", 2)) {
		t.Fatal("source port affected peer match")
	}
	if sameStreamHost(addr("127.0.0.1", 1), addr("127.0.0.2", 1)) {
		t.Fatal("different peer matched")
	}
	if sameStreamHost(addr("127.0.0.1", 1), addr("::1", 1)) {
		t.Fatal("different IP family matched")
	}
}

func TestStreamPendingOpenEndsWithSession(t *testing.T) {
	out, _ := streamPipe(t)
	s := out.owner
	s.remote, s.peerPort = "127.0.0.1:1", 1
	conn, peer := net.Pipe()
	defer peer.Close()
	dialed := make(chan struct{})
	s.t.dialContext = func(_ context.Context, _ string) (net.Conn, error) {
		close(dialed)
		return conn, nil
	}
	done := make(chan error, 1)
	go func() { _, err := s.OpenStream(context.Background(), 1); done <- err }()
	<-dialed
	_ = s.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrClosed) {
			t.Fatalf("pending OpenStream: %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("session left OpenStream blocked")
	}
	s.streamMu.Lock()
	remaining := len(s.streamConns)
	s.streamMu.Unlock()
	if remaining != 0 {
		t.Fatalf("session retained %d stream sockets", remaining)
	}
}
