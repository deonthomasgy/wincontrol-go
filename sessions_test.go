package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// Re-exec the test binary as a tiny RFB server in place of ssh. Each host
// has a different screen and a separate input log. No network tunnels or
// installed desktop programs are involved.
func TestSessionRFBServer(t *testing.T) {
	dir := os.Getenv("WINCONTROL_TEST_RFB")
	if dir == "" {
		t.Skip("helper process")
	}
	host := os.Args[len(os.Args)-1]
	width, red := 8, byte(100)
	switch host {
	case "one.test":
	case "two.test":
		width, red = 12, 200
	default:
		os.Exit(2)
	}
	out, err := os.OpenFile(filepath.Join(dir, host), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		os.Exit(2)
	}
	buf := bytes.NewBufferString("RFB 003.008\n")
	buf.Write([]byte{1, 1, 0, 0, 0, 0}) // no password inside the tunnel
	var init [24]byte
	be.PutUint16(init[:], uint16(width))
	be.PutUint16(init[2:], 4)
	buf.Write(init[:])
	buf.Write([]byte{0, 0, 0, 1}) // one raw rectangle
	var rect [12]byte
	copy(rect[4:], init[:4])
	buf.Write(rect[:])
	buf.Write(bytes.Repeat([]byte{0, 0, red, 0}, width*4))
	os.Stdout.Write(buf.Bytes())
	// Version, security, shared flag, pixel format, encodings, two requests.
	if _, err := io.CopyN(io.Discard, os.Stdin, 12+1+1+20+12+10+10); err == nil {
		io.Copy(out, os.Stdin)
	}
	os.Exit(0)
}

