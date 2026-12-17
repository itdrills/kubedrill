// Package inproc runs the unmodified kubectl command tree in this process
// against a simulated cluster: no network, no subprocess, no kubeconfig file.
package inproc

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"

	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/client-go/rest"
	kcmd "k8s.io/kubectl/pkg/cmd"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"
)

// Transport answers HTTP requests with a handler. Bodies are streamed, so watches work.
type Transport struct{ Handler http.Handler }

type respWriter struct {
	h     http.Header
	code  int
	pw    *io.PipeWriter
	ready chan struct{}
	once  sync.Once
}

func (w *respWriter) Header() http.Header { return w.h }
func (w *respWriter) WriteHeader(c int)   { w.once.Do(func() { w.code = c; close(w.ready) }) }
func (w *respWriter) Write(b []byte) (int, error) {
	w.WriteHeader(http.StatusOK)
	return w.pw.Write(b)
}
func (w *respWriter) Flush() { w.WriteHeader(http.StatusOK) }

// RoundTrip implements http.RoundTripper.
func (t Transport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body == nil {
		r.Body = http.NoBody
	}
	ctx, cancel := context.WithCancel(r.Context())
	pr, pw := io.Pipe()
	w := &respWriter{h: http.Header{}, pw: pw, ready: make(chan struct{})}
	go func() {
		t.Handler.ServeHTTP(w, r.WithContext(ctx))
		w.WriteHeader(http.StatusOK)
		_ = pw.Close()
	}()
	select {
	case <-w.ready:
	case <-r.Context().Done():
		cancel()
		return nil, r.Context().Err()
	}
	return &http.Response{StatusCode: w.code, Status: http.StatusText(w.code), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.h.Clone(), Body: body{pr, cancel}, ContentLength: -1, Request: r}, nil
}

type body struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b body) Close() error { b.cancel(); return b.PipeReader.Close() }

type exit struct{ code int }

// Run executes one kubectl command line and returns its exit code.
func Run(h http.Handler, args []string, in io.Reader, out, errOut io.Writer) (code int) {
	cmdutil.BehaviorOnFatal(func(msg string, c int) {
		if msg != "" {
			if !strings.HasSuffix(msg, "\n") {
				msg += "\n"
			}
			_, _ = io.WriteString(errOut, msg)
		}
		panic(exit{c})
	})
	defer func() {
		if r := recover(); r != nil {
			e, ok := r.(exit)
			if !ok {
				_, _ = fmt.Fprintf(errOut, "error: %v\n", r)
				e.code = 1
			}
			code = e.code
		}
	}()
	flags := genericclioptions.NewConfigFlags(true).WithDeprecatedPasswordFlag().WithWrapConfigFn(func(c *rest.Config) *rest.Config {
		return &rest.Config{Host: "http://cluster", Transport: Transport{h}, QPS: 1000, Burst: 1000}
	})
	cmd := kcmd.NewKubectlCommand(kcmd.KubectlOptions{
		ConfigFlags: flags,
		Arguments:   append([]string{"kubectl"}, args...),
		IOStreams:   genericiooptions.IOStreams{In: in, Out: out, ErrOut: errOut},
	})
	cmd.SetArgs(args)
	cmd.SetOut(out)
	cmd.SetErr(errOut)
	cmd.SilenceUsage = true
	if err := cmd.Execute(); err != nil {
		return 1
	}
	return 0
}
