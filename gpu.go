package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os/exec"
	"strconv"
	"strings"
	"time"
)

// VAAPI converts and encodes captured frames on the host GPU.
const renderNode = "/dev/dri/renderD128"

var errNoHardwareVideo = errors.New("hardware video unsupported")

// A viewer this many frames behind is dropped and reconnects.
const viewerBacklog = 600

// One shared encoder for all viewers of a video mode. Protected by videoFeed.mu.
type gpuStream struct {
	// Full video sends every captured frame and a keyframe each second.
	// Otherwise only changed frames are sent, with a keyframe every ten
	// seconds of sent video.
	full   bool
	cancel context.CancelFunc
	// Each viewer's queue and the stream id it gave, if any.
	viewers map[chan []byte]string
	init    []byte
	// Fragments from the newest keyframe on. A viewer that joins receives
	// them first and so starts with the current picture. Nil until the first
	// keyframe, and between an oversized group and the next keyframe.
	recent     [][]byte
	recentSize int
	// The current group was too large to keep, so a viewer cannot join it.
	oversized bool
	// Reply for viewers that received no video: 501 sends the browser to the
	// JPEG viewer, 503 asks it to try hardware video again.
	status int
}

// A host-network bridge shares its abstract X11 socket with the host.
func (b bridge) hostDisplay(ctx context.Context) (bool, error) {
	if !strings.HasPrefix(b.display, ":") {
		return false, nil
	}
	mode, err := exec.CommandContext(ctx, "docker", "inspect", "--format", "{{.HostConfig.NetworkMode}}", b.container).Output()
	if err != nil {
		return false, fmt.Errorf("inspect %s: %w", b.container, err)
	}
	return strings.TrimSpace(string(mode)) == "host", nil
}

// Reports whether the captured window is still the visible FreeRDP window.
func (b bridge) present(ctx context.Context) bool {
	probe, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	current := b
	return current.connect(probe) == nil && current.window == b.window
}

func (v *videoFeed) gpuVideo(w http.ResponseWriter, r *http.Request) {
	full := v.fullVideo
	switch r.URL.Query().Get("video") {
	case "":
	case "full":
		full = true
	case "diff":
		full = false
	default:
		http.Error(w, "video must be full or diff", http.StatusBadRequest)
		return
	}
	v.mu.Lock()
	if v.ctx.Err() != nil {
		v.mu.Unlock()
		http.Error(w, "Hardware video unavailable", http.StatusServiceUnavailable)
		return
	}
	id := r.URL.Query().Get("stream")
	if len(id) != 32 {
		id = ""
	}
	if _, slow := v.behind[id]; slow {
		// This viewer's link is slower than the video. The JPEG viewer skips
		// frames, so it stays current.
		delete(v.behind, id)
		v.mu.Unlock()
		http.Error(w, "This connection is too slow for hardware video", http.StatusNotImplemented)
		return
	}
	g := v.gpu[full]
	if g != nil && g.oversized {
		// Video that starts between keyframes cannot be decoded, and the next
		// keyframe may be minutes away. Start a new encoder; the old one's
		// viewers reconnect and join it. With full video the next keyframe is
		// at most a second away, so the viewer waits for it instead.
		g.cancel()
		g = nil
	}
	if g == nil {
		ctx, cancel := context.WithCancel(v.ctx)
		g = &gpuStream{full: full, cancel: cancel, viewers: make(map[chan []byte]string), status: http.StatusServiceUnavailable}
		v.gpu[full] = g
		v.workers.Add(1)
		go func() {
			defer v.workers.Done()
			err := v.encodeGPU(ctx, g)
			if ctx.Err() == nil && err != nil && !errors.Is(err, errNotConnected) && !errors.Is(err, errDesktopResized) {
				log.Printf("GPU capture: %v", err)
			}
			cancel()
			v.mu.Lock()
			defer v.mu.Unlock()
			if errors.Is(err, errNoHardwareVideo) {
				g.status = http.StatusNotImplemented
			}
			for c := range g.viewers {
				close(c)
				delete(g.viewers, c)
			}
			if v.gpu[full] == g {
				delete(v.gpu, full)
			}
		}()
	}
	ch := make(chan []byte, 1+len(g.recent)+viewerBacklog)
	g.viewers[ch] = id
	if g.init != nil {
		ch <- g.init
		for _, fragment := range g.recent {
			ch <- fragment
		}
	}
	// The initialization segment and replayed fragments are not new frames.
	uncounted := 1 + len(g.recent)
	// The page jumps to the newest frame once it has received this much.
	replay := 0
	if g.init != nil {
		replay = len(g.init) + g.recentSize
	}
	v.mu.Unlock()
	defer func() {
		v.mu.Lock()
		defer v.mu.Unlock()
		delete(g.viewers, ch)
		if len(g.viewers) == 0 {
			g.cancel()
			if v.gpu[full] == g {
				delete(v.gpu, full)
			}
		}
	}()
	stats, finish := v.trackStream(r)
	defer finish()
	ctl := http.NewResponseController(w)
	w.Header().Set("Content-Type", "video/mp4")
	mode := "diff"
	if full {
		mode = "full"
	}
	w.Header().Set("X-WinControl-Video", mode)
	w.Header().Set("X-WinControl-Replay", strconv.Itoa(replay))
	if conn, ok := r.Context().Value(videoConnKey{}).(*net.TCPConn); ok {
		// A small kernel queue lets a viewer on a slow link fall behind here,
		// where it is noticed, and still holds a whole keyframe.
		_ = conn.SetWriteBuffer(256 << 10)
	}
	started := false
	for {
		select {
		case <-r.Context().Done():
			return
		case <-v.ctx.Done():
			return
		case data, open := <-ch:
			if !open {
				if !started {
					v.mu.Lock()
					status := g.status
					v.mu.Unlock()
					if status == http.StatusServiceUnavailable {
						w.Header().Set("Retry-After", "1")
					}
					http.Error(w, "Hardware video unavailable", status)
				}
				return
			}
			// Send everything already queued in one write. Fragments are
			// shared between viewers, so the first append must copy.
			sent := 1
			data = data[:len(data):len(data)]
		queued:
			for len(data) < 64<<10 {
				select {
				case more, ok := <-ch:
					if !ok {
						break queued
					}
					data = append(data, more...)
					sent++
				default:
					break queued
				}
			}
			ctl.SetWriteDeadline(time.Now().Add(5 * time.Second))
			if _, err := w.Write(data); err != nil || ctl.Flush() != nil {
				return
			}
			ctl.SetWriteDeadline(time.Time{})
			started = true
			counted := max(0, sent-uncounted)
			uncounted = max(0, uncounted-sent)
			if counted > 0 && stats != nil {
				v.mu.Lock()
				for now := time.Now(); counted > 0; counted-- {
					stats.record(now)
				}
				v.mu.Unlock()
			}
		}
	}
}

