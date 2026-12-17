//go:build js

package inproc

import (
	"errors"
	"io"
	"sync"
	"syscall/js"

	"k8s.io/kubectl/pkg/cmd/util/editor"
)

func init() {
	// The hook exists only in the patched kubectl (see wasm/patches).
	editor.LaunchHook = func(path string) error {
		r := currentRun()
		if r == nil || r.edit == nil {
			return errors.New("no editor available")
		}
		return r.edit(path)
	}
}

var (
	// The page removes the global variable after the start.
	pageFS     = js.Global().Get("fs")
	stderrMu   sync.Mutex
	stderrOuts []io.Writer
	stderrHook js.Func
)

// captureStderr sends what kubectl writes directly to file descriptor 2 to w.
// The file system of the page passes such writes to the hook onStderr.
func captureStderr(w io.Writer) func() {
	stderrMu.Lock()
	defer stderrMu.Unlock()
	if stderrHook.IsUndefined() {
		stderrHook = js.FuncOf(func(_ js.Value, a []js.Value) any {
			b := make([]byte, a[0].Length())
			js.CopyBytesToGo(b, a[0])
			stderrMu.Lock()
			var out io.Writer
			if n := len(stderrOuts); n > 0 {
				out = stderrOuts[n-1]
			}
			stderrMu.Unlock()
			if out != nil {
				_, _ = out.Write(b)
			}
			return nil
		})
		pageFS.Set("onStderr", stderrHook)
	}
	stderrOuts = append(stderrOuts, w)
	return func() {
		stderrMu.Lock()
		defer stderrMu.Unlock()
		for i, x := range stderrOuts {
			if x == w {
				stderrOuts = append(stderrOuts[:i:i], stderrOuts[i+1:]...)
				break
			}
		}
	}
}
