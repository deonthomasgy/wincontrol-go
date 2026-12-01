package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/des"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"io"
	"math/bits"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// The SSH address and login reach both the loopback RFB listener and the
// optional Linux desktop services. Only these two fields enter SSH arguments.
var sshHostName = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9._-]*$")
var sshLogin = regexp.MustCompile("^[A-Za-z0-9_][A-Za-z0-9._-]*[$]?$")

func (c rdpConfig) vncOptions() (rdpOptions, error) {
	o := rdpOptions{host: c.host, user: c.user, password: c.password, vncPort: c.vncPort}
	if h, p, err := net.SplitHostPort(c.host); err == nil {
		n, err := strconv.Atoi(p)
		if err != nil || n < 1 || n > 65535 {
			return o, errors.New("invalid SSH port")
		}
		o.host, o.port = h, n
	}
	if !sshHostName.MatchString(o.host) && net.ParseIP(o.host) == nil {
		return o, errors.New("enter an SSH hostname or address, optionally with :port")
	}
	if !sshLogin.MatchString(o.user) {
		return o, errors.New("enter a valid SSH username")
	}
	if o.vncPort == 0 {
		o.vncPort = 5900
	}
	if o.vncPort < 1 || o.vncPort > 65535 {
		return o, errors.New("invalid VNC port")
	}
	if c.size != "" {
		var s desktopResolution
		if _, err := fmt.Sscanf(c.size, "%dx%d", &s.Width, &s.Height); err != nil || !s.valid() {
			return o, errors.New("invalid VNC desktop size")
		}
		o.width, o.height = s.Width, s.Height
	}
	return o, nil
}

type vncEngine struct {
	ctx     context.Context
	cancel  context.CancelFunc
	opts    rdpOptions
	cmd     *exec.Cmd
	stderr  bytes.Buffer // read only after Wait
	reader  *bufio.Reader
	writer  *os.File
	writeMu sync.Mutex // update requests and input share the pipe
	err     error      // owned by the connection loop
	buttons byte       // guarded by the session input lock

	viewers       map[*pixelViewer]struct{} // guarded by frameMu
	frameMu       sync.RWMutex
	width, height int
	frame         []byte
	seq           uint64
	hasPixels     bool
	scratch       []byte // only the reader touches this
}

func newVNC(ctx context.Context, o rdpOptions) *vncEngine {
	ctx, cancel := context.WithCancel(ctx)
	return &vncEngine{ctx: ctx, cancel: cancel, opts: o}
}