// Notes that a viewer could not keep up with hardware video. Requires v.mu.
func (v *videoFeed) fellBehind(id string) {
	now := time.Now()
	for other, since := range v.behind {
		// A viewer reconnects within a second. One that never did is gone.
		if now.Sub(since) > time.Minute {
			delete(v.behind, other)
		}
	}
	v.behind[id] = now
}

// Captures the RDP window from the host X display, encodes it on the GPU, and
// publishes fragmented MP4: one initialization segment, then one fragment per
// frame. Unless the stream is full video, only frames that differ from the
// last one sent are encoded, plus four a second while the desktop is still.
func (v *videoFeed) encodeGPU(ctx context.Context, g *gpuStream) error {
	var width, height int
	var input []string
	var feed func(context.Context, io.Writer) error
	// Reports whether the desktop is still there, at the same size.
	var present func() bool
	if v.direct != nil {
		var ok bool
		if width, height, ok = v.direct.size(); !ok {
			return errNotConnected
		}
		input = rawVideoInput(width, height, v.fps)
		feed = func(ctx context.Context, out io.Writer) error {
			// Every frame, at an even rate: the filters below time their
			// keyframes and still frames by it.
			return v.direct.feed(ctx, out, width, height, v.fps, true)
		}
		present = func() bool {
			w, h, ok := v.direct.size()
			return ok && w == width && h == height
		}
	} else {
		b := v.bridge
		probe, stop := context.WithTimeout(ctx, v.timeout)
		defer stop()
		host, err := b.hostDisplay(probe)
		if err != nil {
			return err
		}
		if !host {
			return fmt.Errorf("%w: bridge X display is not on the host", errNoHardwareVideo)
		}
		if err := b.connect(probe); err != nil {
			return err
		}
		if width, height, err = b.dimensions(probe); err != nil {
			return err
		}
		input = []string{"-f", "x11grab", "-framerate", strconv.Itoa(v.fps), "-window_id", b.window, "-i", b.display}
		present = func() bool { return b.present(ctx) }
	}
	if width%2 != 0 || height%2 != 0 {
		return fmt.Errorf("%w: H.264 requires even dimensions, the desktop is %dx%d", errNoHardwareVideo, width, height)
	}
	// Tag the stream as BT.709 limited range. Left alone, the encoder labels
	// the converted desktop as RGB and decoders show the wrong colors.
	const convert = "scale_vaapi=format=nv12:out_color_matrix=bt709:out_range=tv"
	keyframes, filters := v.fps, []string{"hwupload," + convert}
	if !g.full {
		// A keyframe every ten seconds of sent video bounds what a joining
		// viewer must receive and decode.
		keyframes = 10 * v.fps
		// The GPU compares each frame with the one before it. scdet_vulkan
		// reports their mean difference to three decimals, which misses a
		// change smaller than about eight inverted pixels, so a frame is
		// also sent four times a second. Frames reach Vulkan and return to
		// VAAPI by mapping, without a copy.
		filters = []string{fmt.Sprintf("hwupload,hwmap=derive_device=vulkan,scdet_vulkan,"+
			"metadata=mode=modify:key=lavfi.scd.mafd:value=1:enable='lt(mod(t,0.25),1/%d)',"+
			"metadata=mode=select:key=lavfi.scd.mafd:value=0.0001:function=greater,"+
			"hwmap=derive_device=vaapi,"+convert, v.fps)}
	}
	if !g.full && v.fps > 1 {
		// Without Vulkan, compare on the CPU. mpdecimate with zero
		// thresholds drops a frame only when every 8x8 block it compares
		// matches the last frame it passed. It also passes about four frames
		// a second (every other frame below 8 fps), because a browser can
		// fail to show a lone frame until the next one arrives.
		// It skips the first 8 columns and any remainder of its 4-pixel
		// grid, so the frame is padded to bring every desktop pixel into a
		// compared block.
		filters = append(filters, fmt.Sprintf("pad=ceil((iw+8)/4)*4:ceil(ih/4)*4:8:0,format=gbrp,mpdecimate=hi=0:lo=0:frac=0:max=%d,crop=%d:%d:8:0,format=bgr0,hwupload,",
			max(1, v.fps/4-1), width, height)+convert)
	} else if !g.full {
		filters = append(filters, "hwupload,"+convert)
	}
	var err error
	for i, filter := range filters {
		var sent bool
		sent, err = v.runEncoder(ctx, g, input, feed, width, height, filter, keyframes)
		if sent || ctx.Err() != nil || errors.Is(err, errNoHardwareVideo) || !present() {
			return err
		}
		if i+1 < len(filters) {
			log.Printf("hardware video: comparing frames on the GPU produced no video (%v); comparing on the CPU", err)
		}
	}
	// Every pipeline failed to produce a frame while the window stayed in place.
	return fmt.Errorf("%w: FFmpeg VAAPI H.264 encoding on %s produced no video (%v)", errNoHardwareVideo, renderNode, err)
}

