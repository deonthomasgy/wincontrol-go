package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"image"
	_ "image/jpeg"
	_ "image/png"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	_ "golang.org/x/image/webp"
)

// Release builds set this with -ldflags "-X main.version=...".
var version = "dev"

const usage = `Usage: wincontrol [global options] command [command options] [arguments]

Commands
  stream                       Serve live video and feed a virtual webcam (stream --help)
  control-link [URL]           Print a private browser control link
  hosts [--json]               List saved host profiles
  sessions [--json]            List open desktops and their session IDs
  connect NAME_OR_HOST_ID      Open a saved desktop or reuse its existing connection
  disconnect NAME_OR_ID        Close one session for everyone using it
  status                       Show the remote desktop and its size
  reconnect [--trust-new-certificate]
                               Start the desktop connection again
  upload FILE                  Upload a file to the remote desktop
  shot [--details] FILE        Save a JPEG, PNG, or lossless WebP and optionally print Mirage details
  find REGEX [REGEX...]        Find matching words or lines in a fresh screenshot
  wait [--shot FILE] REGEX     Wait for matching text and optionally save that frame
  move X Y                     Move the pointer
  click X Y                    Left-click
  dbl X Y                      Double-click
  key KEYSYM [KEYSYM...]       Send keys or chords such as ctrl+F4
  type TEXT                    Type literal text
  version                      Print the wincontrol version

Action options (before arguments)
  --shot FILE                  Save the screen following the action
  --details                    Describe the saved screenshot with Mirage
  --settle DURATION            Delay before capture or OCR (default 0)
  --wait-for REGEX             Wait for matching text following the action

Global options (before the command)
  --session NAME_OR_ID         Direct this command to one open desktop
  --viewer URL                 Stream service holding the desktop connection (default http://127.0.0.1:8765)
  --container NAME             Use the FreeRDP window in this bridge container (default codex-windows-rdp-bridge)
  --display DISPLAY            X display of the bridge (default :98)
  --timeout DURATION           Command deadline, or bridge operation timeout for stream (default 30s)

wincontrol connects to Windows via RDP or Linux via VNC over SSH: the
stream service holds the connection and the other commands go through it.
Naming --container or --display, or mode = bridge in the RDP settings, uses the
bridge container's FreeRDP window instead.

Coordinates are relative to the desktop, starting at 0,0. Text matches are case-insensitive.
`

type bridge struct {
	container string
	display   string
	window    string
}

func (b bridge) run(ctx context.Context, stdin []byte, command ...string) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	args := []string{"exec", "-e", "DISPLAY=" + b.display}
	if stdin != nil {
		args = append(args, "-i")
	}
	deadline, _ := ctx.Deadline()
	remaining := fmt.Sprintf("%.3fs", max(time.Until(deadline).Seconds(), 0.001))
	args = append(args, b.container, "timeout", "--kill-after=1s", remaining)
	cmd := exec.CommandContext(ctx, "docker", append(args, command...)...)
	if stdin != nil {
		cmd.Stdin = bytes.NewReader(stdin)
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		if detail := strings.TrimSpace(stderr.String()); detail != "" {
			return nil, fmt.Errorf("%s in %s: %w (%s)", command[0], b.container, err, detail)
		}
		return nil, fmt.Errorf("%s in %s: %w", command[0], b.container, err)
	}
	return out, nil
}

func (b *bridge) connect(ctx context.Context) error {
	out, err := b.run(ctx, nil, "xdotool", "search", "--onlyvisible", "--class", "^x?freerdp$")
	if err != nil {
		return fmt.Errorf("find the visible FreeRDP window on display %s: %w", b.display, err)
	}
	windows := strings.Fields(string(out))
	if len(windows) != 1 {
		return fmt.Errorf("expected one visible FreeRDP window on display %s, found %d", b.display, len(windows))
	}
	b.window = windows[0]
	return nil
}

func (b bridge) dimensions(ctx context.Context) (width, height int, err error) {
	out, err := b.run(ctx, nil, "xdotool", "getwindowgeometry", "--shell", b.window)
	if err != nil {
		return 0, 0, err
	}
	for _, line := range strings.Split(string(out), "\n") {
		switch name, value, _ := strings.Cut(line, "="); name {
		case "WIDTH":
			width, _ = strconv.Atoi(value)
		case "HEIGHT":
			height, _ = strconv.Atoi(value)
		}
	}
	if width <= 0 || height <= 0 {
		return 0, 0, errors.New("could not read RDP window dimensions")
	}
	return width, height, nil
}

