//go:build cgo && !nofreerdp

package main

/*
#cgo pkg-config: freerdp-client3 freerdp3 winpr3
#cgo CFLAGS: -Wno-deprecated-declarations
#include <stdlib.h>
#include <string.h>
#include "direct_freerdp.h"
*/
import "C"

import (
	"errors"
	"sync"
	"unsafe"
)

const freerdpBuiltIn = true

// One RDP connection made with libfreerdp.
type freedesktopEngine struct {
	// Read-held by every call into the session, write-held to free it.
	mu sync.RWMutex
	s  *C.wc_session
}

func openRDP(o rdpOptions) (desktopEngine, error) {
	strings := []*C.char{C.CString(o.host), C.CString(o.user), C.CString(o.domain), C.CString(o.password), C.CString(o.configPath), C.CString(o.uploadPath)}
	defer func() {
		for _, s := range strings {
			// Overwrite the password copy before freeing it.
			C.memset(unsafe.Pointer(s), 0, C.strlen(s))
			C.free(unsafe.Pointer(s))
		}
	}()
	options := C.wc_options{
		host:          strings[0],
		port:          C.int(o.port),
		user:          strings[1],
		domain:        strings[2],
		password:      strings[3],
		width:         C.int(o.width),
		height:        C.int(o.height),
		config_path:   strings[4],
		upload_path:   strings[5],
		trust_changed: 0,
	}
	if o.trustChanged {
		options.trust_changed = 1
	}
	s := C.wc_new(&options)
	if s == nil {
		return nil, errors.New("FreeRDP could not set up a connection")
	}
	return &freedesktopEngine{s: s}, nil
}

func (e *freedesktopEngine) connect() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if C.wc_connect(e.s) != 1 {
		return false
	}
	C.wc_synchronize(e.s, 0)
	return true
}

func (e *freedesktopEngine) loop() {
	e.mu.RLock()
	defer e.mu.RUnlock()
	C.wc_loop(e.s)
}

func (e *freedesktopEngine) stop() {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s != nil {
		C.wc_stop(e.s)
	}
}

func (e *freedesktopEngine) close() {
	e.mu.Lock()
	defer e.mu.Unlock()
	C.wc_free(e.s)
	e.s = nil
}

func (e *freedesktopEngine) end(connected bool, o rdpOptions) (error, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	code := uint32(C.wc_last_error(e.s))
	return describeRDPEnd(rdpFailureInfo{
		code:               code,
		name:               C.GoString(C.wc_error_name(C.uint32_t(code))),
		errorInfo:          uint32(C.wc_error_info(e.s)),
		certificateChanged: C.wc_certificate_changed(e.s) != 0,
	}, connected, o)
}

func (e *freedesktopEngine) sequence() (uint64, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s == nil {
		return 0, false
	}
	return uint64(C.wc_sequence(e.s)), true
}

func (e *freedesktopEngine) snapshot(dst []byte, cursor bool) ([]byte, int, int, uint64, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s == nil {
		return dst, 0, 0, 0, false
	}
	for {
		var width, height C.int
		var sequence C.uint64_t
		var ptr *C.uint8_t
		if len(dst) > 0 {
			ptr = (*C.uint8_t)(unsafe.Pointer(&dst[0]))
		}
		withCursor := C.int(0)
		if cursor {
			withCursor = 1
		}
		switch C.wc_snapshot(e.s, ptr, C.size_t(len(dst)), withCursor, &width, &height, &sequence) {
		case 1:
			return dst[:int(width)*int(height)*4], int(width), int(height), uint64(sequence), true
		case -1:
			dst = make([]byte, int(width)*int(height)*4)
		default:
			return dst, 0, 0, 0, false
		}
	}
}

func (e *freedesktopEngine) mouse(flags uint16, x, y int) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.s != nil && C.wc_mouse(e.s, C.uint16_t(flags), C.uint16_t(x), C.uint16_t(y)) == 1
}

func (e *freedesktopEngine) resize(width, height int) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.s != nil && C.wc_resize(e.s, C.uint32_t(width), C.uint32_t(height)) == 1
}

func (e *freedesktopEngine) audio(dst []byte, position *uint64) (int, audioFormat) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s == nil || len(dst) == 0 {
		return 0, audioFormat{}
	}
	var rate C.uint32_t
	var channels, bits C.uint16_t
	cursor := C.uint64_t(*position)
	n := C.wc_read_audio(e.s, (*C.uint8_t)(unsafe.Pointer(&dst[0])), C.size_t(len(dst)), &cursor, &rate, &channels, &bits)
	*position = uint64(cursor)
	return int(n), audioFormat{uint32(rate), uint16(channels), uint16(bits)}
}

func (e *freedesktopEngine) key(down bool, scancode uint32) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	d := C.int(0)
	if down {
		d = 1
	}
	return e.s != nil && C.wc_key(e.s, d, C.uint32_t(scancode)) == 1
}

func (e *freedesktopEngine) unicode(down bool, code uint16) bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	d := C.int(0)
	if down {
		d = 1
	}
	return e.s != nil && C.wc_unicode(e.s, d, C.uint16_t(code)) == 1
}

func (e *freedesktopEngine) size() (int, int, bool) {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s == nil {
		return 0, 0, false
	}
	var width, height C.int
	var sequence C.uint64_t
	if C.wc_snapshot(e.s, nil, 0, 0, &width, &height, &sequence) == 0 {
		return 0, 0, false
	}
	return int(width), int(height), true
}

func (e *freedesktopEngine) pause() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.s != nil && C.wc_pause(e.s) == 1
}

func (e *freedesktopEngine) capsLock() bool {
	e.mu.RLock()
	defer e.mu.RUnlock()
	return e.s != nil && C.wc_led_flags(e.s)&0x04 != 0
}

func (e *freedesktopEngine) toggleCaps() {
	e.mu.RLock()
	defer e.mu.RUnlock()
	if e.s != nil {
		C.wc_toggle_caps(e.s)
	}
}

func (e *freedesktopEngine) sendKey(name string, held []uint32) error { return sendRDPKey(e, name, held) }
func (e *freedesktopEngine) typeRune(r rune) error                    { return typeRDPRune(e, r) }