// Runs one FFmpeg encoder until it ends. sent reports whether it produced
// any frame.
func (v *videoFeed) runEncoder(ctx context.Context, g *gpuStream, input []string, feed func(context.Context, io.Writer) error, width, height int, filter string, keyframes int) (sent bool, err error) {
	args := append([]string{"-nostdin", "-hide_banner", "-loglevel", "fatal", "-vaapi_device", renderNode}, input...)
	pipe, stop, err := startFFmpeg(ctx, append(args, "-vf", filter, "-fps_mode", "passthrough",
		"-c:v", "h264_vaapi", "-profile:v", "constrained_baseline", "-bf", "0", "-g", strconv.Itoa(keyframes), "-qp", "23", "-async_depth", "1",
		"-flush_packets", "1", "-f", "flv", "pipe:1"), feed)
	if err != nil {
		return false, fmt.Errorf("%w: %v", errNoHardwareVideo, err)
	}
	defer func() {
		if fed := stop(); fed != nil && feedExplains(err, fed) {
			err = fed
		}
	}()
	out := bufio.NewReaderSize(pipe, 64<<10)
	err = flvHeader(out)
	var sequence uint32
	var config []byte
	for {
		var kind byte
		var key bool
		var data []byte
		if err == nil {
			kind, key, data, err = flvVideo(out)
		}
		if err == nil && kind == 0 && config != nil && !bytes.Equal(config, data) {
			err = errors.New("the encoder changed its stream configuration")
		}
		if err == nil && kind == 1 && config == nil {
			err = errors.New("the encoder sent a frame before its stream configuration")
		}
		if err != nil {
			return sequence > 0, err
		}
		var packet []byte
		switch {
		case kind == 0 && config == nil:
			config = data
			packet = mp4Init(config, width, height)
		case kind == 1:
			duration := uint32(mp4Timescale / v.fps)
			packet = mp4Fragment(sequence+1, uint64(sequence)*uint64(duration), duration, key, data)
			sequence++
		default:
			continue
		}
		v.mu.Lock()
		if kind == 0 {
			g.init = packet
		} else {
			v.lastFrame = time.Now()
			if key {
				g.recent, g.recentSize, g.oversized = nil, 0, false
			}
			if key || g.recent != nil {
				g.recent = append(g.recent, packet)
				g.recentSize += len(packet)
			}
			if g.recentSize > 64<<20 {
				g.recent, g.recentSize, g.oversized = nil, 0, !g.full
			}
		}
		for c, id := range g.viewers {
			select {
			case c <- packet:
			default:
				// This viewer is viewerBacklog frames behind. End its
				// response now, without sending what it has queued, and
				// refuse its next request for hardware video.
				if id != "" {
					v.fellBehind(id)
				}
				delete(g.viewers, c)
				close(c)
				for range c {
				}
			}
		}
		v.mu.Unlock()
	}
}
