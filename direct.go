package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/jpeg"
	"image/png"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf16"

	"golang.org/x/image/draw"
)

// Direct mode: wincontrol holds the RDP or VNC connection. The connection lives in
// the stream service; other commands reach it through the service's API.

type rdpOptions struct {
	vncPort int // nonzero for VNC over SSH

	host          string
	port          int
	user, domain  string
	password      string
	width, height int
	configPath    string
	uploadPath    string
	trustChanged  bool
}

type rdpFailureInfo struct {
	code               uint32
	name               string
	errorInfo          uint32
	certificateChanged bool
}

// One desktop connection attempt and, once connected, the connection.
type desktopEngine interface {
	connect() bool
	loop()
	stop()
	close()
	end(bool, rdpOptions) (error, bool)
	sequence() (uint64, bool)
	size() (int, int, bool)
	resize(width, height int) bool
	// Copies the screen as BGRX rows into dst, which grows as needed, with
	// the mouse pointer drawn in when cursor is set.
	snapshot(dst []byte, cursor bool) ([]byte, int, int, uint64, bool)
	mouse(flags uint16, x, y int) bool
	sendKey(name string, modifiers []uint32) error
	typeRune(r rune) error
}

// FreeRDP uses physical scancodes and UTF-16 for text.
type rdpKeyboard interface {
	key(down bool, scancode uint32) bool
	unicode(down bool, code uint16) bool
	pause() bool
	capsLock() bool
	// Notes a Caps Lock press, for servers that do not report their lights.
	toggleCaps()
}

// Reports whether this configuration connects directly.
func (c rdpConfig) direct() bool {
	return directMode(c.mode)
}

func (c rdpConfig) directOptions(trust bool) (rdpOptions, error) {
	if c.mode == "vnc" {
		return c.vncOptions()
	}
	o := rdpOptions{host: c.host, port: 3389, user: c.user, domain: c.domain, password: c.password, width: 1536, height: 960, trustChanged: trust}
	if h, p, ok := strings.Cut(c.host, ":"); ok && !strings.Contains(p, ":") {
		port, err := strconv.Atoi(p)
		if err != nil || port < 1 || port > 65535 {
			return o, fmt.Errorf("RDP host %q has an invalid port", c.host)
		}
		o.host, o.port = h, port
	}
	if o.host == "" {
		return o, fmt.Errorf("RDP host %q has no host name", c.host)
	}
	if c.size != "" {
		if _, err := fmt.Sscanf(c.size, "%dx%d", &o.width, &o.height); err != nil {
			return o, fmt.Errorf("RDP size %q must be WIDTHxHEIGHT", c.size)
		}
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return o, err
	}
	o.configPath = filepath.Join(dir, "wincontrol", "freerdp")
	if err := os.MkdirAll(o.configPath, 0o700); err != nil {
		return o, err
	}
	return o, nil
}

var errNotConnected = errors.New("remote desktop is not connected")
var errSessionTaken = errors.New("another connection took over the Windows session")

type directSession struct {
	profile string // immutable for all reconnects
	ctx     context.Context
	// Guards the fields below it.
	mu        sync.Mutex
	engine    desktopEngine // the current attempt or connection
	connected bool
	problem   string // why there is no connection, when there is none
	waiting   bool   // no retry is coming: only a reconnect request connects
	// The last attempt failed on a changed certificate.
	certificateChanged bool
	sessionTaken       bool
	host               string
	user               string
	target             rdpTarget
	resolution         resolutionPreference
	uploadDir          string
	// A reconnect asked for: whether to trust a changed certificate, and who
	// waits for the outcome.
	trustNext bool
	replies   []chan error
	wake      chan struct{}
	done      chan struct{}

	// Holds a token while one input runs. Guards the pointer state below it.
	input   chan struct{}
	x, y    int
	placed  bool // x, y are where the pointer is
	pressed map[int]bool
}

