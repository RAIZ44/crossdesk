package xfer

import (
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
)

const wireVersion = 1

type ReceiveOptions struct {
	Root       string
	MaxBytes   int64
	OnManifest func(m Manifest, topLevel []string)
	Progress   func(done, total int64)
}

type Result struct {
	Manifest Manifest
	Dir      string
	TopLevel []string
	PNG      []byte
}

// Send writes one version-1 bundle. Lengths and the trailer count use little
// endian, matching proto. It does not close w; the caller signals EOF after it
// returns. Cancellation closes w if it implements io.Closer, unblocking I/O.
func Send(ctx context.Context, w io.Writer, m Manifest, png []byte, localPaths []string, progress func(done, total int64)) error {
	stop := interrupt(ctx, w)
	defer stop()
	if err := ctx.Err(); err != nil {
		return err
	}
	m.Entries = append([]Entry(nil), m.Entries...)
	if err := validate(&m, runtime.GOOS); err != nil {
		return err
	}
	if int64(len(png)) != m.PNGSize {
		return errors.New("xfer: PNG size mismatch")
	}
	manifest, err := json.Marshal(m)
	if err != nil {
		return fmt.Errorf("xfer: encode manifest: %w", err)
	}
	if len(manifest) > MaxManifestBytes {
		return errors.New("xfer: manifest too large")
	}
	out := contextWriter{ctx, w}
	header := append([]byte("MSXF"), wireVersion)
	header = binary.LittleEndian.AppendUint32(header, uint32(len(manifest)))
	if err := writeAll(out, header); err != nil {
		return err
	}
	if err := writeAll(out, manifest); err != nil {
		return err
	}
	done := int64(0)
	counted := progressWriter{w: out, done: &done, total: m.TotalBytes, progress: progress}
	if progress != nil {
		progress(0, m.TotalBytes)
	}
	if err := writeAll(counted, png); err != nil {
		return err
	}
	buffer := make([]byte, 64<<10)
	for _, e := range m.Entries {
		if e.Dir {
			continue
		}
		f, err := source(e.Path, localPaths)
		if err != nil {
			return fmt.Errorf("xfer: open %q: %w", e.Path, err)
		}
		err = sendFile(ctx, counted, f, e.Size, buffer)
		closeErr := f.Close()
		if err != nil {
			return fmt.Errorf("xfer: send %q: %w", e.Path, err)
		}
		if closeErr != nil {
			return closeErr
		}
	}
	trailer := binary.LittleEndian.AppendUint64([]byte("DONE"), uint64(done))
	return writeAll(out, trailer)
}

func sendFile(ctx context.Context, w io.Writer, f *os.File, size int64, buffer []byte) error {
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != size {
		return errors.New("declared file size changed")
	}
	if _, err := io.CopyBuffer(w, io.LimitReader(contextReader{ctx, f}, size), buffer); err != nil {
		return err
	}
	pos, err := f.Seek(0, io.SeekCurrent)
	if err != nil || pos != size {
		return errors.New("file shorter than declared size")
	}
	var extra [1]byte
	n, err := f.Read(extra[:])
	if n != 0 || err != io.EOF {
		return errors.New("file longer than declared size")
	}
	info, err = f.Stat()
	if err != nil {
		return err
	}
	if info.Size() != size {
		return errors.New("declared file size changed")
	}
	return ctx.Err()
}

