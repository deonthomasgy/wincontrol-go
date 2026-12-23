package main

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"time"
)

// The service's API for wincontrol commands when it holds the RDP connection
// itself. Every request carries the control token in X-WinControl-Control.

// Reports whether the request may use the API, answering it when not.
func (c *desktopControl) apiReady(w http.ResponseWriter, r *http.Request) bool {
	if !c.authorized(r) {
		http.Error(w, "wincontrol: missing or wrong control token", http.StatusForbidden)
		return false
	}
	if (c.hub != nil && !c.hub.direct) || (c.hub == nil && c.feed.direct == nil) {
		http.Error(w, "wincontrol: this service shows the bridge container; run commands with --container and --display", http.StatusConflict)
		return false
	}
	return true
}

func (c *desktopControl) apiState(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(c.feed.direct.state())
}

func (c *desktopControl) apiScreenshot(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	format := r.URL.Query().Get("format")
	if format != "jpeg" && format != "png" && format != "webp" {
		http.Error(w, "format must be jpeg, png, or webp", http.StatusBadRequest)
		return
	}
	// The pages show a small live picture of every open desktop.
	width := 0
	if value := r.URL.Query().Get("width"); value != "" {
		var err error
		if width, err = strconv.Atoi(value); err != nil || width < 16 || width > 4096 {
			http.Error(w, "width must be 16 to 4096 pixels", http.StatusBadRequest)
			return
		}
	}
	image, err := c.feed.direct.screenshot(r.Context(), format, width)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, errNotConnected) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.Header().Set("Content-Type", "image/"+format)
	w.Write(image)
}

// One command's input.
type apiInput struct {
	Action string   `json:"action"` // move, click, dbl, key, or type
	X      int      `json:"x"`
	Y      int      `json:"y"`
	Keys   []string `json:"keys,omitempty"`
	Text   string   `json:"text,omitempty"`
	// Milliseconds between typed characters.
	Delay int `json:"delay,omitempty"`
}

func (c *desktopControl) apiInput(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	var input apiInput
	body := json.NewDecoder(io.LimitReader(r.Body, 1<<20))
	body.DisallowUnknownFields()
	if err := body.Decode(&input); err != nil {
		http.Error(w, "invalid input: "+err.Error(), http.StatusBadRequest)
		return
	}
	d := c.feed.direct
	ctx := r.Context()
	var err error
	switch input.Action {
	case "move", "click", "dbl":
		err = d.point(ctx, input.Action, input.X, input.Y)
	case "key":
		if len(input.Keys) == 0 {
			http.Error(w, "key needs keys", http.StatusBadRequest)
			return
		}
		err = d.keys(ctx, input.Keys...)
	case "type":
		if input.Text == "" || input.Delay < 0 || input.Delay > 1000 {
			http.Error(w, "type needs text and a delay of 0 to 1000 ms", http.StatusBadRequest)
			return
		}
		err = d.text(ctx, input.Text, time.Duration(input.Delay)*time.Millisecond)
	default:
		http.Error(w, "unknown action", http.StatusBadRequest)
		return
	}
	if err != nil {
		status := http.StatusBadRequest
		if errors.Is(err, errNotConnected) {
			status = http.StatusServiceUnavailable
		}
		http.Error(w, err.Error(), status)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}
