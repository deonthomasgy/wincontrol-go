package main

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLinuxProfileSwitch(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("WINCONTROL_RDP_CONFIG", filepath.Join(dir, "rdp.conf"))
	t.Setenv("XDG_CONFIG_HOME", dir)
	const id = "desktop"
	if err := writeHosts(hostStore{Active: id, Hosts: []savedHost{{ID: id, Name: "Old", Host: "desktop", User: "user", Password: "old-rdp-secret"}}}); err != nil {
		t.Fatal(err)
	}
	c := desktopControl{token: "control", feed: &videoFeed{direct: &directSession{}}}
	save := func(body string) int {
		t.Helper()
		r := httptest.NewRequest("POST", "/api/hosts", strings.NewReader(body))
		r.Header.Set("X-WinControl-Control", c.token)
		w := httptest.NewRecorder()
		c.savedHosts(w, r)
		if strings.Contains(w.Body.String(), "old-rdp-secret") {
			t.Fatal("response exposed password")
		}
		return w.Code
	}
	if code := save(`{"id":"desktop","protocol":"vnc","name":"Linux","host":"example:2222","user":"box","vncPort":5901}`); code != 200 {
		t.Fatal(code)
	}
	cfg, err := loadRDPConfig()
	if err != nil || cfg.missing() != "" || cfg.mode != "vnc" || cfg.password != "" {
		t.Fatal("failed to switch to passwordless VNC", err)
	}
	opt, err := cfg.directOptions(false)
	if err != nil || opt.host != "example" || opt.port != 2222 || opt.vncPort != 5901 || opt.width != 0 {
		t.Fatal("incorrect SSH or VNC options", err)
	}
	// A cached version of the hosts form can edit the name without resetting the protocol.
	if code := save(`{"id":"desktop","name":"Renamed","host":"example:2222","user":"box"}`); code != 200 {
		t.Fatal(code)
	}
	cfg, err = loadRDPConfig()
	if err != nil || cfg.mode != "vnc" || cfg.vncPort != 5901 {
		t.Fatal("legacy edit lost VNC settings", err)
	}
	if code := save(`{"id":"desktop","protocol":"rdp","name":"Windows","host":"example","user":"user"}`); code != 400 {
		t.Fatal("expected a prompt for the Windows credential")
	}
}

func TestVNCRawFrameAndResize(t *testing.T) {
	// A shared RFB 3.8 session with no VNC password inside the SSH tunnel.
	var server bytes.Buffer
	server.WriteString("RFB 003.008\n")
	server.Write([]byte{1, 1, 0, 0, 0, 0})
	var init [24]byte
	be.PutUint16(init[:], 2)
	be.PutUint16(init[2:], 1)
	server.Write(init[:])
	update := func(x, y, w, h uint16, encoding int32, pixels []byte) {
		server.Write([]byte{0, 0, 0, 1})
		var rect [12]byte
		for i, n := range []uint16{x, y, w, h} {
			be.PutUint16(rect[2*i:], n)
		}
		be.PutUint32(rect[8:], uint32(encoding))
		server.Write(rect[:])
		server.Write(pixels)
	}
	update(0, 0, 2, 1, 0, []byte{1, 2, 3, 0, 4, 5, 6, 0})
	update(0, 0, 1, 2, -223, nil)
	update(0, 0, 1, 2, 0, []byte{7, 8, 9, 0, 10, 11, 12, 0})
	update(1, 1, 1, 1, 0, nil)
	sink, err := os.CreateTemp(t.TempDir(), "out")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	e := newVNC(context.Background(), rdpOptions{})
	defer e.close()
	e.reader = bufio.NewReader(&server)
	e.writer = sink
	if err = e.handshake(); err != nil {
		t.Fatal(err)
	}
	for _, want := range [][]byte{{1, 2, 3, 0, 4, 5, 6, 0}, nil, {7, 8, 9, 0, 10, 11, 12, 0}} {
		if err = e.message(); err != nil {
			t.Fatal(err)
		}
		if want != nil {
			pixels, _, _, _, ok := e.snapshot(nil, false)
			if !ok || !bytes.Equal(want, pixels) {
				t.Fatal("wrong pixels", pixels)
			}
		}
	}
	if w, h, ok := e.size(); !ok || w != 1 || h != 2 {
		t.Fatalf("resize: %dx%d", w, h)
	}
	if err = e.message(); err == nil || errors.Is(err, io.EOF) {
		t.Fatal("out-of-bounds rectangle was not rejected", err)
	}
	if _, err := sink.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	sent, err := io.ReadAll(sink)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(sent, []byte("RFB 003.008\n\x01\x01")) {
		t.Fatal("did not request a shared session")
	}
}

func TestVNCInput(t *testing.T) {
	for name, want := range map[string]uint32{"é": 0xe9, "😀": 0x101f600, "U20AC": 0x10020ac, "F4": 0xffc1, "Escape": 0xff1b, "plus": '+', "KP_Enter": 0xff8d} {
		if got, ok := vncKeysym(name); !ok || got != want {
			t.Errorf("%q got %x want %x", name, got, want)
		}
	}
	e := newVNC(context.Background(), rdpOptions{})
	defer e.close()
	sink, err := os.CreateTemp(t.TempDir(), "input")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	e.writer = sink
	if !e.mouse(ptrLeft|ptrDown, 22, 33) || !e.mouse(ptrMove, 22, 33) || !e.mouse(ptrWheel|120, 22, 33) || !e.mouse(ptrLeft, 22, 33) {
		t.Fatal("pointer input failed")
	}
	if _, err = sink.Seek(0, 0); err != nil {
		t.Fatal(err)
	}
	sent, err := io.ReadAll(sink)
	if err != nil {
		t.Fatal(err)
	}
	var expected []byte
	for _, mask := range []byte{1, 1, 9, 1, 0} {
		expected = append(expected, 5, mask, 0, 22, 0, 33)
	}
	if !bytes.Equal(sent, expected) {
		t.Errorf("RFB pointer events %x, want %x", sent, expected)
	}
}

func TestVNCAuthRejectionStopsRetries(t *testing.T) {
	sink, err := os.CreateTemp(t.TempDir(), "auth")
	if err != nil {
		t.Fatal(err)
	}
	defer sink.Close()
	e := newVNC(context.Background(), rdpOptions{password: "example"})
	e.writer = sink
	e.reader = bufio.NewReader(bytes.NewReader(append([]byte{1, 2}, append(make([]byte, 16), 0, 0, 0, 1)...)))
	e.err = e.authenticate(8)
	if err, retry := e.end(false, e.opts); !errors.Is(err, errVNCSettings) || retry {
		t.Fatal("rejected VNC password should wait for a reconnect", err, retry)
	}
}

func TestVNCEndpointValidation(t *testing.T) {
	for _, host := range []string{"-Fbad", "box@example", "host:0", "host:abc", "a b", "host:65536"} {
		if _, err := (rdpConfig{mode: "vnc", host: host, user: "box"}).directOptions(false); err == nil {
			t.Error("invalid SSH target accepted", host)
		}
	}
	if _, err := (rdpConfig{mode: "vnc", host: "host", user: "$(bad)"}).directOptions(false); err == nil {
		t.Error("invalid SSH user accepted")
	}
}
