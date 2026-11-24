// A minimal RDP client built on libfreerdp: one connection, drawn by
// FreeRDP's software GDI into a BGRX frame buffer that Go copies from, with
// mouse and keyboard input sent straight to the server.
#ifndef WINCONTROL_DIRECT_FREERDP_H
#define WINCONTROL_DIRECT_FREERDP_H

#include <stddef.h>
#include <stdint.h>

typedef struct wc_session wc_session;

typedef struct
{
	const char* host;
	int port;
	const char* user;
	const char* domain;
	const char* password;
	int width;
	int height;
	// FreeRDP keeps the certificates it trusts under this directory.
	const char* config_path;
	// The one directory redirected to Windows for uploads.
	const char* upload_path;
	// Accept a certificate that differs from the one trusted before.
	int trust_changed;
} wc_options;

// Returns NULL when FreeRDP cannot be set up.
wc_session* wc_new(const wc_options* options);
// Connects. Returns 1 on success. Blocks; wc_stop interrupts it.
int wc_connect(wc_session* s);
// Processes the connection until it ends. Blocks; wc_stop ends it.
void wc_loop(wc_session* s);
// Safe from any thread while wc_connect or wc_loop runs.
void wc_stop(wc_session* s);
void wc_free(wc_session* s);

// The FreeRDP error of a failed connection, or of the connection's end.
uint32_t wc_last_error(wc_session* s);
// Why the server ended the session (an ERRINFO code), or 0.
uint32_t wc_error_info(wc_session* s);
// The server presented a certificate other than the trusted one.
int wc_certificate_changed(wc_session* s);
const char* wc_error_name(uint32_t code);

// Counts screen updates.
uint64_t wc_sequence(wc_session* s);
// Copies the screen into dst, packed BGRX rows, with the mouse pointer drawn
// in when cursor is set. Returns 0 while not connected, -1 when dst is smaller
// than width * height * 4 (width and height are still reported), and 1 on
// success.
int wc_snapshot(wc_session* s, uint8_t* dst, size_t capacity, int cursor, int* width, int* height,
                uint64_t* sequence);

// Each returns 1 when the input was sent.
int wc_mouse(wc_session* s, uint16_t flags, uint16_t x, uint16_t y);
int wc_resize(wc_session* s, uint32_t width, uint32_t height);
size_t wc_read_audio(wc_session* s, uint8_t* dst, size_t capacity,
                     uint64_t* position, uint32_t* rate, uint16_t* channels, uint16_t* bits);
int wc_key(wc_session* s, int down, uint32_t scancode);
int wc_unicode(wc_session* s, int down, uint16_t code);
// Sets the server's lock keys (TS_SYNC_* flags).
int wc_synchronize(wc_session* s, uint32_t flags);
// Presses and releases Pause.
int wc_pause(wc_session* s);
// The server's lock key lights (TS_SYNC_* flags).
int wc_led_flags(wc_session* s);
// Notes a Caps Lock press until the server reports its lights.
void wc_toggle_caps(wc_session* s);

#endif
