package main

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

//go:embed viewer.html
var viewer []byte

//go:embed hosts.html
var hostsPage []byte

// Each reader holds at most one pending frame. A slow reader skips frames.
type videoFeed struct {
	pixelReaders int                  // lossless VNC viewers, guarded by mu
	gpu          map[bool]*gpuStream  // by gpuStream.full
	behind       map[string]time.Time // stream ids dropped from hardware video for falling behind, and when
	fullVideo    bool                 // the mode for viewers that do not ask for one
	ctx          context.Context
	bridge       bridge
	direct       *directSession // set when wincontrol is the RDP client
	fps          int
	timeout      time.Duration
	mu           sync.Mutex
	lastFrame    time.Time
	streams      map[string]*streamStats
	readers      map[chan []byte]struct{}
	stop         context.CancelFunc
	workers      sync.WaitGroup
}

func (v *videoFeed) subscribe() (chan []byte, func()) {
	v.mu.Lock()
	defer v.mu.Unlock()
	frames := make(chan []byte, 1)
	v.readers[frames] = struct{}{}
	if len(v.readers) == 1 {
		ctx, cancel := context.WithCancel(v.ctx)
		v.stop = cancel
		v.workers.Add(1)
		go func() {
			defer v.workers.Done()
			v.produce(ctx)
		}()
	}
	return frames, func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		delete(v.readers, frames)
		if len(v.readers) == 0 {
			v.stop()
		}
	}
}

func (v *videoFeed) publish(frame []byte) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.lastFrame = time.Now()
	for ch := range v.readers {
		select {
		case <-ch:
		default:
		}
		ch <- frame
	}
}

func (v *videoFeed) produce(ctx context.Context) {
	if v.direct != nil {
		for ctx.Err() == nil {
			if width, height, ok := v.direct.size(); ok {
				_, err := v.grabFrames(ctx, rawVideoInput(width, height, v.fps), func(ctx context.Context, out io.Writer) error {
					return v.direct.feed(ctx, out, width, height, v.fps, false)
				})
				if err != nil && ctx.Err() == nil && !errors.Is(err, errNotConnected) && !errors.Is(err, errDesktopResized) {
					log.Printf("capture: %v", err)
				}
			}
			_ = pause(ctx, 250*time.Millisecond)
		}
		return
	}
	probe, cancel := context.WithTimeout(ctx, v.timeout)
	hostX, _ := v.bridge.hostDisplay(probe)
	cancel()
	for ctx.Err() == nil {
		b := v.bridge
		probe, cancel := context.WithTimeout(ctx, v.timeout)
		err := b.connect(probe)
		cancel()
		if err == nil {
			if hostX {
				var published bool
				published, err = v.grabX11(ctx, b)
				// Capture that ends because the window went away resumes on
				// the host when the window returns.
				if err != nil && ctx.Err() == nil && !published && b.present(ctx) {
					log.Printf("X11 video capture failed (%v), switching to bridge capture", err)
					hostX = false
				}
			} else {
				err = v.grabBridge(ctx, b)
			}
		}
		if ctx.Err() == nil {
			if err != nil {
				log.Printf("capture: %v", err)
			}
			_ = pause(ctx, time.Second)
		}
	}
}

func (v *videoFeed) grabX11(parent context.Context, b bridge) (published bool, err error) {
	return v.grabFrames(parent, []string{"-f", "x11grab", "-framerate", strconv.Itoa(v.fps), "-window_id", b.window, "-i", b.display}, nil)
}

// FFmpeg input options for raw BGRX frames written to its standard input.
func rawVideoInput(width, height, fps int) []string {
	return []string{"-f", "rawvideo", "-pixel_format", "bgr0", "-video_size", fmt.Sprintf("%dx%d", width, height), "-framerate", strconv.Itoa(fps), "-i", "pipe:0"}
}

// Starts FFmpeg. With feed set, feed writes FFmpeg's standard input until it
// returns. The returned function ends FFmpeg and the feed, and reports why
// the feed stopped.
func startFFmpeg(ctx context.Context, args []string, feed func(context.Context, io.Writer) error) (io.Reader, func() error, error) {
	ctx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(ctx, "ffmpeg", args...)
	cmd.Stderr = os.Stderr
	var stdin io.WriteCloser
	var err error
	if feed != nil {
		if stdin, err = cmd.StdinPipe(); err != nil {
			cancel()
			return nil, nil, err
		}
	}
	out, err := cmd.StdoutPipe()
	if err == nil {
		err = cmd.Start()
	}
	if err != nil {
		cancel()
		return nil, nil, err
	}
	fed := make(chan error, 1)
	if feed != nil {
		go func() {
			err := feed(ctx, stdin)
			// The end of the input ends FFmpeg.
			stdin.Close()
			fed <- err
		}()
	} else {
		fed <- nil
	}
	return out, func() error {
		cancel()
		cmd.Wait()
		// Writing fails once FFmpeg has gone; that is not why it went.
		if err := <-fed; err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, os.ErrClosed) && !errors.Is(err, syscall.EPIPE) {
			return err
		}
		return nil
	}, nil
}

