//go:build js && wasm

package main

import (
	"bytes"
	"strings"
	"syscall/js"
	"time"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/inproc"
	"github.com/itdrills/kubedrill/internal/sim"
)

func main() {
	c := sim.New(sim.Options{Clock: sim.NewRealClock(5)})
	srv := &api.Server{Cluster: c}
	js.Global().Set("kubedrillRun", js.FuncOf(func(_ js.Value, a []js.Value) any {
		args := make([]string, a[0].Length())
		for i := range args {
			args[i] = a[0].Index(i).String()
		}
		cb := a[1]
		go func() {
			var o, e bytes.Buffer
			code := inproc.Run(srv, args, strings.NewReader(""), &o, &e)
			cb.Invoke(code, o.String(), e.String())
		}()
		return nil
	}))
	js.Global().Call("kubedrillReady")
	for {
		time.Sleep(200 * time.Millisecond)
		c.Tick()
	}
}
