package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/coder/websocket"
)

// Store one credential per bridge, display, and port outside the served site.
func (b bridge) controlToken(port string, create bool) (string, error) {
	root := os.Getenv("XDG_RUNTIME_DIR")
	if root == "" {
		var err error
		root, err = os.UserCacheDir()
		if err != nil {
			return "", err
		}
	}
	id := sha256.Sum256([]byte(b.container + "\x00" + b.display + "\x00" + port))
	dir := filepath.Join(root, "wincontrol")
	path := filepath.Join(dir, fmt.Sprintf("%x.token", id[:16]))
	data, err := os.ReadFile(path)
	if create && errors.Is(err, os.ErrNotExist) {
		if err := os.MkdirAll(dir, 0700); err != nil {
			return "", err
		}
		var key [32]byte
		if _, err := rand.Read(key[:]); err != nil {
			return "", err
		}
		tmp, err := os.CreateTemp(dir, ".token-*")
		if err != nil {
			return "", err
		}
		defer os.Remove(tmp.Name())
		_, err = tmp.WriteString(hex.EncodeToString(key[:]))
		if err := errors.Join(err, tmp.Close()); err != nil {
			return "", err
		}
		if err := os.Link(tmp.Name(), path); err != nil && !errors.Is(err, os.ErrExist) {
			return "", err
		}
		return b.controlToken(port, false)
	}
	if err != nil {
		return "", err
	}
	key, err := hex.DecodeString(string(data))
	if err != nil || len(key) != 32 {
		return "", errors.New("invalid local control credential")
	}
	return string(data), nil
}

func (b bridge) controlLink(args []string, addr, scope string) error {
	if len(args) > 1 {
		return errors.New("usage: wincontrol control-link [viewer URL]")
	}
	if len(args) == 1 {
		addr = args[0]
	}
	u, err := url.Parse(addr)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || (u.Path != "" && u.Path != "/") {
		return errors.New("provide the viewer URL, including its listening port")
	}
	port := u.Port()
	if port == "" {
		port = "80"
		if u.Scheme == "https" {
			port = "443"
		}
	}
	token, err := b.controlToken(port, false)
	if err != nil {
		return fmt.Errorf("read control credential for port %s: %w", port, err)
	}
	u.Path, u.Fragment = scope+"/", "control="+token
	fmt.Println(u.String())
	return nil
}

type desktopInput struct {
	Action                 string
	X, Y                   *int
	Width, Height          int
	Button                 int
	Text, Key, Pointer     string
	Ctrl, Alt, Shift, Meta bool
	// Glide from the pointer's position instead of jumping to X, Y.
	Smooth bool
	// Wheel notches: positive scrolls down or right, as in the browser.
	DeltaX, DeltaY int
	// The browser raises its round after each failure it is told about.
	// Input it sent before then still carries the old round and is dropped.
	Round int
	// Notches for one wheel record sent to the bridge.
	repeat int
}

// The most wheel notches one input may carry.
const maxWheelNotches = 100

// Only these browser keys can become xdotool arguments. Literal text uses
// xdotool type, separately from its command and key-sequence parsers.
var namedKeys = map[string]string{
	"Enter": "Return", "Tab": "Tab", "Escape": "Escape", "Backspace": "BackSpace", "Delete": "Delete",
	"ArrowLeft": "Left", "ArrowRight": "Right", "ArrowUp": "Up", "ArrowDown": "Down", "Home": "Home", "End": "End",
	"PageUp": "Page_Up", "PageDown": "Page_Down", "Insert": "Insert", "CapsLock": "Caps_Lock",
	" ": "space", "-": "minus", "=": "equal", "[": "bracketleft", "]": "bracketright", "\\": "backslash",
	";": "semicolon", "'": "apostrophe", ",": "comma", ".": "period", "/": "slash", "`": "grave",
	"+": "plus", "_": "underscore", "?": "question",
}

