//go:build cgo && !nofreerdp

#include "direct_freerdp.h"
#include "direct_audio.h"

#include <pthread.h>
#include <stdlib.h>
#include <string.h>

#include <freerdp/client.h>
#include <freerdp/client/cmdline.h>
#include <freerdp/client/disp.h>
#include <freerdp/error.h>
#include <freerdp/event.h>
#include <freerdp/freerdp.h>
#include <freerdp/codec/color.h>
#include <freerdp/gdi/gdi.h>
#include <freerdp/graphics.h>
#include <freerdp/input.h>
#include <freerdp/settings.h>
#include <winpr/synch.h>
#include <winpr/wlog.h>

struct wc_session
{
	rdpContext* context;
	wc_audio_buffer* audio;
	// Held while FreeRDP processes server data, while input is sent, and
	// while the screen is copied, so each sees a consistent connection.
	pthread_mutex_t lock;
	// Connected, with the GDI ready. Guarded by lock.
	int ready;
	DispClientContext* display;
	uint64_t max_monitor_area;
	int trust_changed;
	int certificate_changed;
	uint32_t last_error;
	uint32_t error_info;
	uint64_t sequence;
	// The mouse pointer, drawn into video frames. The image is BGRA. Guarded
	// by lock.
	uint8_t* cursor;
	int cursor_width, cursor_height, hot_x, hot_y;
	int cursor_visible;
	int pointer_x, pointer_y, pointer_placed;
	// The server's lock key lights (TS_SYNC_* flags).
	int led_flags;
	// Set by wc_stop. freerdp_connect clears an abort that came before it.
	int stopping;
};

typedef struct
{
	rdpClientContext common;
	wc_session* session;
} wc_context;

static wc_session* session_of(freerdp* instance)
{
	return ((wc_context*)instance->context)->session;
}

wc_audio_buffer* wc_audio_for_context(rdpContext* context)
{
	return ((wc_context*)context)->session->audio;
}

static BOOL wc_begin_paint(rdpContext* context)
{
	rdpGdi* gdi = context->gdi;
	if (gdi && gdi->primary && gdi->primary->hdc && gdi->primary->hdc->hwnd)
	{
		gdi->primary->hdc->hwnd->invalid->null = TRUE;
		gdi->primary->hdc->hwnd->ninvalid = 0;
	}
	return TRUE;
}

static BOOL wc_end_paint(rdpContext* context)
{
	rdpGdi* gdi = context->gdi;
	if (gdi && gdi->primary && gdi->primary->hdc && gdi->primary->hdc->hwnd &&
	    !gdi->primary->hdc->hwnd->invalid->null)
		__atomic_add_fetch(&((wc_context*)context)->session->sequence, 1, __ATOMIC_RELEASE);
	return TRUE;
}

static BOOL wc_desktop_resize(rdpContext* context)
{
	rdpSettings* settings = context->settings;
	if (!gdi_resize(context->gdi, freerdp_settings_get_uint32(settings, FreeRDP_DesktopWidth),
	                freerdp_settings_get_uint32(settings, FreeRDP_DesktopHeight)))
		return FALSE;
	__atomic_add_fetch(&((wc_context*)context)->session->sequence, 1, __ATOMIC_RELEASE);
	return TRUE;
}

// The standard arrow, for when the server asks for the default pointer.
static const char* const default_arrow[] = {
	"X           ", "XX          ", "X.X         ", "X..X        ", "X...X       ",
	"X....X      ", "X.....X     ", "X......X    ", "X.......X   ", "X........X  ",
	"X.........X ", "X......XXXXX", "X...X..X    ", "X..XX..X    ", "X.X  X..X   ",
	"XX   X..X   ", "X     X..X  ", "      X..X  ", "       XX   ",
};

static void bump(wc_session* s)
{
	__atomic_add_fetch(&s->sequence, 1, __ATOMIC_RELEASE);
}