func startDirect(ctx context.Context, profile string) *directSession {
	d := &directSession{ctx: ctx, profile: profile, problem: "connecting to the desktop", wake: make(chan struct{}, 1), done: make(chan struct{}), input: make(chan struct{}, 1), pressed: make(map[int]bool)}
	go d.run()
	context.AfterFunc(ctx, func() {
		d.mu.Lock()
		e := d.engine
		d.mu.Unlock()
		if e != nil {
			e.stop()
		}
		d.signal()
	})
	return d
}

func (d *directSession) signal() {
	select {
	case d.wake <- struct{}{}:
	default:
	}
}

// Waits until a reconnect is asked for or, with a positive delay, until it
// passes. Reports false when the service stops.
func (d *directSession) wait(delay time.Duration) bool {
	var timeout <-chan time.Time
	if delay > 0 {
		timer := time.NewTimer(delay)
		defer timer.Stop()
		timeout = timer.C
	}
	for {
		d.mu.Lock()
		pending := len(d.replies) > 0
		d.mu.Unlock()
		if pending || d.ctx.Err() != nil {
			return d.ctx.Err() == nil
		}
		select {
		case <-d.wake:
		case <-timeout:
			return true
		case <-d.ctx.Done():
			return false
		}
	}
}

// Keeps Windows connected. A connection that ends is made again, waiting
// longer after each failure, unless retrying cannot help or could lock the
// account: then it waits for a reconnect request.
func (d *directSession) run() {
	defer close(d.done)
	// FreeRDP runs each connection on this thread.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	delay := time.Second
	for d.ctx.Err() == nil {
		started := time.Now()
		connected, err, retry := d.attempt()
		if d.ctx.Err() != nil {
			return
		}
		if connected && time.Since(started) > 10*time.Second {
			delay = time.Second
		}
		problem := "Remote desktop is not connected"
		if err != nil {
			problem = err.Error()
		}
		if retry && err != nil {
			log.Printf("Desktop: %s; trying again in %s", problem, delay)
		} else if err != nil {
			log.Printf("Desktop: %s; waiting for a reconnect", problem)
		}
		d.mu.Lock()
		d.problem, d.waiting = problem, !retry
		d.certificateChanged = errors.Is(err, errCertificateChanged)
		d.sessionTaken = errors.Is(err, errSessionTaken)
		d.mu.Unlock()
		if !retry {
			d.wait(0)
			continue
		}
		if !d.wait(delay) {
			return
		}
		delay = min(2*delay, 30*time.Second)
	}
}

