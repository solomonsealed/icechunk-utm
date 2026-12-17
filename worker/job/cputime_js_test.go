//go:build js

package job

import (
	"syscall/js"
	"time"
)

// processCPU reports Node's process CPU time, including the Wasm runtime and
// its JavaScript host.
func processCPU() (time.Duration, bool) {
	p := js.Global().Get("process")
	if p.Type() != js.TypeObject || p.Get("cpuUsage").Type() != js.TypeFunction {
		return 0, false
	}
	u := p.Call("cpuUsage")
	return time.Duration(u.Get("user").Float()+u.Get("system").Float()) * time.Microsecond, true
}
