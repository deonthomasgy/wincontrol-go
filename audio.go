package main

import (
	"encoding/binary"
	"net/http"
	"time"
)

type audioFormat struct {
	rate     uint32
	channels uint16
	bits     uint16
}

// The viewer reads length, sample rate, channel count, and bit depth in
// little endian, followed by interleaved PCM. Empty records reset playback
// on a connection change and keep idle streams alive.
func (c *desktopControl) streamAudio(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("X-Accel-Buffering", "no")
	controller := http.NewResponseController(w)
	const headerSize = 12
	packet := make([]byte, headerSize+32*1024)
	write := func(n int, format audioFormat) error {
		binary.LittleEndian.PutUint32(packet, uint32(n))
		binary.LittleEndian.PutUint32(packet[4:], format.rate)
		binary.LittleEndian.PutUint16(packet[8:], format.channels)
		binary.LittleEndian.PutUint16(packet[10:], format.bits)
		controller.SetWriteDeadline(time.Now().Add(2 * time.Second))
		if _, err := w.Write(packet[:headerSize+n]); err != nil {
			return err
		}
		return controller.Flush()
	}
	defer controller.SetWriteDeadline(time.Time{})

	var engine desktopEngine
	position := ^uint64(0)
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	last := time.Time{}
	for {
		active := c.feed.direct.current()
		changed := active != engine
		if changed {
			engine, position = active, ^uint64(0)
		}
		var n int
		var format audioFormat
		if vnc, ok := engine.(*vncEngine); ok {
			vnc.streamAudio(w, r, packet[headerSize:], write)
			return
		}
		if source, ok := engine.(interface {
			audio([]byte, *uint64) (int, audioFormat)
		}); ok {
			n, format = source.audio(packet[headerSize:], &position)
		}
		if n > 0 || changed || time.Since(last) > 2*time.Second {
			if err := write(n, format); err != nil {
				return
			}
			last = time.Now()
		}
		select {
		case <-r.Context().Done():
			return
		case <-c.feed.ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