// Reports whether the feed's error, rather than err, says why FFmpeg ended.
func feedExplains(err, fed error) bool {
	return err == nil || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(fed, errNotConnected) || errors.Is(fed, errDesktopResized)
}

// Encodes the input as Motion JPEG and publishes each frame.
func (v *videoFeed) grabFrames(ctx context.Context, input []string, feed func(context.Context, io.Writer) error) (published bool, err error) {
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "fatal"}, input...)
	out, stop, err := startFFmpeg(ctx, append(args, "-c:v", "mjpeg", "-threads", "1", "-q:v", "4", "-f", "mpjpeg", "pipe:1"), feed)
	if err != nil {
		return false, err
	}
	defer func() {
		if fed := stop(); fed != nil && feedExplains(err, fed) {
			err = fed
		}
	}()
	reader := multipart.NewReader(out, "ffmpeg")
	for {
		part, err := reader.NextPart()
		if err != nil {
			return published, err
		}
		const maxFrameSize = 64 << 20
		frame, err := io.ReadAll(io.LimitReader(part, maxFrameSize+1))
		if err != nil {
			return published, err
		}
		if len(frame) > maxFrameSize {
			return published, errors.New("video frame exceeds 64 MiB")
		}
		v.publish(frame)
		published = true
	}
}

