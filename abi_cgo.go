//go:build cgo

package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct { void* ptr; size_t len; } cliproxy_buffer;
typedef int (*cliproxy_host_call_fn)(void*, const char*, const uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_host_free_fn)(void*, size_t);
typedef struct {
    uint32_t abi_version;
    void* host_ctx;
    cliproxy_host_call_fn call;
    cliproxy_host_free_fn free_buffer;
} cliproxy_host_api;
typedef int (*cliproxy_plugin_call_fn)(char*, uint8_t*, size_t, cliproxy_buffer*);
typedef void (*cliproxy_plugin_free_fn)(void*, size_t);
typedef void (*cliproxy_plugin_shutdown_fn)(void);
typedef struct {
    uint32_t abi_version;
    cliproxy_plugin_call_fn call;
    cliproxy_plugin_free_fn free_buffer;
    cliproxy_plugin_shutdown_fn shutdown;
} cliproxy_plugin_api;
static int mini_host_call(cliproxy_host_api* api, const char* method, const uint8_t* in, size_t len, cliproxy_buffer* out) {
    return api->call(api->host_ctx, method, in, len, out);
}
static void mini_host_free(cliproxy_host_api* api, void* ptr, size_t len) {
    api->free_buffer(ptr, len);
}
extern int miniPluginCall(char*, uint8_t*, size_t, cliproxy_buffer*);
extern void miniPluginFree(void*, size_t);
extern void miniPluginShutdown(void);
*/
import "C"

import "unsafe"

// This file is the only cgo boundary: the native CPA ABI and raw host calls.
// Everything else builds and tests with CGO_ENABLED=0 (see abi_nocgo.go).

var host *C.cliproxy_host_api

//export cliproxy_plugin_init
func cliproxy_plugin_init(h *C.cliproxy_host_api, p *C.cliproxy_plugin_api) C.int {
	if p == nil {
		return 1
	}
	host = h
	p.abi_version = 1
	p.call = C.cliproxy_plugin_call_fn(C.miniPluginCall)
	p.free_buffer = C.cliproxy_plugin_free_fn(C.miniPluginFree)
	p.shutdown = C.cliproxy_plugin_shutdown_fn(C.miniPluginShutdown)
	return 0
}

//export miniPluginCall
func miniPluginCall(method *C.char, req *C.uint8_t, n C.size_t, resp *C.cliproxy_buffer) (rc C.int) {
	defer func() {
		if v := recover(); v != nil {
			writeBuffer(resp, errorEnvelope("internal_error", "plugin request failed"))
			rc = 0
		}
	}()
	if resp != nil {
		resp.ptr, resp.len = nil, 0
	}
	if method == nil || resp == nil {
		return 1
	}
	var raw []byte
	if req != nil && n > 0 {
		raw = C.GoBytes(unsafe.Pointer(req), C.int(n))
	}
	writeBuffer(resp, dispatch(C.GoString(method), raw))
	return 0
}

//export miniPluginFree
func miniPluginFree(p unsafe.Pointer, _ C.size_t) {
	if p != nil {
		C.free(p)
	}
}

//export miniPluginShutdown
func miniPluginShutdown() { tracker.shutdown() }

func writeBuffer(b *C.cliproxy_buffer, body []byte) {
	if b == nil {
		return
	}
	b.ptr, b.len = nil, 0
	if len(body) > 0 {
		b.ptr = C.CBytes(body)
		b.len = C.size_t(len(body))
	}
}

// hostCall sends one raw request to the host. ok=false means no host callbacks
// are available; code is the host's return code and raw its response body.
func hostCall(name string, data []byte) (raw []byte, code int, ok bool) {
	if host == nil || host.call == nil {
		return nil, 0, false
	}
	method := C.CString(name)
	defer C.free(unsafe.Pointer(method))
	input := C.CBytes(data)
	defer C.free(input)
	var out C.cliproxy_buffer
	rc := C.mini_host_call(host, method, (*C.uint8_t)(input), C.size_t(len(data)), &out)
	if out.ptr != nil {
		if out.len > 0 {
			raw = C.GoBytes(out.ptr, C.int(out.len))
		}
		if host.free_buffer != nil {
			C.mini_host_free(host, out.ptr, out.len)
		}
	}
	return raw, int(rc), true
}