func (e desktopInput) chord() string {
	key := namedKeys[e.Key]
	if len(e.Key) == 1 {
		c := e.Key[0]
		if c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' {
			key = strings.ToLower(e.Key)
		}
	}
	if strings.HasPrefix(e.Key, "F") {
		n, err := strconv.Atoi(e.Key[1:])
		if err == nil && n >= 1 && n <= 24 && e.Key == "F"+strconv.Itoa(n) {
			key = e.Key
		}
	}
	if key == "" {
		return ""
	}
	var parts []string
	if e.Ctrl {
		parts = append(parts, "ctrl")
	}
	if e.Alt {
		parts = append(parts, "alt")
	}
	if e.Shift {
		parts = append(parts, "shift")
	}
	if e.Meta {
		parts = append(parts, "super")
	}
	return strings.Join(append(parts, key), "+")
}

func (b bridge) sendKeys(ctx context.Context, keys ...string) error {
	args := append([]string{"xdotool", "windowfocus", b.window, "key", "--clearmodifiers", "--"}, keys...)
	_, err := b.run(ctx, nil, args...)
	return err
}

func (b bridge) sendText(ctx context.Context, text string, delay int) error {
	_, err := b.run(ctx, nil, "xdotool", "windowfocus", b.window, "type", "--clearmodifiers", "--delay", strconv.Itoa(delay), "--", text)
	return err
}

// xargs dispatches each seven-argument record immediately. NUL framing keeps
// pasted text and key names out of the shell program.
//
// With a seventh argument of 1 the pointer glides to its target the way a
// hand moves a mouse: it starts and stops gently and bows slightly off the
// straight line, taking longer for a longer trip, up to 0.4 seconds. xdotool
// runs the whole path in one process.
const browserInputScript = `(
set -eu
window=$(xdotool search --onlyvisible --class '^x?freerdp$')
case "$window" in ''|*[!0-9]*) exit 1 ;; esac
case "$1" in
click|move|drag-down|drag-move|drag-up|wheel)
	geometry=$(xdotool getwindowgeometry --shell "$window")
	case "
$geometry
" in
		*"
WIDTH=$5
HEIGHT=$6
"*) ;;
		*) exit 42 ;;
	esac
	x=$2 y=$3 path=
	if [ "$7" = 1 ] && [ "$1" != wheel ]; then
		left=0 top=0 fromx= fromy=
		while IFS='=' read -r name value; do
			case "$value" in ''|*[!0-9-]*) continue ;; esac
			case "$name" in X) left=$value ;; Y) top=$value ;; esac
		done <<EOF
$geometry
EOF
		while IFS='=' read -r name value; do
			case "$value" in ''|*[!0-9-]*) continue ;; esac
			case "$name" in X) fromx=$((value - left)) ;; Y) fromy=$((value - top)) ;; esac
		done <<EOF
$(xdotool getmouselocation --shell || true)
EOF
		if [ -n "$fromx" ] && [ -n "$fromy" ]; then
			dx=$((x - fromx)) dy=$((y - fromy))
			wide=${dx#-} tall=${dy#-}
			if [ "$wide" -gt "$tall" ]; then far=$((wide + tall / 2)); else far=$((tall + wide / 2)); fi
			if [ "$far" -ge 16 ]; then
				steps=$(((60 + far / 2) / 8))
				if [ "$steps" -gt 50 ]; then steps=50; fi
				i=1
				while [ "$i" -lt "$steps" ]; do
					ease=$((i * i * (3 * steps - 2 * i)))
					bow=$((4 * i * (steps - i)))
					px=$((fromx + dx * ease / (steps * steps * steps) - dy * bow / (16 * steps * steps)))
					py=$((fromy + dy * ease / (steps * steps * steps) + dx * bow / (16 * steps * steps)))
					if [ "$px" -lt 0 ]; then px=0; elif [ "$px" -ge "$5" ]; then px=$(($5 - 1)); fi
					if [ "$py" -lt 0 ]; then py=0; elif [ "$py" -ge "$6" ]; then py=$(($6 - 1)); fi
					path="$path mousemove --window $window $px $py sleep 0.008"
					i=$((i + 1))
				done
			fi
		fi
	fi
	case "$1" in
	click) set -- click --delay 0 "$4" ;;
	drag-down) set -- mousedown 1 ;;
	move|drag-move) set -- ;;
	drag-up) set -- mouseup 1 ;;
	wheel) set -- click --repeat "$7" --delay 8 "$4" ;;
	esac
	exec xdotool $path mousemove --window "$window" "$x" "$y" "$@"
	;;
key)
	exec xdotool windowfocus "$window" key --clearmodifiers --delay 0 -- "$2"
	;;
text)
	exec xdotool windowfocus "$window" type --clearmodifiers --delay 1 -- "$2"
	;;
esac
)
printf '%d\n' "$?"
`

