//go:build cgo && !nofreerdp

#include "direct_audio.h"

#include <pthread.h>
#include <stdlib.h>
#include <string.h>

#include <freerdp/addin.h>
#include <freerdp/client/channels.h>
#include <freerdp/client/cmdline.h>
#include <freerdp/client/rdpsnd.h>
#include <freerdp/settings.h>

struct wc_audio_buffer
{
	// The sound channel runs on its own thread.
	pthread_mutex_t lock;
	uint64_t position;
	size_t available;
	uint32_t rate;
	uint16_t channels, bits;
	uint8_t data[384000];
};

typedef struct
{
	rdpsndDevicePlugin plugin;
	wc_audio_buffer* audio;
} wc_audio_device;

static BOOL audio_format_supported(rdpsndDevicePlugin* plugin, const AUDIO_FORMAT* format)
{
	(void)plugin;
	return format->wFormatTag == WAVE_FORMAT_PCM &&
	       format->nChannels >= 1 && format->nChannels <= 2 &&
	       format->nSamplesPerSec >= 8000 && format->nSamplesPerSec <= 96000 &&
	       (format->wBitsPerSample == 8 || format->wBitsPerSample == 16);
}

static BOOL audio_open(rdpsndDevicePlugin* plugin, const AUDIO_FORMAT* format, UINT32 latency)
{
	(void)latency;
	if (!audio_format_supported(plugin, format))
		return FALSE;
	wc_audio_buffer* audio = ((wc_audio_device*)plugin)->audio;
	pthread_mutex_lock(&audio->lock);
	audio->available = 0;
	audio->rate = format->nSamplesPerSec;
	audio->channels = format->nChannels;
	audio->bits = format->wBitsPerSample;
	pthread_mutex_unlock(&audio->lock);
	return TRUE;
}

static UINT audio_play(rdpsndDevicePlugin* plugin, const BYTE* data, size_t size)
{
	wc_audio_buffer* audio = ((wc_audio_device*)plugin)->audio;
	pthread_mutex_lock(&audio->lock);
	if (audio->rate)
	{
		size_t frame = audio->channels * (audio->bits / 8);
		size -= size % frame;
		const size_t capacity = sizeof(audio->data);
		if (size > capacity)
		{
			data += size - capacity;
			size = capacity;
		}
		size_t offset = audio->position % capacity;
		size_t first = size < capacity - offset ? size : capacity - offset;
		memcpy(audio->data + offset, data, first);
		memcpy(audio->data, data + first, size - first);
		audio->position += size;
		audio->available += size;
		if (audio->available > capacity)
			audio->available = capacity;
	}
	pthread_mutex_unlock(&audio->lock);
	return 0;
}

static UINT32 audio_volume(rdpsndDevicePlugin* plugin)
{
	(void)plugin;
	return UINT32_MAX;
}

static void audio_device_free(rdpsndDevicePlugin* plugin)
{
	free(plugin);
}

static UINT VCAPITYPE audio_device_entry(PFREERDP_RDPSND_DEVICE_ENTRY_POINTS entry)
{
	rdpContext* context = freerdp_rdpsnd_get_context(entry->rdpsnd);
	wc_audio_buffer* audio = context ? wc_audio_for_context(context) : NULL;
	if (!audio)
		return CHANNEL_RC_INITIALIZATION_ERROR;
	wc_audio_device* device = calloc(1, sizeof(*device));
	if (!device)
		return CHANNEL_RC_NO_MEMORY;
	device->audio = audio;
	device->plugin.FormatSupported = audio_format_supported;
	device->plugin.Open = audio_open;
	device->plugin.Free = audio_device_free;
	device->plugin.Play = audio_play;
	device->plugin.GetVolume = audio_volume;
	entry->pRegisterRdpsndDevice(entry->rdpsnd, &device->plugin);
	return CHANNEL_RC_OK;
}

static PVIRTUALCHANNELENTRY load_addin(const char* name, const char* subsystem, const char* type, DWORD flags)
{
	if (name && subsystem && strcmp(name, RDPSND_CHANNEL_NAME) == 0 && strcmp(subsystem, "wincontrol") == 0)
		return WINPR_FUNC_PTR_CAST(&audio_device_entry, PVIRTUALCHANNELENTRY);
	return freerdp_channels_load_static_addin_entry(name, subsystem, type, flags);
}

wc_audio_buffer* wc_audio_new(rdpSettings* settings)
{
	wc_audio_buffer* audio = calloc(1, sizeof(*audio));
	if (!audio)
		return NULL;
	if (pthread_mutex_init(&audio->lock, NULL) != 0)
	{
		free(audio);
		return NULL;
	}
	const char* args[] = { RDPSND_CHANNEL_NAME, "sys:wincontrol", "format:1" };
	if (freerdp_register_addin_provider(load_addin, 0) != CHANNEL_RC_OK ||
	    !freerdp_client_add_static_channel(settings, ARRAYSIZE(args), args) ||
	    !freerdp_client_add_dynamic_channel(settings, ARRAYSIZE(args), args))
	{
		wc_audio_free(audio);
		return NULL;
	}
	return audio;
}

void wc_audio_free(wc_audio_buffer* audio)
{
	if (!audio)
		return;
	pthread_mutex_destroy(&audio->lock);
	free(audio);
}

size_t wc_audio_read(wc_audio_buffer* audio, uint8_t* dst, size_t capacity,
                     uint64_t* position, uint32_t* rate, uint16_t* channels, uint16_t* bits)
{
	if (!audio)
		return 0;
	pthread_mutex_lock(&audio->lock);
	if (*position == UINT64_MAX || *position > audio->position)
		*position = audio->position;
	const size_t ring_size = sizeof(audio->data);
	uint64_t first_available = audio->position - audio->available;
	if (*position < first_available)
		*position = first_available;
	size_t size = audio->position - *position;
	if (size > capacity)
	{
		size_t frame = audio->channels * (audio->bits / 8);
		size = capacity - capacity % frame;
		*position = audio->position - size;
	}
	size_t offset = *position % ring_size;
	size_t first = size < ring_size - offset ? size : ring_size - offset;
	memcpy(dst, audio->data + offset, first);
	memcpy(dst + first, audio->data, size - first);
	*position += size;
	*rate = audio->rate;
	*channels = audio->channels;
	*bits = audio->bits;
	pthread_mutex_unlock(&audio->lock);
	return size;
}
