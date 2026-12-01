package main

import (
	"fmt"
	"strings"
)

func (e *vncEngine) mouse(flags uint16, x, y int) bool {
	if x < 0 || x > 65535 || y < 0 || y > 65535 {
		return false
	}
	send := func(mask byte) bool {
		data := []byte{5, mask, 0, 0, 0, 0}
		be.PutUint16(data[2:], uint16(x))
		be.PutUint16(data[4:], uint16(y))
		return e.send(data) == nil
	}
	if flags&(ptrWheel|ptrWheelHoriz) != 0 {
		// RFB wheel buttons: 4 up, 5 down, 6 left, 7 right.
		bit := 3
		negative := flags&0x100 != 0
		if flags&ptrWheelHoriz != 0 {
			bit = 5
			negative = !negative
		}
		if negative {
			bit++
		}
		return send(e.buttons|1<<bit) && send(e.buttons)
	}
	for button := 1; button <= 3; button++ {
		if flags&buttonFlag(button) != 0 {
			mask := byte(1 << (button - 1))
			if flags&ptrDown != 0 {
				e.buttons |= mask
			} else {
				e.buttons &^= mask
			}
		}
	}
	return send(e.buttons)
}

func (e *vncEngine) keyEvent(down bool, sym uint32) bool {
	data := []byte{4, 0, 0, 0, 0, 0, 0, 0}
	if down {
		data[1] = 1
	}
	be.PutUint32(data[4:], sym)
	return e.send(data) == nil
}

func runeKeysym(r rune) uint32 {
	switch r {
	case '\n', '\r':
		return 0xff0d
	case '\t':
		return 0xff09
	}
	if r <= 0xff {
		return uint32(r)
	}
	return 0x01000000 | uint32(r)
}

func (e *vncEngine) typeRune(r rune) error {
	sym := runeKeysym(r)
	if !e.keyEvent(true, sym) || !e.keyEvent(false, sym) {
		return errNotConnected
	}
	return nil
}

var vncModifier = map[uint32]uint32{
	0x1d: 0xffe3, 0x11d: 0xffe4, 0x38: 0xffe9, 0x138: 0xffea,
	scanShift: 0xffe1, scanRightShift: 0xffe2, 0x15b: 0xffeb, 0x15c: 0xffec,
}

// Nonprinting X keysyms, including keypad keys which are distinct from
// the navigation keys. Printable aliases use the same table as the CLI.
var vncSpecial = map[string]uint32{
	"return": 0xff0d, "enter": 0xff0d, "escape": 0xff1b, "esc": 0xff1b, "tab": 0xff09, "iso_left_tab": 0xfe20,
	"backspace": 0xff08, "delete": 0xffff, "insert": 0xff63, "home": 0xff50, "end": 0xff57,
	"prior": 0xff55, "page_up": 0xff55, "next": 0xff56, "page_down": 0xff56,
	"left": 0xff51, "up": 0xff52, "right": 0xff53, "down": 0xff54, "caps_lock": 0xffe5, "num_lock": 0xff7f,
	"scroll_lock": 0xff14, "print": 0xff61, "menu": 0xff67, "pause": 0xff13, "break": 0xff6b, "sys_req": 0xff15,
	"kp_enter": 0xff8d, "kp_decimal": 0xffae, "kp_home": 0xff95, "kp_left": 0xff96, "kp_up": 0xff97, "kp_right": 0xff98,
	"kp_down": 0xff99, "kp_prior": 0xff9a, "kp_page_up": 0xff9a, "kp_next": 0xff9b, "kp_page_down": 0xff9b, "kp_end": 0xff9c,
	"kp_begin": 0xff9d, "kp_insert": 0xff9e, "kp_delete": 0xff9f, "kp_equal": 0xffbd, "kp_add": 0xffab, "kp_subtract": 0xffad,
	"kp_multiply": 0xffaa, "kp_divide": 0xffaf,
}

var vncPrintable = func() map[scanKey]uint32 {
	keys := make(map[scanKey]uint32)
	for r, key := range textKeys {
		keys[key] = runeKeysym(r)
	}
	for i, code := range functionScanKeys {
		keys[scanKey{code, false}] = uint32(0xffbe + i)
	}
	return keys
}()

func vncKeysym(name string) (uint32, bool) {
	if r := []rune(name); len(r) == 1 {
		return runeKeysym(r[0]), true
	}
	if r, ok := unicodeKey(name); ok {
		return runeKeysym(r), true
	}
	lower := strings.ToLower(name)
	if sym, ok := vncSpecial[lower]; ok {
		return sym, true
	}
	if code, ok := modifierKeys[lower]; ok {
		return vncModifier[code], true
	}
	if len(lower) == 4 && strings.HasPrefix(lower, "kp_") && lower[3] >= '0' && lower[3] <= '9' {
		return 0xffb0 + uint32(lower[3]-'0'), true
	}
	key, ok := lookupKey(name)
	if !ok {
		return 0, false
	}
	sym, ok := vncPrintable[key]
	return sym, ok
}

func (e *vncEngine) sendKey(name string, held []uint32) error {
	sym, ok := vncKeysym(name)
	if !ok {
		return fmt.Errorf("unknown key %q", name)
	}
	for _, code := range held {
		mod := vncModifier[code]
		if !e.keyEvent(true, mod) {
			return errNotConnected
		}
		defer e.keyEvent(false, mod)
	}
	if !e.keyEvent(true, sym) || !e.keyEvent(false, sym) {
		return errNotConnected
	}
	return nil
}
