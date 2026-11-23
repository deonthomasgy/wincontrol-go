package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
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

func (b bridge) controlLink(args []string) error {
	addr := "http://127.0.0.1:8765"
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
	u.Path, u.Fragment = "/", "control="+token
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
}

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

// xargs dispatches each six-argument record immediately. NUL framing keeps
// pasted text and key names out of the shell program.
const browserInputScript = `(
set -eu
window=$(xdotool search --onlyvisible --class '^x?freerdp$')
case "$window" in ''|*[!0-9]*) exit 1 ;; esac
case "$1" in
click|drag-down|drag-move|drag-up)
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
	x=$2 y=$3
	case "$1" in
	click) set -- click --delay 0 "$4" ;;
	drag-down) set -- mousedown 1 ;;
	drag-move) set -- ;;
	drag-up) set -- mouseup 1 ;;
	esac
	exec xdotool mousemove --window "$window" "$x" "$y" "$@"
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
			"xargs", "-0", "-r", "-n", "6", "timeout", "--kill-after=1s", "10s", "sh", "-c", browserInputScript, "wincontrol-input")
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
	args := [6]string{input.Action}
	switch input.Action {
	case "click", "drag-down", "drag-move", "drag-up":
		args = [6]string{input.Action, strconv.Itoa(*input.X), strconv.Itoa(*input.Y), strconv.Itoa(input.Button), strconv.Itoa(input.Width), strconv.Itoa(input.Height)}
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

func (v *videoFeed) inputHandler(token string) (http.HandlerFunc, func()) {
	slot := make(chan struct{}, 1)
	worker := inputWorker{bridge: v.bridge}
	// A drag owns the shared desktop button until release or lease expiry.
	const dragLease = 4 * time.Second
	var owner string
	var lease *time.Timer
	var deadline time.Time
	release := func() {
		if owner == "" {
			return
		}
		owner = ""
		if lease != nil {
			lease.Stop()
			lease = nil
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_, _ = v.bridge.run(ctx, nil, "xdotool", "mouseup", "1")
	}
	expire := func() {
		slot <- struct{}{}
		defer func() { <-slot }()
		if v.ctx.Err() != nil || !time.Now().Before(deadline) {
			release()
		}
	}
	return func(w http.ResponseWriter, r *http.Request) {
			origin, err := url.Parse(r.Header.Get("Origin"))
			if err != nil || origin.Host != r.Host || (origin.Scheme != "http" && origin.Scheme != "https") ||
				subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte("Bearer "+token)) != 1 {
				http.Error(w, "Open your control link to send input.", http.StatusForbidden)
				return
			}
			var input desktopInput
			body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32768))
			body.DisallowUnknownFields()
			if body.Decode(&input) != nil || body.Decode(&struct{}{}) != io.EOF {
				http.Error(w, "Invalid input.", http.StatusBadRequest)
				return
			}
			drag := strings.HasPrefix(input.Action, "drag-")
			if drag && len(input.Pointer) != 32 {
				http.Error(w, "Invalid drag identifier.", http.StatusBadRequest)
				return
			}
			switch input.Action {
			case "drag-cancel":
			case "click", "drag-down", "drag-move", "drag-up":
				if input.Button < 1 || input.Button > 3 || input.X == nil || input.Y == nil ||
					*input.X < 0 || *input.Y < 0 || *input.X >= input.Width || *input.Y >= input.Height {
					http.Error(w, "Click is outside the frame.", http.StatusBadRequest)
					return
				}
			case "text":
				if input.Text == "" || len(input.Text) > 8192 || strings.ContainsRune(input.Text, 0) {
					http.Error(w, "Invalid text.", http.StatusBadRequest)
					return
				}
			case "key":
				if input.chord() == "" {
					http.Error(w, "Unsupported key.", http.StatusBadRequest)
					return
				}
			default:
				http.Error(w, "Unknown input.", http.StatusBadRequest)
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), min(v.timeout, 10*time.Second))
			defer cancel()
			select {
			case slot <- struct{}{}:
				defer func() { <-slot }()
			case <-ctx.Done():
				http.Error(w, "Input timed out.", http.StatusServiceUnavailable)
				return
			}
			if input.Action == "drag-cancel" {
				if owner == input.Pointer {
					release()
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}
			if owner != "" && (!drag || owner != input.Pointer || input.Action == "drag-down") {
				http.Error(w, "A drag is already in progress.", http.StatusConflict)
				return
			}
			if drag && input.Action != "drag-down" && owner == "" {
				http.Error(w, "The drag has ended. Start a new one.", http.StatusConflict)
				return
			}
			v.mu.Lock()
			live := time.Since(v.lastFrame) < 3*time.Second && len(v.readers) > 0
			v.mu.Unlock()
			if !live {
				if drag {
					release()
				}
				http.Error(w, "Waiting for live desktop.", http.StatusConflict)
				return
			}
			if input.Action == "drag-down" {
				owner = input.Pointer
			}
			err = worker.send(ctx, input)
			if drag {
				switch {
				case err != nil:
					release()
				case input.Action == "drag-up":
					owner = ""
					if lease != nil {
						lease.Stop()
						lease = nil
					}
				default:
					deadline = time.Now().Add(dragLease)
					if lease != nil {
						lease.Stop()
					}
					lease = time.AfterFunc(dragLease, expire)
				}
			}
			if errors.Is(err, errDesktopResized) {
				http.Error(w, "Desktop resized. Click the current frame.", http.StatusConflict)
				return
			}
			if err != nil {
				http.Error(w, "Desktop input failed. Check the RDP connection.", http.StatusBadGateway)
				return
			}
			w.WriteHeader(http.StatusNoContent)
		}, func() {
			slot <- struct{}{}
			defer func() { <-slot }()
			release()
			worker.close()
		}
}