// Receive creates empty placeholders before publishing paths. All later opens
// stay confined by os.Root, even if another local process changes a directory.
// Any failure, including a bad trailer or extra bytes, removes the bundle.
func Receive(ctx context.Context, r io.Reader, opt ReceiveOptions) (result Result, err error) {
	stop := interrupt(ctx, r)
	defer stop()
	in := contextReader{ctx, r}
	var header [9]byte
	if _, err = io.ReadFull(in, header[:]); err != nil {
		return Result{}, err
	}
	if string(header[:4]) != "MSXF" || header[4] != wireVersion {
		return Result{}, errors.New("xfer: invalid magic or bundle version")
	}
	length := binary.LittleEndian.Uint32(header[5:])
	if length > MaxManifestBytes {
		return Result{}, errors.New("xfer: manifest too large")
	}
	manifest := make([]byte, int(length))
	if _, err = io.ReadFull(in, manifest); err != nil {
		return Result{}, err
	}
	m, err := decodeManifest(manifest)
	if err != nil {
		return Result{}, fmt.Errorf("xfer: decode manifest: %w", err)
	}
	if err = validate(&m, runtime.GOOS); err != nil {
		return Result{}, err
	}
	if opt.MaxBytes < 0 || m.TotalBytes > opt.MaxBytes {
		return Result{}, errors.New("xfer: bundle exceeds MaxBytes")
	}
	if uint64(m.PNGSize) > uint64(^uint(0)>>1) {
		return Result{}, errors.New("xfer: PNG exceeds addressable memory")
	}
	if opt.Root == "" {
		return Result{}, errors.New("xfer: empty receive root")
	}
	opt.Root, err = filepath.Abs(opt.Root)
	if err != nil {
		return Result{}, err
	}
	if err = os.MkdirAll(opt.Root, 0o700); err != nil {
		return Result{}, err
	}
	parent, err := os.OpenRoot(opt.Root)
	if err != nil {
		return Result{}, err
	}
	defer parent.Close()
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return Result{}, err
	}
	base := fmt.Sprintf("%s-%x-%016x", time.Now().UTC().Format("20060102T150405.000000000"), nonce, m.ID)
	if err = parent.Mkdir(base, 0o700); err != nil {
		return Result{}, err
	}
	dir := filepath.Join(opt.Root, base)
	defer func() {
		if err != nil {
			if cleanupErr := removeBundleInRoot(parent, base); cleanupErr != nil {
				err = errors.Join(err, fmt.Errorf("xfer: cleanup: %w", cleanupErr))
			}
		}
	}()
	created, err := parent.Lstat(base)
	if err != nil || !created.IsDir() {
		return Result{}, errors.New("xfer: bundle directory changed before open")
	}
	root, err := parent.OpenRoot(base)
	if err != nil {
		return Result{}, err
	}
	defer root.Close()
	opened, err := root.Stat(".")
	if err != nil || !os.SameFile(created, opened) {
		return Result{}, errors.New("xfer: bundle directory changed during open")
	}
	top := make([]string, 0)
	topSeen := make(map[string]bool)
	placeholders := make(map[string]os.FileInfo)
	for _, e := range m.Entries {
		if err = ctx.Err(); err != nil {
			return Result{}, err
		}
		name := filepath.FromSlash(e.Path)
		if e.Dir {
			err = root.MkdirAll(name, 0o700)
			if err == nil {
				placeholders[e.Path], err = root.Lstat(name)
			}
		} else {
			err = root.MkdirAll(filepath.Dir(name), 0o700)
			if err == nil {
				var f *os.File
				f, err = root.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
				if err == nil {
					placeholders[e.Path], err = f.Stat()
					err = errors.Join(err, f.Close())
				}
			}
		}
		if err != nil {
			return Result{}, err
		}
		base, _, _ := strings.Cut(e.Path, "/")
		if !topSeen[base] {
			topSeen[base] = true
			top = append(top, filepath.Join(dir, base))
		}
	}
	if opt.OnManifest != nil {
		// Give callbacks their own slices: mutating metadata cannot change the
		// paths or declared sizes used for the rest of the receive.
		copyManifest := m
		copyManifest.Entries = append([]Entry(nil), m.Entries...)
		copyManifest.RTF = append([]byte(nil), m.RTF...)
		opt.OnManifest(copyManifest, append([]string(nil), top...))
	}
	done := int64(0)
	if opt.Progress != nil {
		opt.Progress(0, m.TotalBytes)
	}
	png := make([]byte, 0)
	// Read incrementally: a malicious declared PNG size must not force a
	// huge allocation before the sender has supplied any data.
	buffer := make([]byte, 64<<10)
	remaining := m.PNGSize
	for remaining > 0 {
		n := int64(len(buffer))
		if remaining < n {
			n = remaining
		}
		if _, err = io.ReadFull(in, buffer[:n]); err != nil {
			return Result{}, err
		}
		png = append(png, buffer[:n]...)
		remaining -= n
		done += n
		if opt.Progress != nil {
			opt.Progress(done, m.TotalBytes)
		}
	}
	for _, e := range m.Entries {
		if e.Dir {
			continue
		}
		name := filepath.FromSlash(e.Path)
		var info os.FileInfo
		info, err = root.Lstat(name)
		if err != nil || !info.Mode().IsRegular() || !os.SameFile(info, placeholders[e.Path]) {
			return Result{}, errors.New("xfer: placeholder changed")
		}
		var f *os.File
		f, err = root.OpenFile(name, os.O_WRONLY|nonblockFlag, 0)
		if err != nil {
			return Result{}, err
		}
		info, err = f.Stat()
		if err == nil && (!info.Mode().IsRegular() || !os.SameFile(info, placeholders[e.Path])) {
			err = errors.New("xfer: placeholder changed during open")
		}
		if err == nil {
			err = f.Truncate(0)
		}
		if err == nil {
			writer := progressWriter{f, &done, m.TotalBytes, opt.Progress}
			var copied int64
			copied, err = io.CopyBuffer(writer, io.LimitReader(in, e.Size), buffer)
			if err == nil && copied != e.Size {
				err = errors.New("xfer: file shorter than declared size")
			}
		}
		if err == nil {
			// Delayed-allocation filesystems may report ENOSPC only at sync.
			err = f.Sync()
		}
		err = errors.Join(err, f.Close())
		if err != nil {
			return Result{}, err
		}
	}
	var trailer [12]byte
	if _, err = io.ReadFull(in, trailer[:]); err != nil {
		return Result{}, err
	}
	if string(trailer[:4]) != "DONE" || binary.LittleEndian.Uint64(trailer[4:]) != uint64(m.TotalBytes) {
		return Result{}, errors.New("xfer: invalid bundle trailer or byte count")
	}
	var extra [1]byte
	if _, err = io.ReadFull(in, extra[:]); err != io.EOF {
		if err == nil {
			err = errors.New("xfer: extra bytes after bundle")
		}
		return Result{}, err
	}
	err = nil
	// Files first, then deepest directories: a manifest may list parents
	// after children, and received directory permissions may deny traversal.
	order := make([]int, len(m.Entries))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(i, j int) bool {
		a, b := m.Entries[order[i]], m.Entries[order[j]]
		if a.Dir != b.Dir {
			return !a.Dir
		}
		return strings.Count(a.Path, "/") > strings.Count(b.Path, "/")
	})
	for _, index := range order {
		e := m.Entries[index]
		name := filepath.FromSlash(e.Path)
		var info os.FileInfo
		info, err = root.Lstat(name)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !os.SameFile(info, placeholders[e.Path]) {
			return Result{}, errors.New("xfer: placeholder changed before applying metadata")
		}
		if err = root.Chtimes(name, time.Unix(0, e.ModTime), time.Unix(0, e.ModTime)); err != nil {
			return Result{}, err
		}
		if err = root.Chmod(name, os.FileMode(e.Mode&0o777)); err != nil {
			return Result{}, err
		}
	}
	if err = ctx.Err(); err != nil {
		return Result{}, err
	}
	return Result{m, dir, top, png}, nil
}

func interrupt(ctx context.Context, value any) func() bool {
	return context.AfterFunc(ctx, func() {
		if closer, ok := value.(io.Closer); ok {
			_ = closer.Close()
		}
	})
}

type contextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r contextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}

type contextWriter struct {
	ctx context.Context
	w   io.Writer
}

func (w contextWriter) Write(p []byte) (int, error) {
	if err := w.ctx.Err(); err != nil {
		return 0, err
	}
	return w.w.Write(p)
}

type progressWriter struct {
	w        io.Writer
	done     *int64
	total    int64
	progress func(int64, int64)
}

func (w progressWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	*w.done += int64(n)
	if w.progress != nil && n > 0 {
		w.progress(*w.done, w.total)
	}
	return n, err
}

func writeAll(w io.Writer, p []byte) error {
	for len(p) > 0 {
		n, err := w.Write(p)
		if err != nil {
			return err
		}
		if n <= 0 || n > len(p) {
			return io.ErrShortWrite
		}
		p = p[n:]
	}
	return nil
}