func TestSessionRouting(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINCONTROL_RDP_CONFIG", filepath.Join(dir, "rdp.conf"))
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("WINCONTROL_TEST_RFB", dir)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("WINCONTROL_TEST_BINARY", exe)
	t.Setenv("PATH", dir)
	if err := os.WriteFile(filepath.Join(dir, "ssh"), []byte("#!/bin/sh\nexec \"$WINCONTROL_TEST_BINARY\" -test.run=^TestSessionRFBServer$ -- \"$@\"\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "rdp.conf"), []byte("mode = vnc\nhost = config.test\nuser = test\n"), 0600); err != nil {
		t.Fatal(err)
	}
	one := savedHost{ID: strings.Repeat("a", 32), Name: "One", Host: "one.test", User: "alice", Protocol: "vnc", VNCPort: 5901, Password: "never-return"}
	two := savedHost{ID: strings.Repeat("b", 32), Name: "Two", Host: "two.test", User: "bob", Protocol: "vnc", VNCPort: 5902}
	if err := writeHosts(hostStore{Active: one.ID, Hosts: []savedHost{one, two}}); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	h := &sessionHub{ctx: ctx, token: "test", direct: true, fps: 30, timeout: 2 * time.Second}
	if err := h.start(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(h.routes())
	defer server.Close()
	defer h.close()
	client := func() *serviceClient {
		u, _ := url.Parse(server.URL)
		return &serviceClient{base: u, token: h.token}
	}
	expectCode := func(s *serviceClient, method, path string, body any, code int) {
		t.Helper()
		_, _, err := s.do(ctx, method, path, body)
		var httpErr *serviceError
		if !errors.As(err, &httpErr) || httpErr.status != code {
			t.Fatalf("%s %s: expected %d, got %v", method, path, code, err)
		}
	}
	root := client()
	private := client()
	private.token = ""
	expectCode(private, "GET", "/api/sessions", nil, 403)
	expectCode(private, "POST", "/api/hosts/"+two.ID+"/connect", nil, 403)
	expectCode(root, "POST", "/api/hosts/"+strings.Repeat("c", 32)+"/connect", nil, 404)
	checkDesktop := func(s *serviceClient, host string, width int, red byte) {
		t.Helper()
		state, err := s.connected(ctx)
		if err != nil || state.Host != host || state.Width != width {
			t.Fatalf("state %+v, %v", state, err)
		}
		data, err := s.screenshot(ctx, "png")
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		r, _, _, _ := img.At(0, 0).RGBA()
		if img.Bounds().Dx() != width || byte(r>>8) != red {
			t.Fatalf("wrong screen for %s", host)
		}
	}
	checkDesktop(root, one.Host, 8, 100)
	expectCode(root, "GET", "/api/screenshot?format=png&width=8", nil, 400)
	expectCode(root, "GET", "/api/screenshot?format=png&width=wide", nil, 400)
	// Racing opens must reuse one ID and one connection.
	var wg sync.WaitGroup
	ids := make(chan string, 8)
	for range cap(ids) {
		wg.Go(func() {
			item, err := client().openDesktop(ctx, two.Name)
			if err != nil {
				t.Error(err)
				return
			}
			ids <- item.ID
		})
	}
	wg.Wait()
	close(ids)
	id := <-ids
	if !sessionKey.MatchString(id) {
		t.Fatal("invalid session ID")
	}
	for other := range ids {
		if other != id {
			t.Fatal("concurrent opens created duplicate sessions")
		}
	}
	items, err := root.liveDesktops(ctx)
	if err != nil || len(items) != 2 || !items[0].Default || items[0].Profile != one.ID || items[1].ID != id || items[1].Default {
		t.Fatalf("list %+v %v", items, err)
	}
	for _, path := range []string{"/api/hosts", "/api/sessions"} {
		data, _, err := root.do(ctx, "GET", path, nil)
		if err != nil || bytes.Contains(data, []byte(one.Password)) {
			t.Fatalf("unsafe or unavailable %s", path)
		}
	}
	a, b := client(), client()
	if err := a.target(ctx, one.Name); err != nil {
		t.Fatal(err)
	}
	if err := b.target(ctx, id); err != nil {
		t.Fatal(err)
	}
	checkDesktop(b, two.Host, 12, 200)
	checkDesktop(a, one.Host, 8, 100)
	expectCode(private, "DELETE", "/api/sessions/"+id, nil, 403)
	for _, path := range []string{"/status", "/pixels", "/frames", "/stream.mjpeg", "/desktop.mp4", "/api/state", "/audio", "/api/upload"} {
		expectCode(private, "GET", "/s/"+id+path, nil, 403)
	}
	expectCode(root, "POST", "/api/hosts", two, 409)
	expectCode(root, "DELETE", "/api/hosts?id="+two.ID, nil, 409)
	// Each client's input goes to its own RFB server.
	if err := a.point(ctx, "move", 2, 1); err != nil {
		t.Fatal(err)
	}
	if err := b.point(ctx, "move", 9, 2); err != nil {
		t.Fatal(err)
	}
	for host, want := range map[string][]byte{one.Host: {5, 0, 0, 2, 0, 1}, two.Host: {5, 0, 0, 9, 0, 2}} {
		for {
			got, err := os.ReadFile(filepath.Join(dir, host))
			if err != nil {
				t.Fatal(err)
			}
			if len(got) >= len(want) {
				if !bytes.Equal(got, want) {
					t.Fatalf("wrong input for %s: %x", host, got)
				}
				break
			}
			if pause(ctx, 10*time.Millisecond) != nil {
				t.Fatal("input did not arrive")
			}
		}
	}
	destination := func(s *serviceClient) uploadDestination {
		t.Helper()
		data, _, err := s.do(ctx, "GET", "/api/upload", nil)
		var dest uploadDestination
		if err != nil || json.Unmarshal(data, &dest) != nil || dest.Session == "" {
			t.Fatal("no upload destination", err)
		}
		return dest
	}
	first, second := destination(a), destination(b)
	if first.Host != one.Host || second.Host != two.Host || first.Session == second.Session {
		t.Fatal("mixed upload destinations")
	}
	expectCode(b, "POST", "/api/upload?name=test&session="+first.Session, nil, 409)
	// A preference for the next startup must not retarget this server,
	// even on reconnect. Only the reconnected upload drive changes.
	if _, _, err := root.do(ctx, "POST", "/api/hosts/"+two.ID+"/startup", nil); err != nil {
		t.Fatal(err)
	}
	if err := a.reconnect(ctx, false); err != nil {
		t.Fatal(err)
	}
	checkDesktop(root, one.Host, 8, 100)
	checkDesktop(a, one.Host, 8, 100)
	if destination(a).Session == first.Session || destination(b) != second {
		t.Fatal("reconnect affected wrong desktop")
	}
	if _, _, err := root.do(ctx, "DELETE", "/api/sessions/"+id, nil); err != nil {
		t.Fatal(err)
	}
	expectCode(b, "GET", "/api/state", nil, 410)
	expectCode(root, "DELETE", "/api/sessions/"+id, nil, 410)
	for h.inUse(two.ID) {
		if pause(ctx, time.Millisecond) != nil {
			t.Fatal("desktop was not retired")
		}
	}
	reopened, err := client().openDesktop(ctx, two.ID)
	if err != nil || reopened.ID == id {
		t.Fatal("reused stale session", err)
	}
	expectCode(b, "POST", "/api/input", apiInput{Action: "move", X: 4, Y: 1}, 410)
	if err := client().target(ctx, id); err == nil {
		t.Fatal("selected stale desktop")
	}
	if _, _, err := root.do(ctx, "DELETE", "/api/sessions/"+items[0].ID, nil); err != nil {
		t.Fatal(err)
	}
	expectCode(root, "GET", "/api/state", nil, 410)
	if err := b.pin(reopened.ID); err != nil {
		t.Fatal(err)
	}
	checkDesktop(b, two.Host, 12, 200)
}

func TestSessionSelection(t *testing.T) {
	a, b := strings.Repeat("1", 32), strings.Repeat("2", 32)
	open := []desktopInfo{{ID: a, Name: "Office"}, {ID: b, Name: "Office"}}
	hosts := hostStore{Hosts: []savedHost{{ID: a, Name: "Office"}, {ID: b, Name: "Office"}}}
	if _, err := selectDesktop(open, "Office"); err == nil {
		t.Fatal("ambiguous live name")
	}
	if _, err := selectProfile(hosts, "Office"); err == nil {
		t.Fatal("ambiguous host name")
	}
	if d, err := selectDesktop(open, b); err != nil || d.ID != b {
		t.Fatal("live ID selection")
	}
	if id, err := selectProfile(hosts, a); err != nil || id != a {
		t.Fatal("host ID selection")
	}
	open[0].Name = strings.Repeat("f", 32)
	if _, err := selectDesktop(open, open[0].Name); err == nil {
		t.Fatal("stale ID matched a display name")
	}
	for _, args := range [][]string{{"--session", "", "status"}, {"--session", "Office", "sessions"}, {"--session", "Office", "--display", ":13", "status"}} {
		if run(t.Context(), args) == nil {
			t.Fatalf("unexpected fallback for %v", args)
		}
	}
}

func TestSessionProfileBinding(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINCONTROL_RDP_CONFIG", filepath.Join(dir, "rdp.conf"))
	t.Setenv("XDG_CONFIG_HOME", dir)
	if err := os.WriteFile(filepath.Join(dir, "rdp.conf"), []byte("mode = vnc\nhost = base.test\nuser = tester\n"), 0600); err != nil {
		t.Fatal(err)
	}
	a := savedHost{ID: strings.Repeat("a", 32), Name: "Office", Host: "office.test", User: "user", Password: "test-only"}
	b := savedHost{ID: strings.Repeat("b", 32), Name: "Console (KVM)", Host: "console.test", User: "user", Protocol: "vnc", VNCPort: 5907}
	if err := writeHosts(hostStore{Active: b.ID, Hosts: []savedHost{a, b}}); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		profile, host, mode string
		port                int
	}{
		{configuredDesktop, "base.test", "vnc", 0}, {a.ID, a.Host, "direct", 0}, {b.ID, b.Host, "vnc", 5907},
	} {
		c, err := loadRDPConfigFor(test.profile)
		if err != nil || c.host != test.host || c.mode != test.mode || c.vncPort != test.port {
			t.Fatalf("lost profile %s: %v", test.profile, err)
		}
	}
	if err := writeHosts(hostStore{Active: b.ID, Hosts: []savedHost{b}}); err != nil {
		t.Fatal(err)
	}
	if _, err := loadRDPConfigFor(a.ID); !errors.Is(err, errNoProfile) {
		t.Fatalf("deleted profile fell back to another desktop: %v", err)
	}
}

// Exercise native context creation and teardown without making an RDP
// connection. Stopping one context must leave the others usable.
func TestParallelRDPContexts(t *testing.T) {
	if !freerdpBuiltIn {
		t.Skip("FreeRDP unavailable")
	}
	dir := t.TempDir()
	t.Setenv("XDG_CONFIG_HOME", dir)
	t.Setenv("HOME", dir)
	opts, err := (rdpConfig{host: "office.test", user: "test"}).directOptions(false)
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	engines := make([]desktopEngine, 4)
	for i := range engines {
		wg.Go(func() {
			e, err := openRDP(opts)
			if err != nil {
				t.Error(err)
				return
			}
			engines[i] = e
		})
	}
	wg.Wait()
	for _, e := range engines {
		if e != nil {
			if _, ok := e.sequence(); !ok {
				t.Error("another session ended this context")
			}
			e.close()
		}
	}
}

// The pages ask for a small picture of each desktop. It keeps its shape and
// colors, and a desktop smaller than the requested width keeps its size.
func TestScreenshotWidth(t *testing.T) {
	const w, h = 160, 100
	e := &vncEngine{ctx: t.Context(), width: w, height: h, frame: bytes.Repeat([]byte{30, 60, 200, 0}, w*h), hasPixels: true, seq: 1}
	d := &directSession{engine: e, connected: true}
	for width, want := range map[int]image.Point{0: {w, h}, 40: {40, 25}, 500: {w, h}} {
		data, err := d.screenshot(t.Context(), "png", width)
		if err != nil {
			t.Fatal(err)
		}
		img, err := png.Decode(bytes.NewReader(data))
		if err != nil {
			t.Fatal(err)
		}
		if got := img.Bounds().Size(); got != want {
			t.Errorf("width %d: got %v, want %v", width, got, want)
		}
		if r, g, b, _ := img.At(5, 5).RGBA(); r>>8 != 200 || g>>8 != 60 || b>>8 != 30 {
			t.Errorf("width %d: wrong color %d %d %d", width, r>>8, g>>8, b>>8)
		}
	}
}