func (v *videoFeed) grabBridge(ctx context.Context, b bridge) error {
	ticker := time.NewTicker(time.Second / time.Duration(v.fps))
	defer ticker.Stop()
	for {
		capture, cancel := context.WithTimeout(ctx, v.timeout)
		frame, err := b.run(capture, nil, "import", "-silent", "-window", b.window, "-quality", "82", "jpeg:-")
		cancel()
		if err != nil {
			return err
		}
		v.publish(frame)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Protected by videoFeed.mu. Keep enough send times for the maximum
// configured rate, with room for a burst of frames.
type streamStats struct {
	sent     [120]time.Time
	next     int
	lastSent time.Time
}

func (s *streamStats) record(now time.Time) {
	s.sent[s.next] = now
	s.next = (s.next + 1) % len(s.sent)
	s.lastSent = now
}

func (v *videoFeed) status(w http.ResponseWriter, r *http.Request) {
	result := struct {
		Live     bool       `json:"live"`
		FPS      int        `json:"fps"`
		LastSent *time.Time `json:"lastSent,omitempty"`
		// The viewer can start the RDP connection again.
		Reconnect bool `json:"reconnect"`
		// Some viewer received a frame recently, whatever this one sees.
		Desktop bool `json:"desktop"`
		// Why wincontrol's own RDP connection is down.
		Problem      string `json:"problem,omitempty"`
		Direct       bool   `json:"direct,omitempty"`
		Connected    bool   `json:"connected,omitempty"`
		Waiting      bool   `json:"waiting,omitempty"`
		Protocol     string `json:"protocol,omitempty"`
		SessionTaken bool   `json:"sessionTaken,omitempty"`
		Width        int    `json:"width,omitempty"`
		Height       int    `json:"height,omitempty"`
	}{}
	if config, err := loadRDPConfig(); err == nil && config.missing() == "" {
		result.Reconnect = true
	}
	if v.direct != nil {
		state := v.direct.state()
		result.Protocol = state.Protocol
		result.Direct, result.Connected = true, state.Connected
		result.Problem, result.Waiting, result.SessionTaken = state.Problem, state.Waiting, state.SessionTaken
		result.Width, result.Height = state.Width, state.Height
	}
	v.mu.Lock()
	now := time.Now()
	result.Desktop = now.Sub(v.lastFrame) < 3*time.Second
	if id := r.URL.Query().Get("stream"); id == "" {
		result.Live = now.Sub(v.lastFrame) < 3*time.Second
	} else if stream := v.streams[id]; stream != nil && !stream.lastSent.IsZero() {
		lastSent := stream.lastSent
		result.LastSent = &lastSent
		result.Live = now.Sub(lastSent) < 3*time.Second
		cutoff := now.Add(-time.Second)
		for _, sent := range stream.sent {
			if sent.After(cutoff) {
				result.FPS++
			}
		}
	}
	v.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(result)
}

func (v *videoFeed) trackStream(r *http.Request) (*streamStats, func()) {
	var stats *streamStats
	id := r.URL.Query().Get("stream")
	if len(id) == 32 {
		stats = &streamStats{}
		v.mu.Lock()
		v.streams[id] = stats
		v.mu.Unlock()
		return stats, func() {
			v.mu.Lock()
			defer v.mu.Unlock()
			if v.streams[id] == stats {
				delete(v.streams, id)
			}
		}
	}
	return nil, func() {}
}

func (v *videoFeed) stream(w http.ResponseWriter, r *http.Request) {
	frames, unsubscribe := v.subscribe()
	defer unsubscribe()
	stats, finish := v.trackStream(r)
	defer finish()
	browser := r.URL.Path == "/frames"
	if browser {
		w.Header().Set("Content-Type", "application/octet-stream")
		if conn, ok := r.Context().Value(videoConnKey{}).(*net.TCPConn); ok {
			// Keep the kernel from queuing seconds of full frames on slower links.
			_ = conn.SetWriteBuffer(64 << 10)
		}
	} else {
		w.Header().Set("Content-Type", "multipart/x-mixed-replace; boundary=wincontrol")
	}
	var previous []byte
	var lastWrite time.Time
	controller := http.NewResponseController(w)
	for {
		select {
		case <-r.Context().Done():
			return
		case <-v.ctx.Done():
			return
		case frame := <-frames:
			if browser && time.Since(lastWrite) < time.Second && bytes.Equal(frame, previous) {
				continue
			}
			controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if browser {
				var size [4]byte
				binary.BigEndian.PutUint32(size[:], uint32(len(frame)))
				if _, err := w.Write(size[:]); err != nil {
					return
				}
			} else if _, err := fmt.Fprintf(w, "--wincontrol\r\nContent-Type: image/jpeg\r\nContent-Length: %d\r\n\r\n", len(frame)); err != nil {
				return
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			if !browser {
				if _, err := io.WriteString(w, "\r\n"); err != nil {
					return
				}
			}
			if controller.Flush() != nil {
				return
			}
			lastWrite = time.Now()
			if browser {
				previous = frame
			}
			if stats != nil {
				v.mu.Lock()
				stats.record(lastWrite)
				v.mu.Unlock()
			}
			controller.SetWriteDeadline(time.Time{})
		}
	}
}

type videoConnKey struct{}

// Auto mode attaches only to the loopback camera bearing our configured label.
func cameraDevice(setting string) string {
	if setting != "auto" {
		return setting
	}
	names, _ := filepath.Glob("/sys/devices/virtual/video4linux/video*/name")
	for _, name := range names {
		label, err := os.ReadFile(name)
		if err == nil && strings.TrimSpace(string(label)) == "WinControl RDP" {
			return "/dev/" + filepath.Base(filepath.Dir(name))
		}
	}
	return ""
}

// Reports whether FFmpeg can run this input and filter for one frame.
func ffmpegWorks(ctx context.Context, input []string, filter string) bool {
	probe, stop := context.WithTimeout(ctx, 10*time.Second)
	defer stop()
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "fatal"}, input...)
	return exec.CommandContext(probe, "ffmpeg", append(args, "-vf", filter, "-frames:v", "1", "-f", "null", "-")...).Run() == nil
}

// A host-network bridge feeds the webcam straight from its X display and
// converts the frames to NV12 on the GPU. Every path writes limited-range
// NV12, so the camera keeps its format when the feed restarts on another path.
func cameraLoop(ctx context.Context, b bridge, direct *directSession, setting, url string, fps int) {
	const (
		gpuPath = iota
		softwarePath
		feedPath
	)
	const even = "pad=ceil(iw/2)*2:ceil(ih/2)*2,"
	const gpuFilter = even + "hwupload,scale_vaapi=format=nv12:out_color_matrix=smpte170m:out_range=tv,hwmap=mode=read,format=nv12"
	const softwareFilter = even + "format=nv12"
	rate := strconv.Itoa(fps)
	path := gpuPath
	for ctx.Err() == nil {
		if device := cameraDevice(setting); device != "" {
			probe, stop := context.WithTimeout(ctx, 5*time.Second)
			var host, ready bool
			if direct != nil {
				// wincontrol's own connection feeds the webcam from the
				// Motion JPEG feed.
				ready = direct.current() != nil
			} else {
				var err error
				host, err = b.hostDisplay(probe)
				// While the RDP window is away, wait for it. The Motion JPEG feed
				// would keep the webcam on software encoding after it returns.
				ready = err == nil && (!host || b.connect(probe) == nil)
			}
			stop()
			if ready {
				grab := []string{"-f", "x11grab", "-framerate", rate, "-window_id", b.window, "-i", b.display}
				gpuInput := append([]string{"-vaapi_device", renderNode}, grab...)
				// JPEG is full range and stays so unless converted.
				source, filter := "Motion JPEG feed", even+"scale=out_range=tv,format=nv12"
				input := []string{"-f", "mpjpeg", "-analyzeduration", "0", "-probesize", "32768", "-r", rate, "-i", url}
				switch {
				case host && path == gpuPath:
					source, input, filter = "X11 capture, GPU conversion", gpuInput, gpuFilter
				case host && path == softwarePath:
					source, input, filter = "X11 capture, software conversion", grab, softwareFilter
				}
				run, stopRun := context.WithCancel(ctx)
				// A run on a lesser path has no natural end. Check the GPU
				// path each minute and restart on it once it works.
				restored, checked := false, make(chan struct{})
				go func() {
					defer close(checked)
					for host && path != gpuPath && pause(run, time.Minute) == nil {
						if ffmpegWorks(run, gpuInput, gpuFilter) {
							restored = true
							stopRun()
						}
					}
				}()
				// Errors are logged: they say why a device refused the feed.
				args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "error"}, input...)
				cmd := exec.CommandContext(run, "ffmpeg", append(args, "-vf", filter, "-c:v", "rawvideo", "-threads", "1", "-r", rate, "-f", "v4l2", device)...)
				cmd.Stderr = os.Stderr
				log.Printf("feeding webcam %s (%s)", device, source)
				started := time.Now()
				err := cmd.Run()
				stopRun()
				<-checked
				if err != nil && ctx.Err() == nil && !restored {
					log.Printf("webcam %s: %v", device, err)
				}
				quick := err != nil && time.Since(started) < 10*time.Second
				if restored || !host || !quick || ctx.Err() != nil || !b.present(ctx) {
					path = gpuPath
				} else {
					// The run failed at once with the window in place. The
					// webcam device may be at fault, so step down only when
					// the path itself fails without the device.
					if path == gpuPath && !ffmpegWorks(ctx, gpuInput, gpuFilter) {
						path = softwarePath
					}
					if path == softwarePath && !ffmpegWorks(ctx, grab, softwareFilter) {
						path = feedPath
					}
				}
			}
		}
		_ = pause(ctx, 2*time.Second)
	}
}