// Connects once and stays connected until the connection ends.
func (d *directSession) attempt() (connected bool, err error, retry bool) {
	d.mu.Lock()
	replies, trust := d.replies, d.trustNext
	d.replies, d.trustNext, d.waiting = nil, false, false
	d.mu.Unlock()
	answer := func(err error) {
		for _, reply := range replies {
			reply <- err
		}
		replies = nil
	}
	config, err := loadRDPConfigFor(d.profile)
	if err == nil {
		if problem := config.missing(); problem != "" {
			err = errors.New(problem)
		}
	}
	var options rdpOptions
	if err == nil {
		options, err = config.directOptions(trust)
	}
	if err != nil {
		answer(err)
		return false, err, false
	}
	target := config.target()
	d.mu.Lock()
	preference := d.resolution
	d.mu.Unlock()
	if preference.target == target && preference.size.Width != 0 {
		options.width, options.height = preference.size.Width, preference.size.Height
	}
	uploadDir, uploadErr := os.MkdirTemp("", "wincontrol-upload-")
	if uploadErr == nil {
		defer os.RemoveAll(uploadDir)
		uploadErr = os.Mkdir(filepath.Join(uploadDir, "files"), 0o700)
	}
	if uploadErr == nil {
		options.uploadPath = filepath.Join(uploadDir, "files")
	} else {
		log.Printf("Desktop: uploads unavailable: %v", uploadErr)
		uploadDir = ""
	}
	var engine desktopEngine
	if options.vncPort != 0 {
		engine = newVNC(d.ctx, options)
	} else {
		engine, err = openRDP(options)
	}
	if err != nil {
		answer(err)
		return false, err, true
	}
	d.mu.Lock()
	if d.ctx.Err() != nil {
		d.mu.Unlock()
		engine.close()
		answer(d.ctx.Err())
		return false, d.ctx.Err(), false
	}
	d.engine, d.host, d.user, d.target = engine, options.host, options.user, target
	d.uploadDir = uploadDir
	d.mu.Unlock()
	log.Printf("Desktop: connecting to %s as %s", config.host, config.user)
	connected = engine.connect()
	if connected {
		d.mu.Lock()
		// A reconnect asked for during the attempt replaces it.
		superseded := len(d.replies) > 0 || d.ctx.Err() != nil
		d.connected, d.problem = !superseded, ""
		d.mu.Unlock()
		if superseded {
			engine.stop()
		} else {
			log.Printf("Desktop: connected to %s", config.host)
		}
		answer(nil)
		engine.loop()
	}
	err, retry = engine.end(connected, options)
	d.mu.Lock()
	d.engine, d.connected = nil, false
	d.uploadDir = ""
	superseded := len(d.replies) > 0
	if superseded && !connected {
		// Whoever asked for this attempt now waits for the next one.
		d.replies = append(replies, d.replies...)
		replies = nil
	}
	d.mu.Unlock()
	engine.close()
	d.input <- struct{}{}
	d.placed = false
	clear(d.pressed)
	<-d.input
	if superseded {
		// A reconnect asked for ended it; the next attempt starts at once.
		answer(nil)
		return connected, nil, true
	}
	answer(err)
	return connected, err, retry
}

// Explains why a connection failed or ended, and whether trying again could
// help.
func describeRDPEnd(info rdpFailureInfo, connected bool, o rdpOptions) (error, bool) {
	if info.certificateChanged {
		return fmt.Errorf("%w: %s presented a different certificate than the one trusted before", errCertificateChanged, o.host), false
	}
	name := strings.TrimPrefix(info.name, "FREERDP_ERROR_")
	switch name {
	case "ERRCONNECT_LOGON_FAILURE", "ERRCONNECT_WRONG_PASSWORD", "ERRCONNECT_AUTHENTICATION_FAILED", "ERRCONNECT_NO_OR_MISSING_CREDENTIALS",
		"ERRCONNECT_ACCESS_DENIED", "ERRCONNECT_CLIENT_REVOKED":
		return errors.New("Windows rejected the user name or password"), false
	case "ERRCONNECT_ACCOUNT_LOCKED_OUT":
		return errors.New("the Windows account is locked out"), false
	case "ERRCONNECT_ACCOUNT_DISABLED", "ERRCONNECT_ACCOUNT_EXPIRED", "ERRCONNECT_PASSWORD_EXPIRED",
		"ERRCONNECT_PASSWORD_CERTAINLY_EXPIRED", "ERRCONNECT_PASSWORD_MUST_CHANGE", "ERRCONNECT_ACCOUNT_RESTRICTION",
		"ERRCONNECT_LOGON_TYPE_NOT_GRANTED", "ERRCONNECT_INSUFFICIENT_PRIVILEGES":
		return fmt.Errorf("Windows refused the logon (%s)", strings.ToLower(strings.TrimPrefix(name, "ERRCONNECT_"))), false
	case "ERRCONNECT_DNS_NAME_NOT_FOUND":
		return fmt.Errorf("cannot find RDP host %s", o.host), true
	case "ERRCONNECT_CONNECT_FAILED", "ERRCONNECT_CONNECT_TRANSPORT_FAILED", "ERRCONNECT_TLS_CONNECT_FAILED":
		if !connected {
			return fmt.Errorf("cannot reach RDP host %s:%d", o.host, o.port), true
		}
	}
	if connected {
		switch info.errorInfo {
		case 0x5: // ERRINFO_DISCONNECTED_BY_OTHERCONNECTION
			return errSessionTaken, false
		case 0x1, 0xB: // ERRINFO_RPC_INITIATED_DISCONNECT(_BYUSER)
			return errors.New("the Windows session was disconnected from Windows"), false
		case 0x2, 0xC: // ERRINFO_RPC_INITIATED_LOGOFF, ERRINFO_LOGOFF_BY_USER
			// Also what a restart of Windows sends. Connecting again signs in
			// afresh, and cannot lock the account.
			return errors.New("the Windows session was signed out"), true
		case 0:
			return errors.New("the connection to Windows ended"), true
		}
		return fmt.Errorf("Windows ended the connection (error info 0x%x)", info.errorInfo), true
	}
	if name == "" || name == "ERRCONNECT_SUCCESS" {
		return fmt.Errorf("could not connect to %s:%d", o.host, o.port), true
	}
	return fmt.Errorf("could not connect to %s:%d (%s)", o.host, o.port, strings.ToLower(name)), true
}

