package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"time"
)

type desktopResolution struct {
	Width  int `json:"width"`
	Height int `json:"height"`
}

type rdpTarget struct {
	profileID, host, user, domain, configuredSize, mode string
	vncPort                                             int
}

func (c rdpConfig) target() rdpTarget {
	return rdpTarget{c.profileID, c.host, c.user, c.domain, c.size, c.mode, c.vncPort}
}

type resolutionPreference struct {
	target rdpTarget
	size   desktopResolution
}

func (size desktopResolution) valid() bool {
	return size.Width >= 200 && size.Width <= 8192 && size.Width%2 == 0 &&
		size.Height >= 200 && size.Height <= 8192
}

var errLiveResize = errors.New("The desktop did not apply the live resolution change")

func (d *directSession) resize(ctx context.Context, size desktopResolution) error {
	d.mu.Lock()
	engine, connected := d.engine, d.connected
	d.mu.Unlock()
	if !connected || engine == nil {
		return errNotConnected
	}
	requested := false
	for {
		width, height, ok := engine.size()
		if !ok {
			return errNotConnected
		}
		if (desktopResolution{width, height}) == size {
			d.mu.Lock()
			defer d.mu.Unlock()
			if d.engine != engine || !d.connected {
				return errNotConnected
			}
			d.resolution = resolutionPreference{d.target, size}
			return nil
		}
		if !requested {
			if !engine.resize(size.Width, size.Height) {
				return errLiveResize
			}
			requested = true
		}
		if pause(ctx, 50*time.Millisecond) != nil {
			return errLiveResize
		}
	}
}

func (c *desktopControl) changeResolution(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	var size desktopResolution
	body := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024))
	body.DisallowUnknownFields()
	if body.Decode(&size) != nil || body.Decode(&struct{}{}) != io.EOF || !size.valid() {
		http.Error(w, "Enter dimensions between 200 and 8192 pixels with an even width.", http.StatusBadRequest)
		return
	}
	if !c.rdp.TryLock() {
		http.Error(w, "Another desktop change is in progress.", http.StatusConflict)
		return
	}
	defer c.rdp.Unlock()

	d := c.feed.direct
	_, liveVNC := d.current().(*vncEngine)
	if liveVNC || r.URL.Query().Get("reconnect") != "1" {
		ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
		defer cancel()
		if err := d.resize(ctx, size); err != nil {
			if liveVNC && errors.Is(err, errLiveResize) {
				http.Error(w, "Linux could not apply that size. Select a mode available on the shared X display.", http.StatusConflict)
				return
			}
			w.Header().Set("X-WinControl-Resize", "reconnect")
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}

	config, err := c.feed.config()
	if err == nil && config.missing() != "" {
		err = errors.New(config.missing())
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusServiceUnavailable)
		return
	}
	ctx, cancel := context.WithTimeout(c.feed.ctx, 45*time.Second)
	defer cancel()
	preference := resolutionPreference{config.target(), size}
	if err := d.reconnectAtResolution(ctx, r.URL.Query().Get("trust") == "new", &preference); err != nil {
		if errors.Is(err, errCertificateChanged) {
			w.Header().Set("X-WinControl-Certificate", "changed")
		}
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