func serveVideo(ctx context.Context, b bridge, direct bool, timeout time.Duration, args []string) error {
	flags := flag.NewFlagSet("stream", flag.ContinueOnError)
	address := flags.String("listen", "0.0.0.0:8765", "viewer listen address")
	device := flags.String("device", "auto", "webcam: auto, off, or a V4L2 loopback device path")
	fps := flags.Int("fps", 60, "capture rate (1-60 frames per second)")
	video := flags.String("video", "diff", "browser video unless a viewer chooses: diff sends changed frames only, full sends every frame with a full image each second")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *fps < 1 || *fps > 60 || (*video != "diff" && *video != "full") {
		return errors.New("usage: wincontrol stream [--listen HOST:PORT] [--device auto|off|/dev/videoN] [--fps 1..60] [--video diff|full]")
	}
	if *device != "off" && *device != "auto" {
		info, err := os.Stat(*device)
		if err != nil {
			return fmt.Errorf("webcam %s: %w", *device, err)
		}
		if info.Mode()&os.ModeCharDevice == 0 {
			return fmt.Errorf("%s must be a V4L2 character device", *device)
		}
	}
	if direct {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return fmt.Errorf("a direct desktop connection needs host FFmpeg to send video: %w", err)
		}
	} else if *device != "off" {
		if _, err := exec.LookPath("ffmpeg"); err != nil {
			return fmt.Errorf("webcam output needs host FFmpeg: %w", err)
		}
	}
	network := "tcp"
	host, _, err := net.SplitHostPort(*address)
	if err != nil {
		return fmt.Errorf("viewer address: %w", err)
	}
	if net.ParseIP(host).To4() != nil {
		network = "tcp4"
	}
	listener, err := net.Listen(network, *address)
	if err != nil {
		return err
	}
	defer listener.Close()
	endpoint := listener.Addr().(*net.TCPAddr)
	ip := endpoint.IP
	if ip.IsUnspecified() {
		ip = net.IPv4(127, 0, 0, 1)
		if endpoint.IP.To4() == nil {
			ip = net.IPv6loopback
		}
	}
	url := "http://" + net.JoinHostPort(ip.String(), strconv.Itoa(endpoint.Port))
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var session *directSession
	if direct {
		session = startDirect(ctx)
		defer func() {
			cancel()
			<-session.done
		}()
	}
	feed := &videoFeed{ctx: ctx, bridge: b, direct: session, fps: *fps, timeout: timeout, gpu: make(map[bool]*gpuStream), behind: make(map[string]time.Time), fullVideo: *video == "full", readers: make(map[chan []byte]struct{}), streams: make(map[string]*streamStats)}
	token, err := b.controlToken(strconv.Itoa(endpoint.Port), true)
	if err != nil {
		return fmt.Errorf("initialize browser control: %w", err)
	}
	mux := http.NewServeMux()
	control := &desktopControl{feed: feed, token: token, slot: make(chan struct{}, 1), worker: inputWorker{bridge: b}}
	defer control.close()
	mux.HandleFunc("GET /hosts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(hostsPage)
	})
	mux.HandleFunc("GET /api/hosts", control.savedHosts)
	mux.HandleFunc("POST /api/hosts", control.savedHosts)
	mux.HandleFunc("DELETE /api/hosts", control.savedHosts)
	mux.HandleFunc("POST /api/hosts/{id}/connect", control.connectHost)
	mux.HandleFunc("GET /api/hosts/scan", control.scanHosts)
	mux.HandleFunc("GET /input", control.serve)
	mux.HandleFunc("POST /rdp/reconnect", control.reconnect)
	mux.HandleFunc("POST /rdp/resolution", control.changeResolution)
	mux.HandleFunc("POST /screenshot", feed.screenshotHandler())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewer)
	})
	mux.HandleFunc("GET /stream.mjpeg", feed.stream)
	mux.HandleFunc("GET /desktop.mp4", feed.gpuVideo)
	mux.HandleFunc("GET /frames", feed.stream)
	mux.HandleFunc("GET /pixels", feed.pixels)
	mux.HandleFunc("GET /status", feed.status)
	mux.HandleFunc("GET /audio", control.streamAudio)
	mux.HandleFunc("GET /api/upload", control.uploadFile)
	mux.HandleFunc("POST /api/upload", control.uploadFile)
	mux.HandleFunc("GET /api/state", control.apiState)
	mux.HandleFunc("GET /api/screenshot", control.apiScreenshot)
	mux.HandleFunc("POST /api/input", control.apiInput)
	server := &http.Server{
		ConnContext: func(ctx context.Context, conn net.Conn) context.Context {
			return context.WithValue(ctx, videoConnKey{}, conn)
		},
		ReadHeaderTimeout: 5 * time.Second,
		IdleTimeout:       30 * time.Second,
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Cross-Origin-Resource-Policy", "same-origin")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			// Some browsers do not let 'self' cover the input WebSocket.
			sockets := ""
			if !strings.ContainsFunc(r.Host, func(c rune) bool {
				return !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.ContainsRune(".-:[]", c))
			}) && r.Host != "" {
				sockets = " ws://" + r.Host + " wss://" + r.Host
			}
			w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; media-src blob: 'self'; connect-src 'self'"+sockets+"; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
			if endpoint.IP.IsLoopback() {
				host, _, _ := net.SplitHostPort(r.Host)
				if host != "localhost" && !net.ParseIP(host).IsLoopback() {
					http.Error(w, "Use the loopback viewer address", http.StatusForbidden)
					return
				}
			}
			mux.ServeHTTP(w, r)
		}),
	}
	if direct {
		log.Printf("Desktop viewer at %s (listening on %s), direct connection", url, listener.Addr())
	} else {
		log.Printf("RDP viewer at %s (listening on %s), showing %s on %s", url, listener.Addr(), b.container, b.display)
	}
	var camera sync.WaitGroup
	if *device != "off" {
		camera.Add(1)
		go func() {
			defer camera.Done()
			cameraLoop(ctx, b, session, *device, url+"/stream.mjpeg", *fps)
		}()
	}
	stopped := make(chan struct{})
	go func() {
		defer close(stopped)
		<-ctx.Done()
		shutdown, end := context.WithTimeout(context.Background(), 6*time.Second)
		defer end()
		if err := server.Shutdown(shutdown); err != nil {
			server.Close()
		}
	}()
	err = server.Serve(listener)
	cancel()
	<-stopped
	camera.Wait()
	feed.workers.Wait()
	if errors.Is(err, http.ErrServerClosed) {
		return nil
	}
	return err
}