func (b bridge) screenshot(ctx context.Context, format string) ([]byte, error) {
	args := []string{"import", "-silent", "-window", b.window}
	switch format {
	case "jpeg":
		args = append(args, "-sampling-factor", "4:4:4", "-quality", "92")
	case "webp":
		args = append(args, "-define", "webp:lossless=true", "-define", "webp:exact=true", "-quality", "60")
	}
	data, err := b.run(ctx, nil, append(args, format+":-")...)
	if err != nil {
		return nil, err
	}
	_, encoded, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		return nil, fmt.Errorf("decode screenshot: %w", err)
	}
	if encoded != format {
		return nil, fmt.Errorf("expected %s screenshot, received %s", format, encoded)
	}
	return data, nil
}

func saveScreenshot(path string, data []byte) error {
	if path == "-" {
		_, err := os.Stdout.Write(data)
		return err
	}
	file, err := os.CreateTemp(filepath.Dir(path), ".wincontrol-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return err
	}
	return os.Rename(file.Name(), path)
}

type match struct {
	x, y int
	conf float64
	text string
}

func findText(ctx context.Context, d desktop, image []byte, pattern *regexp.Regexp) ([]match, error) {
	out, err := d.ocr(ctx, image, "tsv")
	if err != nil {
		return nil, err
	}
	header, rows, _ := strings.Cut(string(out), "\n")
	if !strings.HasPrefix(header, "level\t") {
		return nil, errors.New("unexpected OCR output header")
	}

	var matches []match
	var words []match
	var lineID string
	var lineBox match
	addLine := func() {
		if len(words) > 1 {
			texts := make([]string, 0, len(words))
			for _, word := range words {
				texts = append(texts, word.text)
				lineBox.conf += word.conf
			}
			lineBox.text = strings.Join(texts, " ")
			lineBox.conf /= float64(len(words))
			if lineBox.conf > 30 && pattern.MatchString(lineBox.text) {
				matches = append(matches, lineBox)
			}
		}
		words = words[:0]
	}
	for _, line := range strings.Split(rows, "\n") {
		if line == "" {
			continue
		}
		row := strings.SplitN(line, "\t", 12)
		if len(row) != 12 {
			return nil, errors.New("unexpected OCR row format")
		}
		id := strings.Join(row[1:5], "/")
		if row[0] == "4" || lineID != id {
			addLine()
			lineID = id
			lineBox = match{}
		}
		if row[0] != "4" && row[0] != "5" {
			continue
		}
		left, errLeft := strconv.Atoi(row[6])
		top, errTop := strconv.Atoi(row[7])
		width, errWidth := strconv.Atoi(row[8])
		height, errHeight := strconv.Atoi(row[9])
		if err := errors.Join(errLeft, errTop, errWidth, errHeight); err != nil {
			return nil, fmt.Errorf("read OCR coordinates: %w", err)
		}
		center := match{x: left + width/2, y: top + height/2}
		if row[0] == "4" {
			lineBox = center
			continue
		}
		confidence, err := strconv.ParseFloat(row[10], 64)
		if err != nil {
			return nil, fmt.Errorf("read OCR confidence: %w", err)
		}
		center.conf = confidence
		center.text = strings.TrimSpace(row[11])
		if center.text == "" {
			continue
		}
		words = append(words, center)
		if center.conf > 30 && pattern.MatchString(center.text) {
			matches = append(matches, center)
		}
	}
	addLine()
	return matches, nil
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-timer.C:
		return ctx.Err()
	case <-ctx.Done():
		return ctx.Err()
	}
}

func capture(ctx context.Context, d desktop, path string, pattern *regexp.Regexp, wait, details bool) error {
	format := "jpeg"
	switch strings.ToLower(filepath.Ext(path)) {
	case ".webp":
		format = "webp"
	case ".png":
		format = "png"
	}
	if path == "" {
		format = "png"
	}
	for {
		image, err := d.screenshot(ctx, format)
		if err != nil {
			return err
		}
		if pattern != nil {
			matches, err := findText(ctx, d, image, pattern)
			if err != nil {
				return err
			}
			if wait && len(matches) == 0 {
				if err := pause(ctx, 300*time.Millisecond); err != nil {
					return fmt.Errorf("waiting for %q: %w", pattern, err)
				}
				continue
			}
			output := os.Stdout
			if path == "-" || details {
				output = os.Stderr
			}
			for _, hit := range matches {
				fmt.Fprintf(output, "%d\t%d\tconf=%.0f\t%q\n", hit.x, hit.y, hit.conf, hit.text)
			}
		}
		if path != "" {
			if err := saveScreenshot(path, image); err != nil {
				return err
			}
		}
		if details {
			result, err := describeScreenshot(ctx, image)
			if err != nil {
				return fmt.Errorf("screenshot saved to %s: %w", path, err)
			}
			output := os.Stdout
			if path == "-" {
				output = os.Stderr
			}
			_, err = fmt.Fprintln(output, string(result))
			return err
		}
		return nil
	}
}