static void set_default_cursor(wc_session* s)
{
	const int w = 12, h = (int)ARRAYSIZE(default_arrow);
	uint8_t* image = calloc((size_t)w * h, 4);
	if (!image)
		return;
	for (int y = 0; y < h; y++)
		for (int x = 0; x < w; x++)
		{
			uint8_t* p = image + ((size_t)y * w + x) * 4;
			char c = default_arrow[y][x];
			if (c == 'X' || c == '.')
			{
				uint8_t v = c == '.' ? 0xff : 0;
				p[0] = p[1] = p[2] = v;
				p[3] = 0xff;
			}
		}
	free(s->cursor);
	s->cursor = image;
	s->cursor_width = w;
	s->cursor_height = h;
	s->hot_x = s->hot_y = 0;
	s->cursor_visible = 1;
	bump(s);
}

static BOOL wc_pointer_new(rdpContext* context, rdpPointer* pointer)
{
	(void)context;
	(void)pointer;
	return TRUE;
}

static void wc_pointer_free(rdpContext* context, rdpPointer* pointer)
{
	(void)context;
	(void)pointer;
}

static BOOL wc_pointer_set(rdpContext* context, rdpPointer* pointer)
{
	wc_session* s = ((wc_context*)context)->session;
	if (pointer->width == 0 || pointer->height == 0 || pointer->width > 384 ||
	    pointer->height > 384)
	{
		s->cursor_visible = 0;
		bump(s);
		return TRUE;
	}
	uint8_t* image = calloc((size_t)pointer->width * pointer->height, 4);
	if (!image)
		return TRUE;
	if (!freerdp_image_copy_from_pointer_data(
	        image, PIXEL_FORMAT_BGRA32, pointer->width * 4, 0, 0, pointer->width, pointer->height,
	        pointer->xorMaskData, pointer->lengthXorMask, pointer->andMaskData,
	        pointer->lengthAndMask, pointer->xorBpp, context->gdi ? &context->gdi->palette : NULL))
	{
		free(image);
		return TRUE;
	}
	free(s->cursor);
	s->cursor = image;
	s->cursor_width = (int)pointer->width;
	s->cursor_height = (int)pointer->height;
	s->hot_x = (int)pointer->xPos;
	s->hot_y = (int)pointer->yPos;
	s->cursor_visible = 1;
	bump(s);
	return TRUE;
}

static BOOL wc_pointer_set_null(rdpContext* context)
{
	wc_session* s = ((wc_context*)context)->session;
	s->cursor_visible = 0;
	bump(s);
	return TRUE;
}

static BOOL wc_pointer_set_default(rdpContext* context)
{
	set_default_cursor(((wc_context*)context)->session);
	return TRUE;
}

static BOOL wc_pointer_set_position(rdpContext* context, UINT32 x, UINT32 y)
{
	wc_session* s = ((wc_context*)context)->session;
	s->pointer_x = (int)x;
	s->pointer_y = (int)y;
	s->pointer_placed = 1;
	bump(s);
	return TRUE;
}

// Draws the pointer into a packed BGRX frame.
static void draw_cursor(wc_session* s, uint8_t* frame, int width, int height)
{
	if (!s->cursor || !s->cursor_visible || !s->pointer_placed)
		return;
	int left = s->pointer_x - s->hot_x, top = s->pointer_y - s->hot_y;
	for (int y = 0; y < s->cursor_height; y++)
	{
		int fy = top + y;
		if (fy < 0 || fy >= height)
			continue;
		for (int x = 0; x < s->cursor_width; x++)
		{
			int fx = left + x;
			if (fx < 0 || fx >= width)
				continue;
			const uint8_t* c = s->cursor + ((size_t)y * s->cursor_width + x) * 4;
			unsigned a = c[3];
			if (a == 0)
				continue;
			uint8_t* p = frame + ((size_t)fy * width + fx) * 4;
			for (int i = 0; i < 3; i++)
				p[i] = (uint8_t)((c[i] * a + p[i] * (255 - a)) / 255);
		}
	}
}

