//go:build !cgo || nofreerdp

package main

import "errors"

const freerdpBuiltIn = false

func openRDP(rdpOptions) (desktopEngine, error) {
	return nil, errors.New("this wincontrol was built without FreeRDP (cgo disabled or build tag nofreerdp)")
}