func (e *vncEngine) ssh(ctx context.Context, options []string, command ...string) *exec.Cmd {
	args := []string{"-T", "-a", "-x", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oConnectTimeout=8", "-oServerAliveInterval=10", "-oServerAliveCountMax=2", "-oClearAllForwardings=yes", "-oPermitLocalCommand=no", "-l", e.opts.user}
	if e.opts.port != 0 {
		args = append(args, "-p", strconv.Itoa(e.opts.port))
	}
	args = append(args, options...)
	args = append(args, "--", e.opts.host)
	return exec.CommandContext(ctx, "ssh", append(args, command...)...)
}

func (e *vncEngine) connect() bool {
	// Bound the entire handshake, including a listener that accepts and then stalls.
	timer := time.AfterFunc(25*time.Second, e.cancel)
	defer timer.Stop()
	e.err = e.start()
	return e.err == nil && e.ctx.Err() == nil
}

func (e *vncEngine) start() error {
	cmd := e.ssh(e.ctx, []string{"-C", "-W", fmt.Sprintf("127.0.0.1:%d", e.opts.vncPort)})
	cmd.Stderr = &e.stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := cmd.StdoutPipe()
	if err != nil {
		in.Close()
		return err
	}
	if err = cmd.Start(); err != nil {
		in.Close()
		out.Close()
		return err
	}
	e.cmd = cmd
	e.writer = in.(*os.File)
	e.reader = bufio.NewReaderSize(out, 64<<10)
	if err = e.handshake(); err != nil {
		return err
	}
	// Wait for actual pixels so callers can capture immediately after connect.
	for !e.hasPixels {
		if err = e.message(); err != nil {
			return err
		}
	}
	if e.opts.width != 0 && (e.width != e.opts.width || e.height != e.opts.height) {
		if !e.resize(e.opts.width, e.opts.height) {
			return fmt.Errorf("%w: Linux display does not offer %dx%d", errVNCSettings, e.opts.width, e.opts.height)
		}
		for e.width != e.opts.width || e.height != e.opts.height || !e.hasPixels {
			if err = e.message(); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *vncEngine) loop() {
	for e.ctx.Err() == nil {
		if e.err = e.message(); e.err != nil {
			return
		}
	}
}
func (e *vncEngine) stop()  { e.cancel() }
func (e *vncEngine) close() { e.cancel() }

var errVNCSettings = errors.New("VNC settings")

func (e *vncEngine) end(connected bool, _ rdpOptions) (error, bool) {
	e.cancel()
	if e.cmd != nil {
		e.cmd.Wait()
		if msg := strings.TrimSpace(e.stderr.String()); msg != "" && !connected && (errors.Is(e.err, io.EOF) || errors.Is(e.err, io.ErrUnexpectedEOF)) {
			retry := !strings.Contains(msg, "Permission denied") && !strings.Contains(msg, "Host key verification failed")
			return fmt.Errorf("SSH to %s: %s", e.opts.host, msg), retry
		}
	}
	if e.err == nil {
		return errors.New("VNC connection closed"), true
	}
	return fmt.Errorf("VNC on %s: %w", e.opts.host, e.err), !errors.Is(e.err, errVNCSettings) && !errors.Is(e.err, exec.ErrNotFound)
}

func (e *vncEngine) send(data []byte) error {
	e.writeMu.Lock()
	defer e.writeMu.Unlock()
	if err := e.ctx.Err(); err != nil {
		return err
	}
	e.writer.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := e.writer.Write(data)
	if err != nil {
		e.cancel()
	}
	return err
}

func (e *vncEngine) read(data []byte) error { _, err := io.ReadFull(e.reader, data); return err }

var be = binary.BigEndian

func (e *vncEngine) handshake() error {
	var version [12]byte
	if err := e.read(version[:]); err != nil {
		return err
	}
	var minor int
	switch string(version[:]) {
	case "RFB 003.003\n":
		minor = 3
	case "RFB 003.007\n":
		minor = 7
	case "RFB 003.008\n":
		minor = 8
	default:
		return fmt.Errorf("%w: unsupported RFB version %q", errVNCSettings, version)
	}
	if err := e.send(version[:]); err != nil {
		return err
	}
	if err := e.authenticate(minor); err != nil {
		return err
	}
	if err := e.send([]byte{1}); err != nil {
		return err
	} // share the session
	var init [24]byte
	if err := e.read(init[:]); err != nil {
		return err
	}
	if err := e.discard(be.Uint32(init[20:])); err != nil {
		return err
	}
	if err := e.setSize(int(be.Uint16(init[:])), int(be.Uint16(init[2:]))); err != nil {
		return err
	}
	// Request little-endian BGRX, raw rectangles, and DesktopSize (-223).
	if err := e.send([]byte{0, 0, 0, 0, 32, 24, 0, 1, 0, 255, 0, 255, 0, 255, 16, 8, 0, 0, 0, 0}); err != nil {
		return err
	}
	if err := e.send([]byte{2, 0, 0, 2, 0, 0, 0, 0, 255, 255, 255, 33}); err != nil {
		return err
	}
	return e.request(false)
}

func (e *vncEngine) authenticate(minor int) error {
	var security byte
	if minor == 3 {
		var word [4]byte
		if err := e.read(word[:]); err != nil {
			return err
		}
		switch be.Uint32(word[:]) {
		case 1, 2:
			security = word[3]
		default:
			return fmt.Errorf("%w: VNC server refused or requires unsupported authentication", errVNCSettings)
		}
	} else {
		n, err := e.reader.ReadByte()
		if err != nil {
			return err
		}
		types := make([]byte, n)
		if err = e.read(types); err != nil {
			return err
		}
		switch {
		case e.opts.password != "" && bytes.IndexByte(types, 2) >= 0:
			security = 2
		case bytes.IndexByte(types, 1) >= 0:
			security = 1
		case bytes.IndexByte(types, 2) >= 0:
			return fmt.Errorf("%w: enter the VNC password", errVNCSettings)
		default:
			return fmt.Errorf("%w: no supported VNC authentication method", errVNCSettings)
		}
		if err = e.send([]byte{security}); err != nil {
			return err
		}
	}
	if security == 2 {
		if e.opts.password == "" {
			return fmt.Errorf("%w: enter the VNC password", errVNCSettings)
		}
		var challenge [16]byte
		if err := e.read(challenge[:]); err != nil {
			return err
		}
		var key [8]byte
		copy(key[:], e.opts.password)
		for i := range key {
			key[i] = bits.Reverse8(key[i])
		}
		cipher, _ := des.NewCipher(key[:])
		cipher.Encrypt(challenge[:8], challenge[:8])
		cipher.Encrypt(challenge[8:], challenge[8:])
		if err := e.send(challenge[:]); err != nil {
			return err
		}
	}
	if security == 2 || minor == 8 {
		var result [4]byte
		if err := e.read(result[:]); err != nil {
			return err
		}
		if be.Uint32(result[:]) != 0 {
			return fmt.Errorf("%w: VNC authentication rejected", errVNCSettings)
		}
	}
	return nil
}

func (e *vncEngine) discard(n uint32) error {
	if n > 16<<20 {
		return errors.New("VNC message too large")
	}
	_, err := io.CopyN(io.Discard, e.reader, int64(n))
	return err
}

func (e *vncEngine) setSize(w, h int) error {
	if w < 1 || h < 1 || w > 8192 || h > 8192 {
		return fmt.Errorf("unsupported VNC desktop size %dx%d", w, h)
	}
	e.frameMu.Lock()
	defer e.frameMu.Unlock()
	e.width, e.height = w, h
	e.frame = make([]byte, w*h*4)
	e.hasPixels = false
	for viewer := range e.viewers {
		viewer.dirty = image.Rect(0, 0, w, h)
	}
	return nil
}

func (e *vncEngine) request(incremental bool) error {
	data := []byte{3, 0, 0, 0, 0, 0, 0, 0, 0, 0}
	if incremental {
		data[1] = 1
	}
	be.PutUint16(data[6:], uint16(e.width))
	be.PutUint16(data[8:], uint16(e.height))
	return e.send(data)
}

func (e *vncEngine) message() error {
	kind, err := e.reader.ReadByte()
	if err != nil {
		return err
	}
	switch kind {
	case 0:
		var update [3]byte
		if err := e.read(update[:]); err != nil {
			return err
		}
		full := false
		for range int(be.Uint16(update[1:])) {
			var rect [12]byte
			if err := e.read(rect[:]); err != nil {
				return err
			}
			x, y := int(be.Uint16(rect[:])), int(be.Uint16(rect[2:]))
			w, h := int(be.Uint16(rect[4:])), int(be.Uint16(rect[6:]))
			switch int32(be.Uint32(rect[8:])) {
			case -223:
				if err := e.setSize(w, h); err != nil {
					return err
				}
				full = true
			case 0:
				if x+w > e.width || y+h > e.height {
					return errors.New("VNC rectangle outside desktop")
				}
				if w == 0 || h == 0 {
					continue
				}
				n := w * h * 4
				if cap(e.scratch) < n {
					e.scratch = make([]byte, n)
				}
				pixels := e.scratch[:n]
				if err := e.read(pixels); err != nil {
					return err
				}
				e.frameMu.Lock()
				for row := 0; row < h; row++ {
					dst := ((y+row)*e.width + x) * 4
					copy(e.frame[dst:dst+w*4], pixels[row*w*4:(row+1)*w*4])
				}
				for viewer := range e.viewers {
					viewer.dirty = viewer.dirty.Union(image.Rect(x, y, x+w, y+h))
				}
				e.hasPixels = true
				e.seq++
				e.frameMu.Unlock()
			default:
				return errors.New("unrequested VNC encoding")
			}
		}
		return e.request(!full)
	case 1: // colour map (unused for true colour)
		var h [5]byte
		if err := e.read(h[:]); err != nil {
			return err
		}
		return e.discard(uint32(be.Uint16(h[3:])) * 6)
	case 2:
		return nil // bell
	case 3: // server clipboard
		var h [7]byte
		if err := e.read(h[:]); err != nil {
			return err
		}
		return e.discard(be.Uint32(h[3:]))
	default:
		return fmt.Errorf("unexpected VNC message %d", kind)
	}
}

func (e *vncEngine) size() (int, int, bool) {
	e.frameMu.RLock()
	defer e.frameMu.RUnlock()
	return e.width, e.height, e.ctx.Err() == nil
}
func (e *vncEngine) sequence() (uint64, bool) {
	e.frameMu.RLock()
	defer e.frameMu.RUnlock()
	return e.seq, e.ctx.Err() == nil
}
func (e *vncEngine) snapshot(dst []byte, _ bool) ([]byte, int, int, uint64, bool) {
	e.frameMu.RLock()
	defer e.frameMu.RUnlock()
	if !e.hasPixels || e.ctx.Err() != nil {
		return dst, 0, 0, 0, false
	}
	return append(dst[:0], e.frame...), e.width, e.height, e.seq, true
}
