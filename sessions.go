package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"sync"
	"time"
)

// The configured desktop uses rdp.conf without the saved host override.
const configuredDesktop = "config"

// Every open profile owns an independent connection, input queue, video
// encoders and upload directory. The opaque ID lasts until explicit close,
// including ordinary reconnects. Reopening a profile gets a new ID so that
// old tabs, delayed input and CLI retries cannot land in the new session.
type liveDesktop struct {
	id, profile, name string
	control           *desktopControl
	handler           http.Handler
	cancel            context.CancelFunc
	requests          sync.WaitGroup
}

type desktopInfo struct {
	ID      string `json:"id"`
	Profile string `json:"profile"`
	Name    string `json:"name"`
	Default bool   `json:"default"`
	directState
}

func (d *liveDesktop) info(home string) desktopInfo {
	return desktopInfo{d.id, d.profile, d.name, d.profile == home, d.control.feed.direct.state()}
}

// The home profile serves legacy clients, public view-only video and the
// webcam. Switching a browser tab or targeting a CLI never redirects it.
type sessionHub struct {
	ctx       context.Context
	bridge    bridge
	token     string
	direct    bool
	fps       int
	timeout   time.Duration
	fullVideo bool
	home      string

	// Take hostsMu before mu if both are needed. Never hold either while
	// waiting on the network, readers or a desktop connection.
	mu      sync.Mutex
	live    map[string]*liveDesktop // keyed by saved profile ID
	closing map[string]bool
	retired sync.WaitGroup
	closed  bool
}

func (h *sessionHub) start() error {
	h.live = make(map[string]*liveDesktop)
	h.closing = make(map[string]bool)
	h.home = configuredDesktop
	if h.direct {
		hostsMu.Lock()
		defer hostsMu.Unlock()
		store, err := readHosts()
		if err != nil {
			return err
		}
		if store.Active != "" {
			h.home = store.Active
		}
		_, _, err = h.open(store, h.home)
		return err
	}
	_, _, err := h.open(hostStore{}, h.home)
	return err
}

// open reserves the profile before starting asynchronous connection work.
// The caller holds hostsMu so a save/delete cannot race profile selection.
func (h *sessionHub) open(store hostStore, profile string) (*liveDesktop, bool, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.closed || h.ctx.Err() != nil {
		return nil, false, context.Canceled
	}
	if d := h.live[profile]; d != nil {
		return d, false, nil
	}
	if h.closing[profile] {
		return nil, false, errClosing
	}
	name := "Configured desktop"
	if profile != configuredDesktop {
		i := slices.IndexFunc(store.Hosts, func(host savedHost) bool { return host.ID == profile })
		if i < 0 || profile == "" {
			return nil, false, errNoProfile
		}
		name = store.Hosts[i].Name
	}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return nil, false, err
	}
	ctx, cancel := context.WithCancel(h.ctx)
	feed := &videoFeed{ctx: ctx, bridge: h.bridge, fps: h.fps, timeout: h.timeout, fullVideo: h.fullVideo,
		gpu: make(map[bool]*gpuStream), behind: make(map[string]time.Time),
		readers: make(map[chan []byte]struct{}), streams: make(map[string]*streamStats)}
	if h.direct {
		feed.direct = startDirect(ctx, profile)
	}
	control := &desktopControl{feed: feed, token: h.token, slot: make(chan struct{}, 1), worker: inputWorker{bridge: h.bridge}}
	d := &liveDesktop{id: hex.EncodeToString(id[:]), profile: profile, name: name, control: control, cancel: cancel, handler: control.routes()}
	h.live[profile] = d
	return d, true, nil
}

var (
	errNoProfile = errors.New("Host profile was removed")
	errClosing   = errors.New("Desktop is disconnecting. Try again shortly.")
)

