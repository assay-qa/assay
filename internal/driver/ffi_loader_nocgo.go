//go:build !cgo || !desktop_ffi || windows

package driver

import "errors"

func loadDesktopFFIInvoker(_ string) (DesktopFFIInvoker, error) {
	return nil, errors.New("libagent_desktop_ffi requires cgo build with -tags desktop_ffi on linux/darwin; falling back to agent-desktop CLI")
}
