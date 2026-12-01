package main

import (
	"compress/gzip"
	"encoding/binary"
	"image"
	"io"
	"net/http"
	"strings"
	"time"
)

// Each viewer accumulates the bounds of VNC updates since its last write.
// A slow viewer catches up from the current framebuffer, with no frame queue.
type pixelViewer struct{ dirty image.Rectangle }

func (e *vncEngine) subscribePixels() (*pixelViewer, func()) {
	e.frameMu.Lock()
	p := &pixelViewer{dirty: image.Rect(0, 0, e.width, e.height)}
	if e.viewers == nil {
		e.viewers = make(map[*pixelViewer]struct{})
	}
	e.viewers[p] = struct{}{}
	e.frameMu.Unlock()
	return p, func() { e.frameMu.Lock(); delete(e.viewers, p); e.frameMu.Unlock() }
}

// Copy the affected rows under the framebuffer lock; convert and compress
// after releasing it so browser backpressure cannot block desktop input.
func (e *vncEngine) takePixels(p *pixelViewer, buf []byte) (image.Point, image.Rectangle, []byte, bool) {
	e.frameMu.Lock()
	defer e.frameMu.Unlock()
	if !e.hasPixels || e.ctx.Err() != nil {
		return image.Point{}, image.Rectangle{}, buf[:0], false
	}
	rect := p.dirty
	p.dirty = image.Rectangle{}
	buf = buf[:0]
	if n := 4 * rect.Dx() * rect.Dy(); n > cap(buf) {
		buf = make([]byte, 0, n)
	}
	for y := rect.Min.Y; y < rect.Max.Y; y++ {
		i := 4 * (y*e.width + rect.Min.X)
		buf = append(buf, e.frame[i:i+4*rect.Dx()]...)
	}
	return image.Pt(e.width, e.height), rect, buf, true
}

// The header is six big-endian uint16s: desktop width/height and patch
// x/y/width/height. RGBA bytes follow. An empty patch is an idle heartbeat.
func (v *videoFeed) pixels(w http.ResponseWriter, r *http.Request) {
	var e *vncEngine
	if v.direct != nil {
		e, _ = v.direct.current().(*vncEngine)
	}
	if e == nil {
		http.Error(w, "No connected VNC desktop", http.StatusServiceUnavailable)
		return
	}
	viewer, unsubscribe := e.subscribePixels()
	defer unsubscribe()
	v.mu.Lock()
	v.pixelReaders++
	v.mu.Unlock()
	defer func() { v.mu.Lock(); v.pixelReaders--; v.mu.Unlock() }()
	stats, finish := v.trackStream(r)
	defer finish()
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Vary", "Accept-Encoding")
	w.Header().Set("X-Accel-Buffering", "no")
	var compressed *gzip.Writer
	// The browser normally offers bare gzip. Plain frames are valid too.
	for _, coding := range strings.Split(r.Header.Get("Accept-Encoding"), ",") {
		if strings.EqualFold(strings.TrimSpace(coding), "gzip") {
			w.Header().Set("Content-Encoding", "gzip")
			compressed, _ = gzip.NewWriterLevel(w, gzip.BestSpeed)
			defer compressed.Close()
			break
		}
	}
	controller := http.NewResponseController(w)
	ticker := time.NewTicker(time.Second / time.Duration(v.fps))
	defer ticker.Stop()
	var buf []byte
	var last time.Time
	for {
		size, rect, data, ok := e.takePixels(viewer, buf)
		buf = data
		if ok && (!rect.Empty() || time.Since(last) >= time.Second) {
			for i := 0; i < len(data); i += 4 {
				data[i], data[i+2], data[i+3] = data[i+2], data[i], 255
			}
			var header [12]byte
			for i, n := range [...]int{size.X, size.Y, rect.Min.X, rect.Min.Y, rect.Dx(), rect.Dy()} {
				binary.BigEndian.PutUint16(header[2*i:], uint16(n))
			}
			controller.SetWriteDeadline(time.Now().Add(5 * time.Second))
			var dst io.Writer = w
			if compressed != nil {
				dst = compressed
			}
			if _, err := dst.Write(header[:]); err != nil {
				return
			}
			if _, err := dst.Write(data); err != nil {
				return
			}
			if compressed != nil && compressed.Flush() != nil {
				return
			}
			if controller.Flush() != nil {
				return
			}
			controller.SetWriteDeadline(time.Time{})
			last = time.Now()
			v.mu.Lock()
			v.lastFrame = last
			if stats != nil {
				if rect.Empty() {
					stats.lastSent = last
				} else {
					stats.record(last)
				}
			}
			v.mu.Unlock()
		}
		select {
		case <-ticker.C:
		case <-r.Context().Done():
			return
		case <-v.ctx.Done():
			return
		case <-e.ctx.Done():
			return
		}
	}
}
