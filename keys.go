package main

import (
	"strconv"
	"strings"
)

// RDP keyboard scancodes for a US layout. Extended keys carry 0x100.

type scanKey struct {
	code  uint32
	shift bool
}

const (
	scanShift      = 0x2A
	scanRightShift = 0x36
	scanCapsLock   = 0x3A
)

var modifierKeys = map[string]uint32{
	"ctrl": 0x1D, "control": 0x1D, "control_l": 0x1D, "control_r": 0x11D,
	"alt": 0x38, "alt_l": 0x38, "alt_r": 0x138,
	"shift": scanShift, "shift_l": scanShift, "shift_r": scanRightShift,
	"super": 0x15B, "super_l": 0x15B, "super_r": 0x15C, "meta": 0x15B, "meta_l": 0x15B, "meta_r": 0x15C, "win": 0x15B,
}

// Characters, with the key that types each.
var textKeys = func() map[rune]scanKey {
	keys := map[rune]scanKey{'\n': {0x1C, false}, '\t': {0x0F, false}, ' ': {0x39, false}}
	rows := []struct {
		codes          []uint32
		plain, shifted string
	}{
		{[]uint32{0x29, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07, 0x08, 0x09, 0x0A, 0x0B, 0x0C, 0x0D}, "`1234567890-=", "~!@#$%^&*()_+"},
		{[]uint32{0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18, 0x19, 0x1A, 0x1B, 0x2B}, "qwertyuiop[]\\", "QWERTYUIOP{}|"},
		{[]uint32{0x1E, 0x1F, 0x20, 0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28}, "asdfghjkl;'", "ASDFGHJKL:\""},
		{[]uint32{0x2C, 0x2D, 0x2E, 0x2F, 0x30, 0x31, 0x32, 0x33, 0x34, 0x35}, "zxcvbnm,./", "ZXCVBNM<>?"},
	}
	for _, row := range rows {
		for i, code := range row.codes {
			keys[rune(row.plain[i])] = scanKey{code, false}
			keys[rune(row.shifted[i])] = scanKey{code, true}
		}
	}
	return keys
}()

// X keysym names, in lower case, as xdotool and the viewer name keys.
var namedScanKeys = map[string]scanKey{
	"return": {0x1C, false}, "enter": {0x1C, false}, "kp_enter": {0x11C, false},
	"escape": {0x01, false}, "esc": {0x01, false}, "tab": {0x0F, false}, "iso_left_tab": {0x0F, true},
	"backspace": {0x0E, false}, "delete": {0x153, false}, "insert": {0x152, false},
	"home": {0x147, false}, "end": {0x14F, false},
	"prior": {0x149, false}, "page_up": {0x149, false}, "next": {0x151, false}, "page_down": {0x151, false},
	"left": {0x14B, false}, "up": {0x148, false}, "right": {0x14D, false}, "down": {0x150, false},
	"caps_lock": {0x3A, false}, "num_lock": {0x145, false}, "scroll_lock": {0x46, false},
	"print": {0x137, false}, "menu": {0x15D, false},
	"space": {0x39, false}, "minus": {0x0C, false}, "equal": {0x0D, false},
	"bracketleft": {0x1A, false}, "bracketright": {0x1B, false}, "backslash": {0x2B, false},
	"semicolon": {0x27, false}, "apostrophe": {0x28, false}, "grave": {0x29, false},
	"comma": {0x33, false}, "period": {0x34, false}, "slash": {0x35, false},
	"exclam": {0x02, true}, "at": {0x03, true}, "numbersign": {0x04, true}, "dollar": {0x05, true},
	"percent": {0x06, true}, "asciicircum": {0x07, true}, "ampersand": {0x08, true}, "asterisk": {0x09, true},
	"parenleft": {0x0A, true}, "parenright": {0x0B, true}, "underscore": {0x0C, true}, "plus": {0x0D, true},
	"braceleft": {0x1A, true}, "braceright": {0x1B, true}, "bar": {0x2B, true}, "colon": {0x27, true},
	"quotedbl": {0x28, true}, "asciitilde": {0x29, true}, "less": {0x33, true}, "greater": {0x34, true},
	"question": {0x35, true},
	"kp_0":     {0x52, false}, "kp_1": {0x4F, false}, "kp_2": {0x50, false}, "kp_3": {0x51, false},
	"kp_4": {0x4B, false}, "kp_5": {0x4C, false}, "kp_6": {0x4D, false}, "kp_7": {0x47, false},
	"kp_8": {0x48, false}, "kp_9": {0x49, false}, "kp_decimal": {0x53, false},
	"kp_home": {0x47, false}, "kp_up": {0x48, false}, "kp_prior": {0x49, false}, "kp_page_up": {0x49, false},
	"kp_left": {0x4B, false}, "kp_begin": {0x4C, false}, "kp_right": {0x4D, false}, "kp_end": {0x4F, false},
	"kp_down": {0x50, false}, "kp_next": {0x51, false}, "kp_page_down": {0x51, false}, "kp_insert": {0x52, false},
	"kp_delete": {0x53, false}, "kp_equal": {0x59, false}, "sys_req": {0x54, false},
	"kp_add": {0x4E, false}, "kp_subtract": {0x4A, false}, "kp_multiply": {0x37, false}, "kp_divide": {0x135, false},
}

// Function keys F1 to F24.
var functionScanKeys = []uint32{0x3B, 0x3C, 0x3D, 0x3E, 0x3F, 0x40, 0x41, 0x42, 0x43, 0x44, 0x57, 0x58,
	0x64, 0x65, 0x66, 0x67, 0x68, 0x69, 0x6A, 0x6B, 0x6C, 0x6D, 0x6E, 0x76}

func lookupKey(name string) (scanKey, bool) {
	if r := []rune(name); len(r) == 1 {
		// As with xdotool, a capital letter or a shifted symbol adds Shift.
		key, ok := textKeys[r[0]]
		return key, ok
	}
	lower := strings.ToLower(name)
	if key, ok := namedScanKeys[lower]; ok {
		return key, true
	}
	if code, ok := modifierKeys[lower]; ok {
		return scanKey{code, false}, true
	}
	if strings.HasPrefix(lower, "f") {
		if n, err := strconv.Atoi(lower[1:]); err == nil && n >= 1 && n <= len(functionScanKeys) && lower == "f"+strconv.Itoa(n) {
			return scanKey{functionScanKeys[n-1], false}, true
		}
	}
	return scanKey{}, false
}
