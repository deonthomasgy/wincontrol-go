#ifndef WINCONTROL_DIRECT_AUDIO_H
#define WINCONTROL_DIRECT_AUDIO_H

#include <freerdp/freerdp.h>

typedef struct wc_audio_buffer wc_audio_buffer;
wc_audio_buffer* wc_audio_for_context(rdpContext* context);
wc_audio_buffer* wc_audio_new(rdpSettings* settings);
void wc_audio_free(wc_audio_buffer* audio);
size_t wc_audio_read(wc_audio_buffer* audio, uint8_t* dst, size_t capacity,
                     uint64_t* position, uint32_t* rate, uint16_t* channels, uint16_t* bits);

#endif