static BOOL wc_keyboard_indicators(rdpContext* context, UINT16 led_flags)
{
	__atomic_store_n(&((wc_context*)context)->session->led_flags, led_flags, __ATOMIC_RELEASE);
	return TRUE;
}

static UINT wc_display_caps(DispClientContext* display, UINT32 monitors, UINT32 area_a, UINT32 area_b)
{
	wc_session* s = display->custom;
	s->max_monitor_area = monitors > 0 ? (uint64_t)area_a * area_b : 0;
	return CHANNEL_RC_OK;
}

static void wc_channel_connected(void* context, const ChannelConnectedEventArgs* event)
{
	if (strcmp(event->name, DISP_DVC_CHANNEL_NAME) != 0 || !event->pInterface)
		return;
	wc_session* s = ((wc_context*)context)->session;
	s->display = event->pInterface;
	s->display->custom = s;
	s->display->DisplayControlCaps = wc_display_caps;
}

static void wc_channel_disconnected(void* context, const ChannelDisconnectedEventArgs* event)
{
	if (strcmp(event->name, DISP_DVC_CHANNEL_NAME) == 0)
	{
		wc_session* s = ((wc_context*)context)->session;
		s->display = NULL;
		s->max_monitor_area = 0;
	}
}

static BOOL wc_pre_connect(freerdp* instance)
{
	// Runs after freerdp_connect resets the abort event.
	if (__atomic_load_n(&session_of(instance)->stopping, __ATOMIC_SEQ_CST))
		return FALSE;
	rdpSettings* settings = instance->context->settings;
	return PubSub_SubscribeChannelConnected(instance->context->pubSub, wc_channel_connected) >= 0 &&
	       PubSub_SubscribeChannelDisconnected(instance->context->pubSub, wc_channel_disconnected) >= 0 &&
	       freerdp_settings_set_uint32(settings, FreeRDP_OsMajorType, OSMAJORTYPE_UNIX) &&
	       freerdp_settings_set_uint32(settings, FreeRDP_OsMinorType, OSMINORTYPE_UNSPECIFIED);
}

static BOOL wc_post_connect(freerdp* instance)
{
	if (!gdi_init(instance, PIXEL_FORMAT_BGRX32))
		return FALSE;
	rdpPointer pointer = { 0 };
	pointer.size = sizeof(rdpPointer);
	pointer.New = wc_pointer_new;
	pointer.Free = wc_pointer_free;
	pointer.Set = wc_pointer_set;
	pointer.SetNull = wc_pointer_set_null;
	pointer.SetDefault = wc_pointer_set_default;
	pointer.SetPosition = wc_pointer_set_position;
	graphics_register_pointer(instance->context->graphics, &pointer);
	set_default_cursor(session_of(instance));
	rdpUpdate* update = instance->context->update;
	update->BeginPaint = wc_begin_paint;
	update->EndPaint = wc_end_paint;
	update->DesktopResize = wc_desktop_resize;
	update->SetKeyboardIndicators = wc_keyboard_indicators;
	return TRUE;
}

static void wc_post_disconnect(freerdp* instance)
{
	gdi_free(instance);
}

// The settings carry the credentials. Never ask for others.
static BOOL wc_authenticate(freerdp* instance, char** username, char** password, char** domain,
                            rdp_auth_reason reason)
{
	(void)instance;
	(void)domain;
	(void)reason;
	return *username && **username && *password && **password;
}

// A server seen for the first time is trusted from then on.
static DWORD wc_verify_certificate(freerdp* instance, const char* host, UINT16 port,
                                   const char* common_name, const char* subject,
                                   const char* issuer, const char* fingerprint, DWORD flags)
{
	(void)instance;
	(void)host;
	(void)port;
	(void)common_name;
	(void)subject;
	(void)issuer;
	(void)fingerprint;
	(void)flags;
	return 1;
}