func (h *sessionHub) inUse(profile string) bool {
	if h == nil {
		return false // standalone profile editor
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.live[profile] != nil || h.closing[profile]
}

func (h *sessionHub) list() []desktopInfo {
	h.mu.Lock()
	desktops := make([]*liveDesktop, 0, len(h.live))
	for _, d := range h.live {
		desktops = append(desktops, d)
	}
	h.mu.Unlock()
	items := make([]desktopInfo, 0, len(desktops))
	for _, d := range desktops {
		items = append(items, d.info(h.home))
	}
	slices.SortFunc(items, func(a, b desktopInfo) int {
		if a.Default != b.Default {
			if a.Default {
				return -1
			}
			return 1
		}
		if cmp := strings.Compare(a.Name, b.Name); cmp != 0 {
			return cmp
		}
		return strings.Compare(a.ID, b.ID)
	})
	return items
}

// retire removes the route immediately. A close only affects this profile.
// Wait for requests before the feed workers, as a request can start an encoder.
func (h *sessionHub) retire(d *liveDesktop) {
	delete(h.live, d.profile)
	h.closing[d.profile] = true
	d.cancel()
	h.retired.Add(1)
	go func() {
		defer h.retired.Done()
		feed := d.control.feed
		if feed.direct != nil {
			<-feed.direct.done
		}
		d.requests.Wait()
		d.control.close()
		feed.workers.Wait()
		h.mu.Lock()
		delete(h.closing, d.profile)
		h.mu.Unlock()
	}()
}

func (h *sessionHub) close() {
	h.mu.Lock()
	h.closed = true
	for _, d := range h.live {
		h.retire(d)
	}
	h.mu.Unlock()
	h.retired.Wait()
}

func (h *sessionHub) disconnect(id string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	for _, d := range h.live {
		if d.id == id {
			h.retire(d)
			return true
		}
	}
	return false
}

func (h *sessionHub) serve(w http.ResponseWriter, r *http.Request) {
	id := ""
	if rest, ok := strings.CutPrefix(r.URL.Path, "/s/"); ok {
		var path string
		id, path, ok = strings.Cut(rest, "/")
		if !ok || !sessionKey.MatchString(id) || !h.direct {
			http.NotFound(w, r)
			return
		}
		// A viewer must be able to show a closed-session page and navigate
		// away. Never fall through to the home desktop for stale URLs.
		if path == "" && r.Method == http.MethodGet {
			viewerPage(w, r)
			return
		}
		r = r.Clone(r.Context())
		r.URL.Path, r.URL.RawPath = "/"+path, ""
		// Input sockets authenticate in the first message. All other
		// session endpoints, including video, require the control header.
		if path != "input" && !(&desktopControl{token: h.token}).authorized(r) {
			http.Error(w, "Open your control link to view this session.", http.StatusForbidden)
			return
		}
	}
	h.mu.Lock()
	d := h.live[h.home]
	if id != "" {
		d = nil
		for _, item := range h.live {
			if item.id == id {
				d = item
				break
			}
		}
	}
	if d != nil {
		d.requests.Add(1)
	}
	h.mu.Unlock()
	if d == nil {
		http.Error(w, "Session closed. Open Desktops to connect.", http.StatusGone)
		return
	}
	defer d.requests.Done()
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	stop := context.AfterFunc(d.control.feed.ctx, cancel)
	defer stop()
	d.handler.ServeHTTP(w, r.WithContext(ctx))
}

func (c *desktopControl) sessionList(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(c.hub.list())
}

func (c *desktopControl) disconnectSession(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	if !c.hub.disconnect(r.PathValue("id")) {
		http.Error(w, "Session already closed", http.StatusGone)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (c *desktopControl) connectHost(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	id := r.PathValue("id")
	hostsMu.Lock()
	store, err := readHosts()
	var d *liveDesktop
	var created bool
	if err == nil {
		d, created, err = c.hub.open(store, id)
	}
	hostsMu.Unlock()
	if err != nil {
		code := http.StatusInternalServerError
		if errors.Is(err, errNoProfile) {
			code = http.StatusNotFound
		}
		if errors.Is(err, errClosing) {
			code = http.StatusConflict
		}
		http.Error(w, err.Error(), code)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	if created {
		w.WriteHeader(http.StatusCreated)
	}
	json.NewEncoder(w).Encode(d.info(c.hub.home))
}

// Choosing the startup profile is explicit. It takes effect on the next
// service start, preserving the current default for other commands.
func (c *desktopControl) startupHost(w http.ResponseWriter, r *http.Request) {
	if !c.apiReady(w, r) {
		return
	}
	hostsMu.Lock()
	defer hostsMu.Unlock()
	store, err := readHosts()
	if err == nil {
		id := r.PathValue("id")
		if id == configuredDesktop {
			id = ""
		} else if !slices.ContainsFunc(store.Hosts, func(x savedHost) bool { return x.ID == id }) {
			http.Error(w, errNoProfile.Error(), http.StatusNotFound)
			return
		}
		store.Active = id
		err = writeHosts(store)
	}
	if err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func viewerPage(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(viewer)
}

func (h *sessionHub) routes() http.Handler {
	admin := &desktopControl{hub: h, token: h.token}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", viewerPage)
	mux.HandleFunc("GET /hosts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(hostsPage)
	})
	mux.HandleFunc("GET /font.woff2", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "font/woff2")
		w.Header().Set("Cache-Control", "public, max-age=604800")
		w.Write(pageFont)
	})
	mux.HandleFunc("GET /api/hosts", admin.savedHosts)
	mux.HandleFunc("POST /api/hosts", admin.savedHosts)
	mux.HandleFunc("DELETE /api/hosts", admin.savedHosts)
	mux.HandleFunc("POST /api/hosts/{id}/connect", admin.connectHost)
	mux.HandleFunc("POST /api/hosts/{id}/startup", admin.startupHost)
	mux.HandleFunc("GET /api/hosts/scan", admin.scanHosts)
	mux.HandleFunc("GET /api/sessions", admin.sessionList)
	mux.HandleFunc("DELETE /api/sessions/{id}", admin.disconnectSession)
	mux.HandleFunc("/", h.serve)
	return mux
}

func (c *desktopControl) routes() http.Handler {
	mux := http.NewServeMux()
	feed := c.feed
	mux.HandleFunc("GET /input", c.serve)
	mux.HandleFunc("POST /rdp/reconnect", c.reconnect)
	mux.HandleFunc("POST /rdp/resolution", c.changeResolution)
	mux.HandleFunc("POST /screenshot", feed.screenshotHandler())
	mux.HandleFunc("GET /stream.mjpeg", feed.stream)
	mux.HandleFunc("GET /desktop.mp4", feed.gpuVideo)
	mux.HandleFunc("GET /frames", feed.stream)
	mux.HandleFunc("GET /pixels", feed.pixels)
	mux.HandleFunc("GET /status", feed.status)
	mux.HandleFunc("GET /audio", c.streamAudio)
	mux.HandleFunc("GET /api/upload", c.uploadFile)
	mux.HandleFunc("POST /api/upload", c.uploadFile)
	mux.HandleFunc("GET /api/state", c.apiState)
	mux.HandleFunc("GET /api/screenshot", c.apiScreenshot)
	mux.HandleFunc("POST /api/input", c.apiInput)
	return mux
}
