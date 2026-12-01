package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/binary"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"
)

func TestLosslessVNCStream(t *testing.T) {
	// Exercise the RFB reader and HTTP framing together, including a late
	// viewer, a partial-width update spanning two rows, and a resize.
	e := newVNC(context.Background(), rdpOptions{})
	defer e.close()
	out, err := os.CreateTemp(t.TempDir(), "requests")
	if err != nil {
		t.Fatal(err)
	}
	defer out.Close()
	e.writer = out
	v := &videoFeed{ctx: e.ctx, direct: &directSession{connected: true, engine: e}, fps: 60}
	server := httptest.NewServer(http.HandlerFunc(v.pixels))
	defer server.Close()
	update := func(x, y, w, h uint16, encoding int32, bgrx []byte) {
		t.Helper()
		var msg bytes.Buffer
		msg.Write([]byte{0, 0, 0, 1})
		for _, n := range []uint16{x, y, w, h} {
			binary.Write(&msg, binary.BigEndian, n)
		}
		binary.Write(&msg, binary.BigEndian, encoding)
		msg.Write(bgrx)
		e.reader = bufio.NewReader(&msg)
		if err := e.message(); err != nil {
			t.Fatal(err)
		}
	}
	if err = e.setSize(3, 2); err != nil {
		t.Fatal(err)
	}
	src := bytes.Repeat([]byte{3, 2, 1, 0}, 6)
	update(0, 0, 3, 2, 0, src)
	subscribe := func() io.Reader {
		t.Helper()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		// Timeouts also unblock a failed subscription before the server shuts down.
		req, err := http.NewRequestWithContext(ctx, "GET", server.URL+"/pixels", nil)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		req.Header.Set("Accept-Encoding", "gzip")
		res, err := http.DefaultClient.Do(req)
		if err != nil {
			cancel()
			t.Fatal(err)
		}
		t.Cleanup(func() { cancel(); res.Body.Close() })
		if res.Header.Get("Content-Encoding") != "gzip" {
			t.Fatal("expected compressed patches")
		}
		reader, err := gzip.NewReader(res.Body)
		if err != nil {
			t.Fatal(err)
		}
		return reader
	}
	// Stop the handler before closing its server, even when an assertion fails.
	defer e.stop()
	expect := func(r io.Reader, header [6]uint16, rgba []byte) {
		t.Helper()
		var got [6]uint16
		for {
			if err := binary.Read(r, binary.BigEndian, &got); err != nil {
				t.Fatal(err)
			}
			if got[4] != 0 && got[5] != 0 {
				break
			}
		}
		if got != header {
			t.Fatalf("patch header %v, want %v", got, header)
		}
		pixels := make([]byte, len(rgba))
		if _, err := io.ReadFull(r, pixels); err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(pixels, rgba) {
			t.Fatalf("incorrect RGBA pixels: %v", pixels)
		}
	}
	first := subscribe()
	expect(first, [6]uint16{3, 2, 0, 0, 3, 2}, bytes.Repeat([]byte{1, 2, 3, 255}, 6))
	update(1, 0, 1, 2, 0, []byte{0, 0, 255, 0, 255, 0, 0, 0})
	expect(first, [6]uint16{3, 2, 1, 0, 1, 2}, []byte{255, 0, 0, 255, 0, 0, 255, 255})
	late := subscribe()
	expect(late, [6]uint16{3, 2, 0, 0, 3, 2}, []byte{1, 2, 3, 255, 255, 0, 0, 255, 1, 2, 3, 255, 1, 2, 3, 255, 0, 0, 255, 255, 1, 2, 3, 255})
	update(0, 0, 1, 1, -223, nil)
	update(0, 0, 1, 1, 0, []byte{44, 55, 66, 99})
	for _, r := range []io.Reader{first, late} {
		expect(r, [6]uint16{1, 1, 0, 0, 1, 1}, []byte{66, 55, 44, 255})
	}
}