static DWORD wc_verify_changed_certificate(freerdp* instance, const char* host, UINT16 port,
                                           const char* common_name, const char* subject,
                                           const char* issuer, const char* new_fingerprint,
                                           const char* old_subject, const char* old_issuer,
                                           const char* old_fingerprint, DWORD flags)
{
	(void)host;
	(void)port;
	(void)common_name;
	(void)subject;
	(void)issuer;
	(void)new_fingerprint;
	(void)old_subject;
	(void)old_issuer;
	(void)old_fingerprint;
	(void)flags;
	wc_session* s = session_of(instance);
	if (s->trust_changed)
		return 1;
	s->certificate_changed = 1;
	return 0;
}

static BOOL wc_client_new(freerdp* instance, rdpContext* context)
{
	(void)context;
	instance->PreConnect = wc_pre_connect;
	instance->PostConnect = wc_post_connect;
	instance->PostDisconnect = wc_post_disconnect;
	instance->AuthenticateEx = wc_authenticate;
	instance->VerifyCertificateEx = wc_verify_certificate;
	instance->VerifyChangedCertificateEx = wc_verify_changed_certificate;
	return TRUE;
}

static void wc_client_free(freerdp* instance, rdpContext* context)
{
	(void)instance;
	(void)context;
}

static pthread_once_t log_once = PTHREAD_ONCE_INIT;

static void quiet_logs(void)
{
	// FreeRDP logs every warning to standard output. Keep errors, unless
	// WLOG_LEVEL asks for more.
	if (!getenv("WLOG_LEVEL"))
	{
		WLog_SetLogLevel(WLog_GetRoot(), WLOG_ERROR);
		// NLA tries Kerberos before NTLM and logs its failure on a host
		// without a Kerberos realm, which is the usual case.
		WLog_SetLogLevel(WLog_Get("com.winpr.sspi.Kerberos"), WLOG_OFF);
	}
}

wc_session* wc_new(const wc_options* o)
{
	pthread_once(&log_once, quiet_logs);
	wc_session* s = calloc(1, sizeof(*s));
	if (!s)
		return NULL;
	if (pthread_mutex_init(&s->lock, NULL) != 0)
	{
		free(s);
		return NULL;
	}
	RDP_CLIENT_ENTRY_POINTS entry = { 0 };
	entry.Version = RDP_CLIENT_INTERFACE_VERSION;
	entry.Size = sizeof(RDP_CLIENT_ENTRY_POINTS_V1);
	entry.ContextSize = sizeof(wc_context);
	entry.ClientNew = wc_client_new;
	entry.ClientFree = wc_client_free;
	rdpContext* context = freerdp_client_context_new(&entry);
	if (!context)
	{
		pthread_mutex_destroy(&s->lock);
		free(s);
		return NULL;
	}
	((wc_context*)context)->session = s;
	s->context = context;
	s->trust_changed = o->trust_changed;

	rdpSettings* settings = context->settings;
	BOOL ok = freerdp_settings_set_string(settings, FreeRDP_ServerHostname, o->host) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_ServerPort, (UINT32)o->port) &&
	          freerdp_settings_set_string(settings, FreeRDP_Username, o->user) &&
	          freerdp_settings_set_string(settings, FreeRDP_Password, o->password) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_DesktopWidth, (UINT32)o->width) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_DesktopHeight, (UINT32)o->height) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_ColorDepth, 32) &&
	          freerdp_settings_set_bool(settings, FreeRDP_SoftwareGdi, TRUE) &&
	          freerdp_settings_set_string(settings, FreeRDP_ConfigPath, o->config_path) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_TcpConnectTimeout, 10000) &&
	          // wincontrol reconnects itself, with its own rules for when.
	          freerdp_settings_set_bool(settings, FreeRDP_AutoReconnectionEnabled, FALSE) &&
	          // US keyboard scancodes.
	          freerdp_settings_set_uint32(settings, FreeRDP_KeyboardLayout, 0x0409) &&
	          freerdp_settings_set_bool(settings, FreeRDP_RedirectClipboard, FALSE) &&
	          freerdp_settings_set_bool(settings, FreeRDP_SupportDisplayControl, TRUE) &&
	          // The graphics pipeline needs a channel add-in. Plain bitmap
	          // updates need none.
	          freerdp_settings_set_bool(settings, FreeRDP_SupportGraphicsPipeline, FALSE) &&
	          freerdp_settings_set_uint32(settings, FreeRDP_ConnectionType, CONNECTION_TYPE_LAN) &&
	          freerdp_settings_set_bool(settings, FreeRDP_AllowFontSmoothing, TRUE);
	if (ok && o->domain && *o->domain)
		ok = freerdp_settings_set_string(settings, FreeRDP_Domain, o->domain);
	// Without a domain, Kerberos cannot apply: go straight to NTLM.
	else if (ok)
		ok = freerdp_settings_set_string(settings, FreeRDP_AuthenticationPackageList, "!kerberos");
	if (ok && o->upload_path && *o->upload_path)
	{
		const char* drive[] = { "drive", "Uploads", o->upload_path };
		ok = freerdp_client_add_device_channel(settings, ARRAYSIZE(drive), drive);
	}
	if (ok)
	{
		s->audio = wc_audio_new(settings);
		ok = freerdp_settings_set_bool(settings, FreeRDP_AudioPlayback, s->audio != NULL);
	}
	if (!ok)
	{
		wc_free(s);
		return NULL;
	}
	return s;
}

