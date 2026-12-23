package main

/*
#include <stdint.h>
#include <stdlib.h>

typedef struct { void *ptr; size_t len; } buffer;

typedef struct {
	uint32_t abi_version;
	void *context;
	int (*call)(void *, const char *, const uint8_t *, size_t, buffer *);
	void (*free_buffer)(void *, size_t);
} host_api;

typedef struct {
	uint32_t abi_version;
	int (*call)(char *, uint8_t *, size_t, buffer *);
	void (*free_buffer)(void *, size_t);
	void (*shutdown)(void);
} plugin_api;

extern int pluginCall(char *, uint8_t *, size_t, buffer *);
extern void pluginFree(void *, size_t);
extern void pluginShutdown(void);

static int host_call(const host_api *host, const char *method, const uint8_t *request, size_t len, buffer *reply) {
	return host->call(host->context, method, request, len, reply);
}

static void host_free(const host_api *host, buffer reply) {
	if (reply.ptr != NULL) host->free_buffer(reply.ptr, reply.len);
}
*/
import "C"

import (
	"encoding/json"
	"errors"
	"fmt"
	"unsafe"
)

var (
	host   *C.host_api // CLIProxyAPI never frees this, so a call made after unloading fails cleanly
	plugin = saver{host: callHost}
)

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(api *C.host_api, out *C.plugin_api) C.int {
	if api == nil || out == nil {
		return 1
	}
	host = api
	out.abi_version = 1
	out.call = (*[0]byte)(C.pluginCall)
	out.free_buffer = (*[0]byte)(C.pluginFree)
	out.shutdown = (*[0]byte)(C.pluginShutdown)
	return 0
}

//export pluginCall
func pluginCall(method *C.char, request *C.uint8_t, length C.size_t, reply *C.buffer) C.int {
	raw := plugin.handle(C.GoString(method), C.GoBytes(unsafe.Pointer(request), C.int(length)))
	reply.ptr, reply.len = C.CBytes(raw), C.size_t(len(raw))
	return 0
}

//export pluginFree
func pluginFree(ptr unsafe.Pointer, _ C.size_t) { C.free(ptr) }

//export pluginShutdown
func pluginShutdown() { plugin.stop() }

// callHost invokes one CLIProxyAPI callback.
func callHost(method string, request, result any) error {
	raw, err := json.Marshal(request)
	if err != nil {
		return err
	}
	name := C.CString(method)
	defer C.free(unsafe.Pointer(name))
	var reply C.buffer
	status := C.host_call(host, name, (*C.uint8_t)(unsafe.SliceData(raw)), C.size_t(len(raw)), &reply)
	answer := C.GoBytes(reply.ptr, C.int(reply.len))
	C.host_free(host, reply)
	if status != 0 {
		return fmt.Errorf("%s is unavailable", method)
	}

	var envelope struct {
		OK     bool            `json:"ok"`
		Result json.RawMessage `json:"result"`
		Error  struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(answer, &envelope); err != nil {
		return err
	}
	if !envelope.OK {
		return errors.New(envelope.Error.Message)
	}
	if result == nil {
		return nil
	}
	return json.Unmarshal(envelope.Result, result)
}
