//go:build !js

package inproc

import (
	"io"
	"os"
)

// captureStderr sends what kubectl writes directly to the process' standard
// error (such as "Defaulted container ...") to w.
func captureStderr(w io.Writer) func() {
	pr, pw, err := os.Pipe()
	if err != nil {
		return func() {}
	}
	old := os.Stderr
	os.Stderr = pw
	done := make(chan struct{})
	go func() {
		_, _ = io.Copy(w, pr)
		close(done)
	}()
	return func() {
		os.Stderr = old
		_ = pw.Close()
		<-done
		_ = pr.Close()
	}
}
