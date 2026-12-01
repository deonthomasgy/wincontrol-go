package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// x11vnc shares an existing X screen. Changing the mode through RandR
// makes it visible to both the console and other viewers. The SSH account
// needs access to the same display that x11vnc is sharing.
func (e *vncEngine) resize(w, h int) bool {
	ctx, cancel := context.WithTimeout(e.ctx, 3*time.Second)
	defer cancel()
	command := fmt.Sprintf("exec xrandr --display \"${DISPLAY:-:0}\" --size %dx%d", w, h)
	return e.ssh(ctx, nil, command).Run() == nil
}

// Keep auxiliary transfers bound to both the request and the VNC session.
func (e *vncEngine) requestContext(parent context.Context) (context.Context, func()) {
	ctx, cancel := context.WithCancel(e.ctx)
	stop := context.AfterFunc(parent, cancel)
	return ctx, func() { stop(); cancel() }
}

const linuxUploadFolder = "~/Uploads"

func (e *vncEngine) upload(ctx context.Context, name, path string) (string, error) {
	ctx, cancel := e.requestContext(ctx)
	defer cancel()
	file, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return "", err
	}
	// Quote the filename as one literal shell word. The byte count prevents
	// an interrupted SSH channel from publishing a partial file as complete.
	quote := "'" + strings.ReplaceAll(name, "'", "'\\''") + "'"
	script := `set -eu
umask 077
dir="$HOME/Uploads"
mkdir -p -- "$dir"
tmp=$(mktemp -- "$dir/.incoming-XXXXXXXX")
trap 'rm -f -- "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
cat > "$tmp"
[ "$(wc -c < "$tmp")" -eq ` + strconv.FormatInt(info.Size(), 10) + ` ]
dest="$dir"/` + quote + `
if ! ln -T -- "$tmp" "$dest"; then
  if [ -e "$dest" ] || [ -L "$dest" ]; then exit 17; fi
  exit 1
fi
printf '%s' "$dest"`
	cmd := e.ssh(ctx, nil, script)
	cmd.Stdin = file
	output, err := cmd.Output()
	var exit *exec.ExitError
	if errors.As(err, &exit) && exit.ExitCode() == 17 {
		return "", os.ErrExist
	}
	if err != nil {
		return "", err
	}
	return string(output), nil
}

const monitorAudio = `set -e
export XDG_RUNTIME_DIR="${XDG_RUNTIME_DIR:-/run/user/$(id -u)}"
if ! sink=$(pactl get-default-sink); then
  pulseaudio --start
  sink=$(pactl get-default-sink)
fi
exec parec --raw --format=s16le --channels=2 --rate=48000 --latency-msec=40 --device="$sink.monitor"`

func (e *vncEngine) streamAudio(w http.ResponseWriter, r *http.Request, packet []byte, write func(int, audioFormat) error) {
	ctx, cancel := e.requestContext(r.Context())
	defer cancel()
	cmd := e.ssh(ctx, nil, monitorAudio)
	out, err := cmd.StdoutPipe()
	if err != nil {
		http.Error(w, "Could not open desktop audio.", 503)
		return
	}
	if err = cmd.Start(); err != nil {
		http.Error(w, "Could not start SSH audio capture.", 503)
		return
	}
	defer func() { cancel(); cmd.Wait() }()
	started := false
	for {
		// Each packet contains 20 ms of complete stereo samples.
		n, err := io.ReadFull(out, packet[:3840])
		if n >= 4 {
			if write(n-n%4, audioFormat{48000, 2, 16}) != nil {
				return
			}
			started = true
		}
		if err != nil {
			if !started && ctx.Err() == nil {
				http.Error(w, "Linux audio unavailable. Check the SSH user's PulseAudio or PipeWire output monitor and parec.", http.StatusServiceUnavailable)
			}
			return
		}
	}
}
