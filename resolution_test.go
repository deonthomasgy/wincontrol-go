package main

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type resolutionTestEngine struct {
	desktopEngine
	resolution desktopResolution
	allowed    bool
}

func (e *resolutionTestEngine) size() (int, int, bool) {
	return e.resolution.Width, e.resolution.Height, true
}

func (e *resolutionTestEngine) resize(width, height int) bool {
	if !e.allowed {
		return false
	}
	e.resolution = desktopResolution{width, height}
	return true
}

func TestViewerResolution(t *testing.T) {
	target := rdpConfig{profileID: "office", host: "desk", size: "1536x960"}.target()
	engine := &resolutionTestEngine{resolution: desktopResolution{1536, 960}, allowed: true}
	session := &directSession{connected: true, engine: engine, target: target}
	control := &desktopControl{token: "test", feed: &videoFeed{direct: session}}
	request := func(token, body string) *httptest.ResponseRecorder {
		r := httptest.NewRequest("POST", "/rdp/resolution", strings.NewReader(body))
		r.Header.Set("X-WinControl-Control", token)
		w := httptest.NewRecorder()
		control.changeResolution(w, r)
		return w
	}

	if w := request("", `{"width":1920,"height":1080}`); w.Code != http.StatusForbidden {
		t.Fatalf("unauthorized change returned %d", w.Code)
	}
	if w := request("test", `{"width":1919,"height":1080}`); w.Code != http.StatusBadRequest {
		t.Fatalf("odd width returned %d", w.Code)
	}
	if w := request("test", `{"width":1920,"height":1080}`); w.Code != http.StatusNoContent {
		t.Fatalf("live resize returned %d: %s", w.Code, w.Body.String())
	}
	want := resolutionPreference{target, desktopResolution{1920, 1080}}
	if session.resolution != want || engine.resolution != want.size {
		t.Fatalf("requested resolution was not applied: %#v", session.resolution)
	}

	engine.allowed = false
	w := request("test", `{"width":1280,"height":720}`)
	if w.Code != http.StatusConflict || w.Header().Get("X-WinControl-Resize") != "reconnect" {
		t.Fatalf("unavailable live resize returned %d and %v", w.Code, w.Header())
	}
	if session.resolution != want || engine.resolution != want.size {
		t.Fatal("rejected request changed the resolution preference")
	}
}

func TestRDPSessionTakenRequiresExplicitReconnect(t *testing.T) {
	err, retry := describeRDPEnd(rdpFailureInfo{errorInfo: 0x5}, true, rdpOptions{})
	if !errors.Is(err, errSessionTaken) || retry {
		t.Fatalf("another RDP client took over: %v, retry %t", err, retry)
	}
}