// Starts the connection again and waits for the outcome.
func (d *directSession) reconnect(ctx context.Context, trust bool) error {
	return d.reconnectAtResolution(ctx, trust, nil)
}

func (d *directSession) reconnectAtResolution(ctx context.Context, trust bool, preference *resolutionPreference) error {
	reply := make(chan error, 1)
	d.mu.Lock()
	if d.ctx.Err() != nil {
		d.mu.Unlock()
		return d.ctx.Err()
	}
	previous := d.resolution
	if preference != nil {
		d.resolution = *preference
	}
	d.replies = append(d.replies, reply)
	d.trustNext = d.trustNext || trust
	e := d.engine
	d.mu.Unlock()
	if e != nil {
		e.stop()
	}
	d.signal()
	var err error
	select {
	case err = <-reply:
	case <-ctx.Done():
		err = ctx.Err()
	case <-d.ctx.Done():
		err = d.ctx.Err()
	}
	if err == nil && preference != nil {
		width, height, ok := d.size()
		switch {
		case !ok:
			err = errNotConnected
		case (desktopResolution{width, height}) != preference.size:
			err = fmt.Errorf("Desktop connected at %d × %d", width, height)
		}
	}
	if err != nil && preference != nil {
		d.mu.Lock()
		if d.resolution == *preference {
			d.resolution = previous
		}
		d.mu.Unlock()
	}
	return err
}

type directState struct {
	Protocol  string `json:"protocol"`
	Connected bool   `json:"connected"`
	Problem   string `json:"problem,omitempty"`
	// No retry is coming; only a reconnect connects.
	Waiting bool `json:"waiting,omitempty"`
	// The problem is a changed certificate.
	CertificateChanged bool   `json:"certificateChanged,omitempty"`
	SessionTaken       bool   `json:"sessionTaken,omitempty"`
	Host               string `json:"host,omitempty"`
	User               string `json:"user,omitempty"`
	Width              int    `json:"width,omitempty"`
	Height             int    `json:"height,omitempty"`
}

func (d *directSession) state() directState {
	d.mu.Lock()
	s := directState{
		Connected: d.connected, Problem: d.problem, Waiting: d.waiting && !d.connected,
		CertificateChanged: d.certificateChanged && !d.connected, SessionTaken: d.sessionTaken && !d.connected,
		Host: d.host, User: d.user,
	}
	s.Protocol = "rdp"
	if d.target.mode == "vnc" {
		s.Protocol = "vnc"
	}
	e := d.engine
	d.mu.Unlock()
	if s.Connected && e != nil {
		s.Width, s.Height, _ = e.size()
	}
	if s.Connected {
		s.Problem = ""
	}
	return s
}

