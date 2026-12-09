package main

/*
#include <stdint.h>
#include <stdlib.h>
typedef struct {
  void *ptr;
  size_t len;
} buffer;
typedef struct {
  uint32_t version;
  void *ctx;
  int (*call)(void *, const char *, const uint8_t *, size_t, buffer *);
  void (*release)(void *, size_t);
} host_api;
typedef struct {
  uint32_t version;
  int (*call)(char *, uint8_t *, size_t, buffer *);
  void (*release)(void *, size_t);
  void (*shutdown)(void);
} plugin_api;
extern int dispatch(char *, uint8_t *, size_t, buffer *);
extern void release(void *, size_t);
extern void shutdownPlugin(void);
static void setup(plugin_api *p) {
  p->version = 1;
  p->call = dispatch;
  p->release = release;
  p->shutdown = shutdownPlugin;
}
static int invoke(host_api *h, char *m, uint8_t *b, size_t n, buffer *r) {
  return h->call(h->ctx, m, b, n, r);
}
static void freeHost(host_api *h, buffer r) {
  if (r.ptr)
    h->release(r.ptr, r.len);
}
*/
import "C"
import (
	"encoding/json"
	"fmt"
	"unsafe"
)

var app = newRouter()
var hostAPI *C.host_api

func main() {}

//export cliproxy_plugin_init
func cliproxy_plugin_init(host *C.host_api, plugin *C.plugin_api) C.int {
	if host == nil || plugin == nil || host.version != 1 {
		return 1
	}
	hostAPI = host
	C.setup(plugin)
	return 0
}

//export dispatch
func dispatch(method *C.char, data *C.uint8_t, size C.size_t, out *C.buffer) C.int {
	if method == nil || out == nil {
		return 1
	}
	result, err := app.handle(C.GoString(method), C.GoBytes(unsafe.Pointer(data), C.int(size)))
	reply := map[string]any{"ok": err == nil}
	if err != nil {
		reply["error"] = map[string]string{"code": "weekly_quota_error", "message": err.Error()}
	} else {
		reply["result"] = result
	}
	raw, err := json.Marshal(reply)
	if err != nil {
		return 1
	}
	out.ptr = C.CBytes(raw)
	out.len = C.size_t(len(raw))
	return 0
}

//export release
func release(p unsafe.Pointer, _ C.size_t) { C.free(p) }

//export shutdownPlugin
func shutdownPlugin() { app.stop() }

func hostCall(method string, input any, output any) error {
	data, err := json.Marshal(input)
	if err != nil {
		return err
	}
	m := C.CString(method)
	defer C.free(unsafe.Pointer(m))
	p := C.CBytes(data)
	defer C.free(p)
	var out C.buffer
	code := C.invoke(hostAPI, m, (*C.uint8_t)(p), C.size_t(len(data)), &out)
	defer C.freeHost(hostAPI, out)
	var env struct {
		OK     bool
		Result json.RawMessage
	}
	if code != 0 || out.ptr == nil || json.Unmarshal(C.GoBytes(out.ptr, C.int(out.len)), &env) != nil || !env.OK {
		return fmt.Errorf("%s unavailable", method)
	}
	return json.Unmarshal(env.Result, output)
}