// The input handler serializes access to this process and its reply pipe.
type inputWorker struct {
	bridge bridge
	cmd    *exec.Cmd
	cancel context.CancelFunc
	in     io.WriteCloser
	out    *bufio.Reader
}

func (p *inputWorker) close() {
	if p.cmd != nil {
		p.in.Close()
		p.cancel()
		p.cmd.Wait()
		p.cmd = nil
	}
}

var errDesktopResized = errors.New("desktop resized")

func (p *inputWorker) send(ctx context.Context, input desktopInput) error {
	if p.cmd == nil {
		lifetime, cancel := context.WithCancel(context.Background())
		cmd := exec.CommandContext(lifetime, "docker", "exec", "-i", "-e", "DISPLAY="+p.bridge.display, p.bridge.container,
			"xargs", "-0", "-r", "-n", "7", "timeout", "--kill-after=1s", "10s", "sh", "-c", browserInputScript, "wincontrol-input")
		in, err := cmd.StdinPipe()
		if err != nil {
			cancel()
			return err
		}
		out, err := cmd.StdoutPipe()
		if err == nil {
			err = cmd.Start()
		}
		if err != nil {
			in.Close()
			if out != nil {
				out.Close()
			}
			cancel()
			return err
		}
		p.cmd, p.cancel, p.in, p.out = cmd, cancel, in, bufio.NewReader(out)
	}
	args := [7]string{input.Action}
	switch input.Action {
	case "click", "move", "drag-down", "drag-move", "drag-up":
		args = [7]string{input.Action, strconv.Itoa(*input.X), strconv.Itoa(*input.Y), strconv.Itoa(input.Button), strconv.Itoa(input.Width), strconv.Itoa(input.Height)}
		// A drag in progress follows the hand; only the trip to a new place glides.
		if input.Smooth && input.Action != "drag-move" && input.Action != "drag-up" {
			args[6] = "1"
		}
	case "wheel":
		// Buttons 4 to 7 scroll up, down, left and right.
		args = [7]string{input.Action, strconv.Itoa(*input.X), strconv.Itoa(*input.Y), strconv.Itoa(input.Button), strconv.Itoa(input.Width), strconv.Itoa(input.Height), strconv.Itoa(input.repeat)}
	case "key":
		args[1] = input.chord()
	case "text":
		args[1] = input.Text
	}
	stop := context.AfterFunc(ctx, p.cancel)
	_, err := io.WriteString(p.in, strings.Join(args[:], "\x00")+"\x00")
	var result string
	if err == nil {
		result, err = p.out.ReadString('\n')
	}
	if !stop() || err != nil {
		p.close()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return err
	}
	switch result {
	case "0\n":
		return nil
	case "42\n":
		return errDesktopResized
	default:
		return errors.New("desktop input command failed")
	}
}

// Scrolls the bridge's window: one xdotool record per axis.
func (c *desktopControl) bridgeWheel(ctx context.Context, input desktopInput) error {
	for _, axis := range []struct{ notches, back, forward int }{{input.DeltaY, 4, 5}, {input.DeltaX, 6, 7}} {
		if axis.notches == 0 {
			continue
		}
		record := input
		record.Button, record.repeat = axis.forward, axis.notches
		if axis.notches < 0 {
			record.Button, record.repeat = axis.back, -axis.notches
		}
		if err := c.worker.send(ctx, record); err != nil {
			return err
		}
	}
	return nil
}

// Every input connection shares the desktop's one pointer and keyboard.
type desktopControl struct {
	hub   *sessionHub // service-wide host and session management only
	feed  *videoFeed
	token string
	// Held while one input, or the release of a drag, runs. It guards the
	// fields below.
	slot   chan struct{}
	worker inputWorker
	// A drag owns the shared desktop button until release or lease expiry.
	owner    string
	lease    *time.Timer
	deadline time.Time
	// Held while an RDP connection starts.
	rdp    sync.Mutex
	upload sync.Mutex
}