int wc_connect(wc_session* s)
{
	freerdp* instance = s->context->instance;
	if (__atomic_load_n(&s->stopping, __ATOMIC_SEQ_CST))
	{
		s->last_error = FREERDP_ERROR_CONNECT_CANCELLED;
		return 0;
	}
	if (!freerdp_connect(instance))
	{
		s->last_error = freerdp_get_last_error(s->context);
		s->error_info = freerdp_error_info(instance);
		return 0;
	}
	pthread_mutex_lock(&s->lock);
	s->ready = s->context->gdi != NULL;
	pthread_mutex_unlock(&s->lock);
	if (!s->ready)
	{
		freerdp_disconnect(instance);
		return 0;
	}
	__atomic_add_fetch(&s->sequence, 1, __ATOMIC_RELEASE);
	return 1;
}

void wc_loop(wc_session* s)
{
	rdpContext* context = s->context;
	HANDLE handles[MAXIMUM_WAIT_OBJECTS] = { 0 };
	while (!freerdp_shall_disconnect_context(context))
	{
		DWORD count = freerdp_get_event_handles(context, handles, ARRAYSIZE(handles));
		if (count == 0)
			break;
		if (WaitForMultipleObjects(count, handles, FALSE, 100) == WAIT_FAILED)
			break;
		pthread_mutex_lock(&s->lock);
		BOOL ok = freerdp_check_event_handles(context);
		pthread_mutex_unlock(&s->lock);
		if (!ok)
			break;
	}
	pthread_mutex_lock(&s->lock);
	s->ready = 0;
	pthread_mutex_unlock(&s->lock);
	s->last_error = freerdp_get_last_error(context);
	s->error_info = freerdp_error_info(context->instance);
	freerdp_disconnect(context->instance);
}

void wc_stop(wc_session* s)
{
	__atomic_store_n(&s->stopping, 1, __ATOMIC_SEQ_CST);
	freerdp_abort_connect_context(s->context);
}

void wc_free(wc_session* s)
{
	if (!s)
		return;
	if (s->context)
		freerdp_client_context_free(s->context);
	wc_audio_free(s->audio);
	free(s->cursor);
	pthread_mutex_destroy(&s->lock);
	free(s);
}

uint32_t wc_last_error(wc_session* s)
{
	return s->last_error;
}

uint32_t wc_error_info(wc_session* s)
{
	return s->error_info;
}

int wc_certificate_changed(wc_session* s)
{
	return s->certificate_changed;
}

const char* wc_error_name(uint32_t code)
{
	return freerdp_get_last_error_name(code);
}

uint64_t wc_sequence(wc_session* s)
{
	return __atomic_load_n(&s->sequence, __ATOMIC_ACQUIRE);
}