func run(ctx context.Context, args []string) error {
	global := flag.NewFlagSet("wincontrol", flag.ContinueOnError)
	global.Usage = func() { fmt.Fprint(global.Output(), usage) }
	b := bridge{}
	global.StringVar(&b.container, "container", "codex-windows-rdp-bridge", "RDP container")
	global.StringVar(&b.display, "display", ":98", "X display")
	viewer := global.String("viewer", "http://127.0.0.1:8765", "stream service URL")
	target := global.String("session", "", "open desktop name or ID")
	timeout := global.Duration("timeout", 30*time.Second, "overall deadline")
	if err := global.Parse(args); err != nil {
		return err
	}
	bridgeNamed, targetNamed := false, false
	global.Visit(func(f *flag.Flag) {
		if f.Name == "session" {
			targetNamed = true
		}
		if f.Name == "container" || f.Name == "display" {
			bridgeNamed = true
		}
	})
	if global.NArg() == 0 {
		return errors.New("command required (see --help)")
	}
	if *timeout <= 0 || b.container == "" || strings.HasPrefix(b.container, "-") || b.display == "" {
		return errors.New("provide a positive timeout, container name, and display")
	}

	action := global.Arg(0)
	if action == "version" {
		fmt.Println("wincontrol", version)
		return nil
	}
	management := action == "connect" || action == "disconnect" || action == "sessions" || action == "hosts"
	if targetNamed && (strings.TrimSpace(*target) == "" || management || action == "stream" || bridgeNamed) {
		return errors.New("use --session NAME_OR_ID with a direct desktop command")
	}
	if action == "control-link" && !targetNamed {
		return b.controlLink(global.Args()[1:], *viewer, "")
	}
	// The RDP settings say whether wincontrol connects itself.
	direct := false
	if !bridgeNamed {
		mode, err := rdpMode()
		if err != nil {
			return err
		}
		direct = directMode(mode)
	}
	if !direct && (targetNamed || management) {
		return errors.New("sessions require a direct stream service")
	}
	if !direct {
		if _, err := exec.LookPath("docker"); err != nil {
			return errors.New("bridge mode (mode = bridge, --container or --display) needs the docker CLI, which this system lacks; use a direct desktop connection in the wincontrol container")
		}
	}
	if action == "stream" {
		return serveVideo(ctx, b, direct, *timeout, global.Args()[1:])
	}
	var service *serviceClient
	if direct {
		var err error
		if service, err = newServiceClient(*viewer, b); err != nil {
			return err
		}
	}
	if management || targetNamed {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, *timeout)
		defer cancel()
		if management {
			return service.manage(ctx, action, global.Args()[1:])
		}
		if err := service.target(ctx, *target); err != nil {
			return err
		}
		if action == "control-link" {
			return b.controlLink(global.Args()[1:], *viewer, service.base.Path)
		}
	}
	if action == "upload" {
		if !direct {
			return errors.New("upload requires a direct desktop connection")
		}
		if global.NArg() != 2 {
			return errors.New("usage: wincontrol upload FILE")
		}
		ctx, cancel := context.WithTimeout(ctx, *timeout)
		defer cancel()
		path, err := service.upload(ctx, global.Arg(1))
		if err == nil {
			fmt.Println(path)
		}
		return err
	}
	if action == "reconnect" {
		options := flag.NewFlagSet(action, flag.ContinueOnError)
		options.Usage = global.Usage
		trustNew := options.Bool("trust-new-certificate", false, "trust the certificate the server presents now")
		if err := options.Parse(global.Args()[1:]); err != nil {
			return err
		}
		if options.NArg() != 0 {
			return errors.New("usage: wincontrol reconnect [--trust-new-certificate]")
		}
		ctx, cancel := context.WithTimeout(ctx, max(*timeout, 45*time.Second))
		defer cancel()
		if service != nil {
			if err := service.reconnect(ctx, *trustNew); err != nil {
				if errors.Is(err, errCertificateChanged) {
					return fmt.Errorf("%w: run %s --trust-new-certificate", err, service.reconnectCommand())
				}
				return err
			}
			line, err := service.describe(ctx)
			if err == nil {
				fmt.Println("connected:", line)
			}
			return err
		}
		config, err := loadRDPConfig()
		if err != nil {
			return err
		}
		if err := b.reconnectRDP(ctx, config, *trustNew); err != nil {
			if errors.Is(err, errCertificateChanged) {
				return fmt.Errorf("%w: run wincontrol reconnect --trust-new-certificate", err)
			}
			return err
		}
		if err := b.connect(ctx); err != nil {
			return err
		}
		fmt.Printf("connected to %s as %s: FreeRDP window %s on %s\n", config.host, config.user, b.window, b.display)
		return nil
	}
	options := flag.NewFlagSet(action, flag.ContinueOnError)
	options.Usage = global.Usage
	var path, waitFor string
	var settle time.Duration
	var details bool
	if action != "find" && action != "status" {
		options.BoolVar(&details, "details", false, "describe the saved screenshot with Mirage")
	}
	switch action {
	case "status", "shot", "find":
	case "wait":
		options.StringVar(&path, "shot", "", "screenshot destination")
	case "move", "click", "dbl", "key", "type":
		options.StringVar(&path, "shot", "", "screenshot destination")
		options.StringVar(&waitFor, "wait-for", "", "wait for matching screen text")
		options.DurationVar(&settle, "settle", 0, "delay after the action")
	default:
		return fmt.Errorf("unknown command %q (see --help)", action)
	}
	if err := options.Parse(global.Args()[1:]); err != nil {
		return err
	}
	values := options.Args()
	if settle < 0 {
		return errors.New("settle delay must be nonnegative")
	}

	var x, y int
	switch action {
	case "status":
		if len(values) != 0 {
			return errors.New("usage: wincontrol status")
		}
	case "shot", "wait", "type":
		if len(values) != 1 || values[0] == "" {
			return fmt.Errorf("%s requires one argument (see --help)", action)
		}
		if action == "shot" {
			path = values[0]
		}
		if action == "wait" {
			waitFor = values[0]
		}
	case "find", "key":
		if len(values) == 0 {
			return fmt.Errorf("%s requires at least one argument", action)
		}
	case "move", "click", "dbl":
		if len(values) != 2 {
			return fmt.Errorf("%s requires X and Y", action)
		}
		var xErr, yErr error
		x, xErr = strconv.Atoi(values[0])
		y, yErr = strconv.Atoi(values[1])
		if xErr != nil || yErr != nil || x < 0 || y < 0 {
			return errors.New("coordinates must be nonnegative integers")
		}
	}
	if details && path == "" {
		return errors.New("--details requires a screenshot destination (use --shot FILE)")
	}
	var pattern *regexp.Regexp
	if waitFor != "" || action == "find" {
		expression := waitFor
		if action == "find" {
			expression = strings.Join(values, "|")
		}
		var err error
		pattern, err = regexp.Compile("(?i:" + expression + ")")
		if err != nil {
			return fmt.Errorf("invalid text pattern: %w", err)
		}
	}

	ctx, cancel := context.WithTimeout(ctx, *timeout)
	defer cancel()
	var d desktop = service
	if service == nil {
		if err := b.connect(ctx); err != nil {
			return err
		}
		d = &b
	}
	switch action {
	case "status":
		line, err := d.describe(ctx)
		if err == nil {
			fmt.Println(line)
		}
		return err
	case "move", "click", "dbl":
		width, height, err := d.size(ctx)
		if err != nil {
			return err
		}
		if x >= width || y >= height {
			return fmt.Errorf("coordinates (%d,%d) are outside the %dx%d desktop", x, y, width, height)
		}
		if err := d.point(ctx, action, x, y); err != nil {
			return err
		}
	case "key":
		if err := d.keys(ctx, values...); err != nil {
			return err
		}
	case "type":
		if err := d.text(ctx, values[0], 40); err != nil {
			return err
		}
	}
	if path == "" && pattern == nil {
		return nil
	}
	if settle > 0 {
		if err := pause(ctx, settle); err != nil {
			return err
		}
	}
	return capture(ctx, d, path, pattern, waitFor != "", details)
}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := run(ctx, os.Args[1:]); err != nil && !errors.Is(err, flag.ErrHelp) {
		fmt.Fprintln(os.Stderr, "wincontrol:", err)
		os.Exit(1)
	}
}