const dragLease = 4 * time.Second

func (c *desktopControl) release() {
	if c.owner == "" {
		return
	}
	c.owner = ""
	if c.lease != nil {
		c.lease.Stop()
		c.lease = nil
	}
	if c.feed.direct != nil {
		c.feed.direct.release()
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	_, _ = c.feed.bridge.run(ctx, nil, "xdotool", "mouseup", "1")
}

func (c *desktopControl) expire() {
	c.slot <- struct{}{}
	defer func() { <-c.slot }()
	if c.feed.ctx.Err() != nil || !time.Now().Before(c.deadline) {
		c.release()
	}
}

func (c *desktopControl) close() {
	c.slot <- struct{}{}
	defer func() { <-c.slot }()
	c.release()
	c.worker.close()
}

// Returns why the input cannot be sent, or "".
func (input desktopInput) problem() string {
	if strings.HasPrefix(input.Action, "drag-") && len(input.Pointer) != 32 {
		return "Invalid drag identifier."
	}
	switch input.Action {
	case "drag-cancel":
	case "move":
		if input.X == nil || input.Y == nil || *input.X < 0 || *input.Y < 0 || *input.X >= input.Width || *input.Y >= input.Height {
			return "Pointer is outside the frame."
		}
	case "wheel":
		if input.X == nil || input.Y == nil || *input.X < 0 || *input.Y < 0 || *input.X >= input.Width || *input.Y >= input.Height {
			return "Scrolling is outside the frame."
		}
		if input.DeltaX == 0 && input.DeltaY == 0 || max(input.DeltaX, -input.DeltaX, input.DeltaY, -input.DeltaY) > maxWheelNotches {
			return "Invalid scroll."
		}
	case "click", "drag-down", "drag-move", "drag-up":
		if input.Button < 1 || input.Button > 3 || input.X == nil || input.Y == nil ||
			*input.X < 0 || *input.Y < 0 || *input.X >= input.Width || *input.Y >= input.Height {
			return "Click is outside the frame."
		}
	case "text":
		if input.Text == "" || len(input.Text) > 8192 || strings.ContainsRune(input.Text, 0) {
			return "Invalid text."
		}
	case "key":
		if input.chord() == "" {
			return "Unsupported key."
		}
	default:
		return "Unknown input."
	}
	return ""
}

// Sends one valid input to the desktop. Returns the failure to show the
// user, or "".
func (c *desktopControl) apply(parent context.Context, input desktopInput) string {
	v := c.feed
	ctx, cancel := context.WithTimeout(parent, min(v.timeout, 10*time.Second))
	defer cancel()
	select {
	case c.slot <- struct{}{}:
		defer func() { <-c.slot }()
	case <-ctx.Done():
		return "Input timed out."
	}
	if v.ctx.Err() != nil {
		return "The viewer is stopping."
	}
	drag := strings.HasPrefix(input.Action, "drag-")
	if input.Action == "drag-cancel" {
		if c.owner == input.Pointer {
			c.release()
		}
		return ""
	}
	// Following the pointer is a courtesy: it yields to a drag and its
	// failures are not worth interrupting the user for.
	hover := input.Action == "move"
	if hover && c.owner != "" {
		return ""
	}
	if c.owner != "" && (!drag || c.owner != input.Pointer || input.Action == "drag-down") {
		return "A drag is already in progress."
	}
	if drag && input.Action != "drag-down" && c.owner == "" {
		return "The drag has ended. Start a new one."
	}
	v.mu.Lock()
	live := time.Since(v.lastFrame) < 3*time.Second && (len(v.readers) > 0 || len(v.gpu) > 0 || v.pixelReaders > 0)
	v.mu.Unlock()
	if !live {
		if drag {
			c.release()
		}
		if hover {
			return ""
		}
		return "Waiting for live desktop."
	}
	if input.Action == "drag-down" {
		c.owner = input.Pointer
	}
	// A command handed to the bridge runs to its end there, whether or not
	// anyone still waits for it. So wait for it even when the viewer leaves:
	// a glide that ends by pressing the button must finish before the
	// button is released, and before the next input starts.
	deadline, _ := ctx.Deadline()
	work, done := context.WithDeadline(context.WithoutCancel(parent), deadline)
	defer done()
	var err error
	switch {
	case v.direct != nil:
		err = v.direct.apply(work, input)
	case input.Action == "wheel":
		err = c.bridgeWheel(work, input)
	default:
		err = c.worker.send(work, input)
	}
	if drag {
		switch {
		case err != nil:
			c.release()
		case input.Action == "drag-up":
			c.owner = ""
			if c.lease != nil {
				c.lease.Stop()
				c.lease = nil
			}
		default:
			c.deadline = time.Now().Add(dragLease)
			if c.lease != nil {
				c.lease.Stop()
			}
			c.lease = time.AfterFunc(dragLease, c.expire)
		}
	}
	if hover {
		return ""
	}
	if errors.Is(err, errDesktopResized) {
		return "Desktop resized. Click the current frame."
	}
	if err != nil {
		return "Desktop input failed. Check the desktop connection."
	}
	return ""
}

// Input arrives over one WebSocket per viewer. The first message carries the
// control credential; each later message is one input. Inputs run in the
// order sent, and only a failure is answered.
// Accepts only requests from the viewer page itself.
func sameOrigin(r *http.Request) bool {
	origin, err := url.Parse(r.Header.Get("Origin"))
	return err == nil && origin.Host == r.Host && (origin.Scheme == "http" || origin.Scheme == "https")
}

// Starts the RDP connection again. Needs the control token, sent in a header
// that a page on another site cannot set without the server's consent.
// Reports whether a request carries the control token in its header. The
// viewer page sends it; so do wincontrol commands, which send no Origin. A
// page on another site cannot set the header without the server's consent.
func (c *desktopControl) authorized(r *http.Request) bool {
	return (sameOrigin(r) || r.Header.Get("Origin") == "") &&
		subtle.ConstantTimeCompare([]byte(r.Header.Get("X-WinControl-Control")), []byte(c.token)) == 1
}

func (c *desktopControl) reconnect(w http.ResponseWriter, r *http.Request) {
	if !c.authorized(r) {
		http.Error(w, "Open your control link to reconnect.", http.StatusForbidden)
		return
	}
	if !c.rdp.TryLock() {
		http.Error(w, "A reconnect is already running.", http.StatusConflict)
		return
	}
	defer c.rdp.Unlock()
	config, err := c.feed.config()
	if err == nil {
		if problem := config.missing(); problem != "" {
			err = errors.New(problem)
		}
	}
	if err != nil {
		log.Printf("RDP reconnect: %v", err)
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	// Finish even if the page goes away: the new session should not be left
	// half started.
	ctx, cancel := context.WithTimeout(c.feed.ctx, 45*time.Second)
	defer cancel()
	trust := r.URL.Query().Get("trust") == "new"
	if c.feed.direct != nil {
		err = c.feed.direct.reconnect(ctx, trust)
	} else {
		log.Printf("RDP: connecting to %s as %s", config.host, config.user)
		err = c.feed.bridge.reconnectRDP(ctx, config, trust)
	}
	if err != nil {
		log.Printf("RDP reconnect: %v", err)
		if errors.Is(err, errCertificateChanged) {
			w.Header().Set("X-WinControl-Certificate", "changed")
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	if c.feed.direct == nil {
		log.Printf("RDP: connected to %s", config.host)
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *desktopControl) serve(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		http.Error(w, "Open the viewer to send input.", http.StatusForbidden)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	ctx, cancel := context.WithCancel(c.feed.ctx)
	defer cancel()
	hello, stop := context.WithTimeout(ctx, 10*time.Second)
	_, data, err := conn.Read(hello)
	stop()
	var credential struct{ Token string }
	if err != nil || json.Unmarshal(data, &credential) != nil ||
		subtle.ConstantTimeCompare([]byte(credential.Token), []byte(c.token)) != 1 {
		conn.Close(4403, "Open your control link to send input.")
		return
	}

	type queued struct {
		input   desktopInput
		problem string
	}
	var mu sync.Mutex
	var waiting []queued
	wake := make(chan struct{}, 1)
	go func() {
		defer cancel()
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			var next queued
			body := json.NewDecoder(bytes.NewReader(data))
			body.DisallowUnknownFields()
			if body.Decode(&next.input) != nil || body.Decode(&struct{}{}) != io.EOF {
				next.problem = "Invalid input."
			} else {
				next.problem = next.input.problem()
			}
			mu.Lock()
			if next.problem == "" && next.input.Action == "drag-cancel" {
				// An abandoned drag never presses the button if its
				// button-down has not run yet.
				waiting = slices.DeleteFunc(waiting, func(q queued) bool {
					return q.problem == "" && q.input.Pointer == next.input.Pointer
				})
			}
			merged := false
			// The desktop can be slower than the pointer. Keep only the
			// newest waiting position, and type waiting text at once.
			if n := len(waiting); n > 0 && next.problem == "" && waiting[n-1].problem == "" && waiting[n-1].input.Round == next.input.Round {
				last := &waiting[n-1].input
				switch {
				case next.input.Action == "drag-move" && last.Action == "drag-move" && last.Pointer == next.input.Pointer,
					next.input.Action == "move" && last.Action == "move":
					*last, merged = next.input, true
				case next.input.Action == "text" && last.Action == "text" && len(last.Text)+len(next.input.Text) <= 8192:
					last.Text, merged = last.Text+next.input.Text, true
				case next.input.Action == "wheel" && last.Action == "move":
					// The wheel moves the pointer to its own point first, so a
					// waiting move is superseded. Join the wheel before it when
					// the sum stays valid.
					merged = true
					if n > 1 {
						if prev := &waiting[n-2]; prev.problem == "" && prev.input.Round == next.input.Round && prev.input.Action == "wheel" {
							dx, dy := prev.input.DeltaX+next.input.DeltaX, prev.input.DeltaY+next.input.DeltaY
							if (dx != 0 || dy != 0) && max(dx, -dx, dy, -dy) <= maxWheelNotches {
								prev.input = next.input
								prev.input.DeltaX, prev.input.DeltaY = dx, dy
								waiting = waiting[:n-1]
								break
							}
						}
					}
					*last = next.input
				case next.input.Action == "wheel" && last.Action == "wheel" &&
					(last.DeltaX+next.input.DeltaX != 0 || last.DeltaY+next.input.DeltaY != 0) &&
					max(last.DeltaX+next.input.DeltaX, -last.DeltaX-next.input.DeltaX, last.DeltaY+next.input.DeltaY, -last.DeltaY-next.input.DeltaY) <= maxWheelNotches:
					dx, dy := last.DeltaX+next.input.DeltaX, last.DeltaY+next.input.DeltaY
					*last, merged = next.input, true
					last.DeltaX, last.DeltaY = dx, dy
				}
			}
			if !merged {
				waiting = append(waiting, next)
			}
			flooded := len(waiting) > 512
			mu.Unlock()
			if flooded {
				conn.Close(websocket.StatusPolicyViolation, "Too much input is waiting.")
				return
			}
			select {
			case wake <- struct{}{}:
			default:
			}
		}
	}()

	stale := -1
	held := ""
	defer func() {
		// A viewer that disconnects mid-drag lets go of the button.
		if held != "" {
			c.apply(context.Background(), desktopInput{Action: "drag-cancel", Pointer: held})
		}
	}()
	for ctx.Err() == nil {
		mu.Lock()
		if len(waiting) == 0 {
			mu.Unlock()
			select {
			case <-wake:
				continue
			case <-ctx.Done():
				return
			}
		}
		next := waiting[0]
		waiting = waiting[1:]
		mu.Unlock()
		input := next.input
		if input.Round <= stale && input.Action != "drag-cancel" {
			continue
		}
		if next.problem == "" {
			next.problem = c.apply(ctx, input)
		}
		switch {
		case next.problem != "":
			stale = input.Round
			reply, _ := json.Marshal(struct {
				Error string `json:"error"`
				Round int    `json:"round"`
			}{next.problem, input.Round})
			write, stop := context.WithTimeout(ctx, 5*time.Second)
			err := conn.Write(write, websocket.MessageText, reply)
			stop()
			if err != nil {
				return
			}
		case input.Action == "drag-down":
			held = input.Pointer
		case input.Action == "drag-up" || input.Action == "drag-cancel":
			held = ""
		}
	}
}