int wc_snapshot(wc_session* s, uint8_t* dst, size_t capacity, int cursor, int* width, int* height,
                uint64_t* sequence)
{
	pthread_mutex_lock(&s->lock);
	rdpGdi* gdi = s->context->gdi;
	if (!s->ready || !gdi || !gdi->primary_buffer)
	{
		pthread_mutex_unlock(&s->lock);
		return 0;
	}
	size_t row = (size_t)gdi->width * 4;
	*width = (int)gdi->width;
	*height = (int)gdi->height;
	*sequence = __atomic_load_n(&s->sequence, __ATOMIC_ACQUIRE);
	if (capacity < row * gdi->height)
	{
		pthread_mutex_unlock(&s->lock);
		return -1;
	}
	if (gdi->stride == row)
		memcpy(dst, gdi->primary_buffer, row * gdi->height);
	else
		for (UINT32 y = 0; y < gdi->height; y++)
			memcpy(dst + y * row, gdi->primary_buffer + (size_t)y * gdi->stride, row);
	if (cursor)
		draw_cursor(s, dst, (int)gdi->width, (int)gdi->height);
	pthread_mutex_unlock(&s->lock);
	return 1;
}

size_t wc_read_audio(wc_session* s, uint8_t* dst, size_t capacity,
                     uint64_t* position, uint32_t* rate, uint16_t* channels, uint16_t* bits)
{
	return wc_audio_read(s->audio, dst, capacity, position, rate, channels, bits);
}

int wc_resize(wc_session* s, uint32_t width, uint32_t height)
{
	DISPLAY_CONTROL_MONITOR_LAYOUT monitor = {
		.Flags = DISPLAY_CONTROL_MONITOR_PRIMARY,
		.Width = width,
		.Height = height,
		.PhysicalWidth = width * 254 / 960,
		.PhysicalHeight = height * 254 / 960,
		.DesktopScaleFactor = 100,
		.DeviceScaleFactor = 100,
	};
	pthread_mutex_lock(&s->lock);
	int ok = s->ready && s->display && s->display->SendMonitorLayout &&
	         (uint64_t)width * height <= s->max_monitor_area &&
	         s->display->SendMonitorLayout(s->display, 1, &monitor) == CHANNEL_RC_OK;
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_mouse(wc_session* s, uint16_t flags, uint16_t x, uint16_t y)
{
	pthread_mutex_lock(&s->lock);
	int ok = s->ready && freerdp_input_send_mouse_event(s->context->input, flags, x, y);
	if (ok && (!s->pointer_placed || s->pointer_x != x || s->pointer_y != y))
	{
		s->pointer_x = x;
		s->pointer_y = y;
		s->pointer_placed = 1;
		if (s->cursor_visible)
			bump(s);
	}
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_key(wc_session* s, int down, uint32_t scancode)
{
	pthread_mutex_lock(&s->lock);
	int ok = s->ready &&
	         freerdp_input_send_keyboard_event_ex(s->context->input, down ? TRUE : FALSE, FALSE,
	                                              scancode);
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_unicode(wc_session* s, int down, uint16_t code)
{
	pthread_mutex_lock(&s->lock);
	int ok = s->ready && freerdp_input_send_unicode_keyboard_event(
	                         s->context->input, down ? 0 : KBD_FLAGS_RELEASE, code);
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_synchronize(wc_session* s, uint32_t flags)
{
	pthread_mutex_lock(&s->lock);
	int ok = s->ready && freerdp_input_send_synchronize_event(s->context->input, flags);
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_pause(wc_session* s)
{
	pthread_mutex_lock(&s->lock);
	int ok = s->ready && freerdp_input_send_keyboard_pause_event(s->context->input);
	pthread_mutex_unlock(&s->lock);
	return ok;
}

int wc_led_flags(wc_session* s)
{
	return __atomic_load_n(&s->led_flags, __ATOMIC_ACQUIRE);
}

void wc_toggle_caps(wc_session* s)
{
	__atomic_xor_fetch(&s->led_flags, 0x04, __ATOMIC_ACQ_REL);
}
