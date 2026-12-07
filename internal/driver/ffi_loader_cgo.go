//go:build cgo && desktop_ffi && (linux || darwin)

package driver

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdlib.h>

typedef int (*ad_abi_version_fn)(void);
typedef char* (*ad_poll_json_fn)(const char* req_json);
typedef void (*ad_free_string_fn)(char* ptr);

static int assay_call_abi_version(void* fn) {
    return ((ad_abi_version_fn)fn)();
}

static char* assay_call_poll_json(void* fn, const char* req_json) {
    return ((ad_poll_json_fn)fn)(req_json);
}

static void assay_call_free_string(void* fn, char* ptr) {
    if (fn != NULL && ptr != NULL) {
        ((ad_free_string_fn)fn)(ptr);
    }
}
*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"sync"
	"unsafe"
)

type cgoDesktopFFIInvoker struct {
	mu      sync.Mutex
	handle  unsafe.Pointer
	abiFn   unsafe.Pointer
	pollFn  unsafe.Pointer
	freeFn  unsafe.Pointer
	closed  bool
}

func loadDesktopFFIInvoker(libPath string) (DesktopFFIInvoker, error) {
	candidates := []string{}
	if strings.TrimSpace(libPath) != "" {
		candidates = append(candidates, strings.TrimSpace(libPath))
	} else if envPath := strings.TrimSpace(os.Getenv("ASSAY_DESKTOP_FFI_LIB")); envPath != "" {
		candidates = append(candidates, envPath)
	} else {
		candidates = append(candidates, "libagent_desktop_ffi.so", "libagent_desktop_ffi.dylib")
	}

	var handle unsafe.Pointer
	var lastErr string
	for _, cand := range candidates {
		cPath := C.CString(cand)
		h := C.dlopen(cPath, C.RTLD_LAZY|C.RTLD_LOCAL)
		C.free(unsafe.Pointer(cPath))
		if h != nil {
			handle = h
			break
		}
		if e := C.dlerror(); e != nil {
			lastErr = C.GoString(e)
		}
	}
	if handle == nil {
		return nil, fmt.Errorf("dlopen libagent_desktop_ffi failed: %s", lastErr)
	}

	symABI := C.CString("ad_abi_version")
	symPoll := C.CString("ad_poll_json")
	symFree := C.CString("ad_free_string")
	defer C.free(unsafe.Pointer(symABI))
	defer C.free(unsafe.Pointer(symPoll))
	defer C.free(unsafe.Pointer(symFree))

	abiFn := C.dlsym(handle, symABI)
	pollFn := C.dlsym(handle, symPoll)
	freeFn := C.dlsym(handle, symFree)
	if abiFn == nil || pollFn == nil {
		C.dlclose(handle)
		return nil, errors.New("libagent_desktop_ffi missing required symbols ad_abi_version / ad_poll_json")
	}

	return &cgoDesktopFFIInvoker{
		handle: handle,
		abiFn:  abiFn,
		pollFn: pollFn,
		freeFn: freeFn,
	}, nil
}

func (inv *cgoDesktopFFIInvoker) ABIVersion() int {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.closed || inv.abiFn == nil {
		return 0
	}
	return int(C.assay_call_abi_version(inv.abiFn))
}

func (inv *cgoDesktopFFIInvoker) PollJSON(ctx context.Context, reqJSON []byte) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.closed || inv.pollFn == nil {
		return nil, errors.New("libagent_desktop_ffi handle closed")
	}
	cReq := C.CString(string(reqJSON))
	defer C.free(unsafe.Pointer(cReq))

	cOut := C.assay_call_poll_json(inv.pollFn, cReq)
	if cOut == nil {
		return nil, errors.New("ad_poll_json returned NULL")
	}
	out := C.GoBytes(unsafe.Pointer(cOut), C.int(len(C.GoString(cOut))))
	C.assay_call_free_string(inv.freeFn, cOut)
	return out, nil
}

func (inv *cgoDesktopFFIInvoker) Close() error {
	inv.mu.Lock()
	defer inv.mu.Unlock()
	if inv.closed {
		return nil
	}
	inv.closed = true
	if inv.handle != nil {
		C.dlclose(inv.handle)
		inv.handle = nil
	}
	return nil
}
