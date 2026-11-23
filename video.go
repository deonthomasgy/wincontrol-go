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
	"time"
)

//go:embed viewer.html
var viewer []byte

// Each reader holds at most one pending frame. A slow reader skips frames.
type videoFeed struct {
	ctx       context.Context
	bridge    bridge
	fps       int
	timeout   time.Duration
	mu        sync.Mutex
	lastFrame time.Time
	streams   map[string]*streamStats
	readers   map[chan []byte]struct{}
	stop      context.CancelFunc
	workers   sync.WaitGroup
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
	// A host-network bridge shares its abstract X11 socket with the host.
	probe, cancel := context.WithTimeout(ctx, v.timeout)
	mode, _ := exec.CommandContext(probe, "docker", "inspect", "--format", "{{.HostConfig.NetworkMode}}", v.bridge.container).Output()
	cancel()
	hostX := strings.TrimSpace(string(mode)) == "host" && strings.HasPrefix(v.bridge.display, ":")
	for ctx.Err() == nil {
		b := v.bridge
		probe, cancel := context.WithTimeout(ctx, v.timeout)
		err := b.connect(probe)
		cancel()
		if err == nil {
			if hostX {
				err = v.grabX11(ctx, b)
				if err != nil && ctx.Err() == nil {
					log.Printf("X11 video capture ended (%v), switching to bridge capture", err)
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

func (v *videoFeed) grabX11(parent context.Context, b bridge) error {
	ctx, cancel := context.WithCancel(parent)
	cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "fatal",
		"-f", "x11grab", "-framerate", strconv.Itoa(v.fps), "-window_id", b.window, "-i", b.display,
		"-c:v", "mjpeg", "-threads", "1", "-q:v", "4", "-f", "mpjpeg", "pipe:1")
	cmd.Stderr = os.Stderr
	out, err := cmd.StdoutPipe()
	if err != nil {
		cancel()
		return err
	}
	if err := cmd.Start(); err != nil {
		cancel()
		return err
	}
	defer func() {
		cancel()
		cmd.Wait()
	}()
	reader := multipart.NewReader(out, "ffmpeg")
	for {
		part, err := reader.NextPart()
		if err != nil {
			return err
		}
		const maxFrameSize = 64 << 20
		frame, err := io.ReadAll(io.LimitReader(part, maxFrameSize+1))
		if err != nil {
			return err
		}
		if len(frame) > maxFrameSize {
			return errors.New("video frame exceeds 64 MiB")
		}
		v.publish(frame)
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
	}{}
	v.mu.Lock()
	now := time.Now()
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

func (v *videoFeed) stream(w http.ResponseWriter, r *http.Request) {
	frames, unsubscribe := v.subscribe()
	defer unsubscribe()
	var stats *streamStats
	id := r.URL.Query().Get("stream")
	if len(id) == 32 {
		stats = &streamStats{}
		v.mu.Lock()
		v.streams[id] = stats
		v.mu.Unlock()
		defer func() {
			v.mu.Lock()
			defer v.mu.Unlock()
			if v.streams[id] == stats {
				delete(v.streams, id)
			}
		}()
	}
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

func cameraLoop(ctx context.Context, setting, url string, fps int) {
	for ctx.Err() == nil {
		device := cameraDevice(setting)
		if device != "" {
			rate := strconv.Itoa(fps)
			cmd := exec.CommandContext(ctx, "ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "error",
				"-f", "mpjpeg", "-analyzeduration", "0", "-probesize", "32768", "-r", rate, "-i", url,
				"-vf", "pad=ceil(iw/2)*2:ih", "-c:v", "rawvideo", "-threads", "1",
				"-pix_fmt", "yuyv422", "-r", rate, "-f", "v4l2", device)
			cmd.Stderr = os.Stderr
			log.Printf("feeding webcam %s", device)
			if err := cmd.Run(); err != nil && ctx.Err() == nil {
				log.Printf("webcam %s: %v", device, err)
			}
		}
		_ = pause(ctx, 2*time.Second)
	}
}

func serveVideo(ctx context.Context, b bridge, timeout time.Duration, args []string) error {
	flags := flag.NewFlagSet("stream", flag.ContinueOnError)
	address := flags.String("listen", "0.0.0.0:8765", "viewer listen address")
	device := flags.String("device", "auto", "webcam: auto, off, or a V4L2 loopback device path")
	fps := flags.Int("fps", 60, "capture rate (1-60 frames per second)")
	if err := flags.Parse(args); err != nil {
		return err
	}
	if flags.NArg() != 0 || *fps < 1 || *fps > 60 {
		return errors.New("usage: wincontrol stream [--listen HOST:PORT] [--device auto|off|/dev/videoN] [--fps 1..60]")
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
	if *device != "off" {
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
	feed := &videoFeed{ctx: ctx, bridge: b, fps: *fps, timeout: timeout, readers: make(map[chan []byte]struct{}), streams: make(map[string]*streamStats)}
	token, err := b.controlToken(strconv.Itoa(endpoint.Port), true)
	if err != nil {
		return fmt.Errorf("initialize browser control: %w", err)
	}
	mux := http.NewServeMux()
	input, releaseDrag := feed.inputHandler(token)
	defer releaseDrag()
	mux.HandleFunc("POST /input", input)
	mux.HandleFunc("POST /screenshot", feed.screenshotHandler())
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(viewer)
	})
	mux.HandleFunc("GET /stream.mjpeg", feed.stream)
	mux.HandleFunc("GET /frames", feed.stream)
	mux.HandleFunc("GET /status", feed.status)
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
			w.Header().Set("Content-Security-Policy", "default-src 'none'; img-src 'self'; connect-src 'self'; style-src 'unsafe-inline'; script-src 'unsafe-inline'; frame-ancestors 'none'")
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
	log.Printf("RDP viewer at %s (listening on %s)", url, listener.Addr())
	var camera sync.WaitGroup
	if *device != "off" {
		camera.Add(1)
		go func() {
			defer camera.Done()
			cameraLoop(ctx, *device, url+"/stream.mjpeg", *fps)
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