// The connection, while connected.
func (d *directSession) current() desktopEngine {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.connected {
		return nil
	}
	return d.engine
}

func (d *directSession) size() (int, int, bool) {
	e := d.current()
	if e == nil {
		return 0, 0, false
	}
	return e.size()
}

// Copies the screen as BGRX rows into dst, which grows as needed.
func (d *directSession) snapshot(dst []byte, cursor bool) ([]byte, int, int, uint64, bool) {
	e := d.current()
	if e == nil {
		return dst, 0, 0, 0, false
	}
	return e.snapshot(dst, cursor)
}

// Writes raw BGRX frames of the given size at the given rate until the
// connection ends, the desktop changes size, or writing fails. Unless every
// is set, a frame is written only when the screen changed, and four times a
// second while it is still.
func (d *directSession) feed(ctx context.Context, out io.Writer, width, height, fps int, every bool) error {
	ticker := time.NewTicker(time.Second / time.Duration(fps))
	defer ticker.Stop()
	var frame []byte
	var last uint64
	var lastWrite time.Time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
		e := d.current()
		if e == nil {
			return errNotConnected
		}
		if !every && !lastWrite.IsZero() && time.Since(lastWrite) < 250*time.Millisecond {
			if sequence, ok := e.sequence(); ok && sequence == last {
				continue
			}
		}
		var w, h int
		var ok bool
		// Video shows the pointer, as X11 capture did.
		frame, w, h, last, ok = e.snapshot(frame, true)
		if !ok {
			return errNotConnected
		}
		if w != width || h != height {
			return errDesktopResized
		}
		if _, err := out.Write(frame); err != nil {
			return err
		}
		lastWrite = time.Now()
	}
}

// Encodes the screen as jpeg, png, or webp.
// A width above zero scales a larger desktop down to it, keeping its shape.
func (d *directSession) screenshot(ctx context.Context, format string, width int) ([]byte, error) {
	frame, w, h, _, ok := d.snapshot(nil, false)
	if !ok {
		return nil, errNotConnected
	}
	for i := 0; i < len(frame); i += 4 {
		frame[i], frame[i+2], frame[i+3] = frame[i+2], frame[i], 0xff
	}
	picture := &image.RGBA{Pix: frame, Stride: w * 4, Rect: image.Rect(0, 0, w, h)}
	if width > 0 && width < w {
		small := image.NewRGBA(image.Rect(0, 0, width, max(1, (h*width+w/2)/w)))
		draw.BiLinear.Scale(small, small.Rect, picture, picture.Rect, draw.Src, nil)
		picture = small
	}
	var out bytes.Buffer
	switch format {
	case "jpeg":
		if err := jpeg.Encode(&out, picture, &jpeg.Options{Quality: 92}); err != nil {
			return nil, err
		}
	case "png", "webp":
		encoder := png.Encoder{CompressionLevel: png.BestSpeed}
		if err := encoder.Encode(&out, picture); err != nil {
			return nil, err
		}
		if format == "webp" {
			cmd := exec.CommandContext(ctx, "magick", "png:-", "-define", "webp:lossless=true", "-define", "webp:exact=true", "-quality", "60", "webp:-")
			cmd.Stdin = &out
			webp, err := cmd.Output()
			if err != nil {
				return nil, fmt.Errorf("encode WebP with ImageMagick: %w", err)
			}
			return webp, nil
		}
	default:
		return nil, fmt.Errorf("unsupported screenshot format %q", format)
	}
	return out.Bytes(), nil
}

// RDP pointer flags.
const (
	ptrMove   = 0x0800
	ptrDown   = 0x8000
	ptrLeft   = 0x1000
	ptrRight  = 0x2000
	ptrMiddle = 0x4000
)

// X button numbers, as the viewer and xdotool use them.
func buttonFlag(button int) uint16 {
	switch button {
	case 1:
		return ptrLeft
	case 2:
		return ptrMiddle
	case 3:
		return ptrRight
	}
	return 0
}

// Takes the input token, unless ctx ends first.
func (d *directSession) lockInput(ctx context.Context) error {
	select {
	case d.input <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-d.input
			return err
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (d *directSession) unlockInput() {
	<-d.input
}

// The input methods below require the input token.

func (d *directSession) mouse(flags uint16, x, y int) error {
	e := d.current()
	if e == nil || !e.mouse(flags, x, y) {
		return errNotConnected
	}
	return nil
}

// Moves the pointer. A smooth move glides from where the pointer is, the
// way a hand moves a mouse: it starts and stops gently and bows slightly off
// the straight line, taking longer for a longer trip, up to 0.4 seconds.
func (d *directSession) moveTo(ctx context.Context, x, y, width, height int, smooth bool) error {
	if smooth && d.placed {
		dx, dy := x-d.x, y-d.y
		wide, tall := max(dx, -dx), max(dy, -dy)
		far := tall + wide/2
		if wide > tall {
			far = wide + tall/2
		}
		if far >= 16 {
			steps := min((60+far/2)/8, 50)
			for i := 1; i < steps; i++ {
				ease := i * i * (3*steps - 2*i)
				bow := 4 * i * (steps - i)
				px := d.x + dx*ease/(steps*steps*steps) - dy*bow/(16*steps*steps)
				py := d.y + dy*ease/(steps*steps*steps) + dx*bow/(16*steps*steps)
				px, py = min(max(px, 0), width-1), min(max(py, 0), height-1)
				if err := d.mouse(ptrMove, px, py); err != nil {
					return err
				}
				if err := pause(ctx, 8*time.Millisecond); err != nil {
					return err
				}
			}
		}
	}
	if err := d.mouse(ptrMove, x, y); err != nil {
		return err
	}
	d.x, d.y, d.placed = x, y, true
	return nil
}

func (d *directSession) press(button int, down bool) error {
	flags := buttonFlag(button)
	if down {
		flags |= ptrDown
	}
	if err := d.mouse(flags, d.x, d.y); err != nil {
		return err
	}
	if down {
		d.pressed[button] = true
	} else {
		delete(d.pressed, button)
	}
	return nil
}

func (d *directSession) click(button int) error {
	if err := d.press(button, true); err != nil {
		return err
	}
	return d.press(button, false)
}

// Lets go of any button held.
func (d *directSession) release() {
	d.input <- struct{}{}
	defer d.unlockInput()
	for button := range d.pressed {
		d.press(button, false)
	}
	clear(d.pressed)
}

// Sends one input from the viewer.
func (d *directSession) apply(ctx context.Context, input desktopInput) error {
	if err := d.lockInput(ctx); err != nil {
		return err
	}
	defer d.unlockInput()
	switch input.Action {
	case "click", "move", "drag-down", "drag-move", "drag-up", "wheel":
		width, height, ok := d.size()
		if !ok {
			return errNotConnected
		}
		if width != input.Width || height != input.Height {
			return errDesktopResized
		}
		// A drag in progress follows the hand; only the trip to a new place glides.
		smooth := input.Smooth && input.Action != "drag-move" && input.Action != "drag-up" && input.Action != "wheel"
		if err := d.moveTo(ctx, *input.X, *input.Y, width, height, smooth); err != nil {
			return err
		}
		switch input.Action {
		case "click":
			return d.click(input.Button)
		case "drag-down":
			return d.press(1, true)
		case "drag-up":
			return d.press(1, false)
		case "wheel":
			return d.wheel(ctx, input.DeltaX, input.DeltaY)
		}
		return nil
	case "key":
		return d.chord(ctx, input.chord())
	case "text":
		return d.typeText(ctx, input.Text, time.Millisecond)
	}
	return fmt.Errorf("unknown input %q", input.Action)
}

// RDP wheel flags. The low nine bits hold the rotation, a two's complement
// number of 1/120 notches; positive turns away from the user, or right.
const (
	ptrWheel       = 0x0200
	ptrWheelHoriz  = 0x0400
	ptrWheelRotate = 0x01FF
)

// Scrolls at the pointer. Notches are positive downward and to the right, as
// in the browser. Each notch goes as its own event, as a mouse sends it.
func (d *directSession) wheel(ctx context.Context, notchesX, notchesY int) error {
	send := func(flag uint16, notches, sign int) error {
		for n := max(notches, -notches); n > 0; n-- {
			rotation := sign * 120
			if notches < 0 {
				rotation = -rotation
			}
			if err := d.mouse(flag|uint16(rotation)&ptrWheelRotate, d.x, d.y); err != nil {
				return err
			}
			if n > 1 {
				if err := pause(ctx, 4*time.Millisecond); err != nil {
					return err
				}
			}
		}
		return nil
	}
	// Scrolling down turns the wheel toward the user: a negative rotation.
	if err := send(ptrWheel, notchesY, -1); err != nil {
		return err
	}
	return send(ptrWheelHoriz, notchesX, 1)
}

// Moves, clicks, or double-clicks at x, y for a command.
func (d *directSession) point(ctx context.Context, action string, x, y int) error {
	if err := d.lockInput(ctx); err != nil {
		return err
	}
	defer d.unlockInput()
	width, height, ok := d.size()
	if !ok {
		return errNotConnected
	}
	if x < 0 || y < 0 || x >= width || y >= height {
		return fmt.Errorf("coordinates (%d,%d) are outside the %dx%d desktop", x, y, width, height)
	}
	if err := d.moveTo(ctx, x, y, width, height, false); err != nil {
		return err
	}
	switch action {
	case "click":
		return d.click(1)
	case "dbl":
		if err := d.click(1); err != nil {
			return err
		}
		if err := pause(ctx, 120*time.Millisecond); err != nil {
			return err
		}
		return d.click(1)
	}
	return nil
}

func (d *directSession) keys(ctx context.Context, chords ...string) error {
	if err := d.lockInput(ctx); err != nil {
		return err
	}
	defer d.unlockInput()
	for i, chord := range chords {
		if i > 0 {
			if err := pause(ctx, 12*time.Millisecond); err != nil {
				return err
			}
		}
		if err := d.chord(ctx, chord); err != nil {
			return err
		}
	}
	return nil
}

func (d *directSession) text(ctx context.Context, text string, delay time.Duration) error {
	if err := d.lockInput(ctx); err != nil {
		return err
	}
	defer d.unlockInput()
	return d.typeText(ctx, text, delay)
}

// Presses a chord in the xdotool style, such as ctrl+shift+Tab: the
// modifiers in order, then the key, then releases them in reverse. A key
// without a scancode, such as é or U20AC, is typed as a Unicode character
// when no modifier is named.
func (d *directSession) chord(ctx context.Context, chord string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	parts := strings.Split(chord, "+")
	if _, ok := unicodeKey(chord); ok {
		parts = []string{chord}
	} else if chord == "+" {
		parts = []string{"+"}
	} else if strings.HasSuffix(chord, "++") {
		parts = append(strings.Split(strings.TrimSuffix(chord, "++"), "+"), "+")
	}
	name := parts[len(parts)-1]
	var held []uint32
	for _, modifier := range parts[:len(parts)-1] {
		code, ok := modifierKeys[strings.ToLower(modifier)]
		if !ok {
			return fmt.Errorf("unknown modifier %q in %q", modifier, chord)
		}
		held = append(held, code)
	}
	e := d.current()
	if e == nil {
		return errNotConnected
	}
	return e.sendKey(name, held)
}

func sendRDPKey(e rdpKeyboard, name string, held []uint32) error {
	lower := strings.ToLower(name)
	if lower == "pause" || lower == "break" {
		if len(held) > 0 {
			return fmt.Errorf("%s cannot take modifiers", name)
		}
		if !e.pause() {
			return errNotConnected
		}
		return nil
	}
	key, ok := lookupKey(name)
	if !ok {
		r, isRune := unicodeKey(name)
		if !isRune {
			return fmt.Errorf("unknown key %q", name)
		}
		if len(held) > 0 {
			return fmt.Errorf("%q has no key to combine with modifiers", name)
		}
		return sendRDPUnicode(e, r)
	}
	shift := key.shift
	// Caps Lock inverts Shift for letters, unless the chord is a shortcut.
	if isLetter(name) && !hasShortcutModifier(held) && e.capsLock() {
		shift = !shift
	}
	if shift && !containsShift(held) {
		held = append(held, scanShift)
	}
	var err error
	pressed := 0
	for _, code := range held {
		if !e.key(true, code) {
			err = errNotConnected
			break
		}
		pressed++
	}
	if err == nil && (!e.key(true, key.code) || !e.key(false, key.code)) {
		err = errNotConnected
	}
	for i := pressed - 1; i >= 0; i-- {
		e.key(false, held[i])
	}
	if err == nil && key.code == scanCapsLock {
		e.toggleCaps()
	}
	return err
}

// A single non-ASCII character, or a keysym such as U20AC or U+20AC.
func unicodeKey(name string) (rune, bool) {
	if r := []rune(name); len(r) == 1 && r[0] > 0x7f {
		return r[0], true
	}
	if hex, ok := strings.CutPrefix(name, "U"); ok && len(hex) >= 4 {
		hex = strings.TrimPrefix(hex, "+")
		if n, err := strconv.ParseUint(hex, 16, 32); err == nil && n > 0 && n <= 0x10ffff && (n < 0xd800 || n > 0xdfff) {
			return rune(n), true
		}
	}
	return 0, false
}

func isLetter(name string) bool {
	return len(name) == 1 && (name[0] >= 'a' && name[0] <= 'z' || name[0] >= 'A' && name[0] <= 'Z')
}

func hasShortcutModifier(codes []uint32) bool {
	for _, code := range codes {
		if code != scanShift && code != scanRightShift {
			return true
		}
	}
	return false
}

func containsShift(codes []uint32) bool {
	for _, code := range codes {
		if code == scanShift || code == scanRightShift {
			return true
		}
	}
	return false
}

func sendRDPUnicode(e rdpKeyboard, r rune) error {
	for _, unit := range utf16.Encode([]rune{r}) {
		if !e.unicode(true, unit) || !e.unicode(false, unit) {
			return errNotConnected
		}
	}
	return nil
}

// Types text. ASCII goes as US keyboard keys, everything else as Unicode
// characters.
func (d *directSession) typeText(ctx context.Context, text string, delay time.Duration) error {
	first := true
	for _, r := range text {
		if err := ctx.Err(); err != nil {
			return err
		}
		if !first && delay > 0 {
			if err := pause(ctx, delay); err != nil {
				return err
			}
		}
		first = false
		if r == '\r' {
			continue
		}
		e := d.current()
		if e == nil {
			return errNotConnected
		}
		if err := e.typeRune(r); err != nil {
			return err
		}
	}
	return nil
}

func typeRDPRune(e rdpKeyboard, r rune) error {
	key, ok := textKeys[r]
	if !ok {
		return sendRDPUnicode(e, r)
	}
	shift := key.shift
	if (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z') && e.capsLock() {
		shift = !shift
	}
	if shift && !e.key(true, scanShift) {
		return errNotConnected
	}
	sent := e.key(true, key.code) && e.key(false, key.code)
	if shift {
		e.key(false, scanShift)
	}
	if !sent {
		return errNotConnected
	}
	return nil
}
