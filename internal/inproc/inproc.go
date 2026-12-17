// Package inproc runs the unmodified kubectl command tree in this process
// against a simulated cluster: no network access, no subprocess.
package inproc

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"k8s.io/cli-runtime/pkg/genericclioptions"
	"k8s.io/cli-runtime/pkg/genericiooptions"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
	"k8s.io/component-base/cli"
	"k8s.io/klog/v2"
	kcmd "k8s.io/kubectl/pkg/cmd"
	cmdutil "k8s.io/kubectl/pkg/cmd/util"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/brand"
	"github.com/itdrills/kubedrill/internal/sim"
)

// DefaultServer is the API server address in the generated kubeconfig.
const DefaultServer = "https://127.0.0.1:6443"

// Canceled is the exit code of a command that was cancelled (Ctrl+C).
const Canceled = 130

// Kubectl runs kubectl commands against one simulated cluster.
type Kubectl struct {
	srv *api.Server
	// Server is the address under which the cluster answers.
	Server string

	// exec, attach and cp need a connection that can be upgraded to
	// WebSocket; they use a loopback listener (in-memory in the browser).
	ln      net.Listener
	streams *http.Server
	mu      sync.Mutex
	runs    map[string]*run // by token
}

// New prepares kubectl for a cluster.
func New(srv *api.Server) (*Kubectl, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	k := &Kubectl{srv: srv, Server: DefaultServer, ln: ln, runs: map[string]*run{}}
	k.streams = &http.Server{Handler: http.HandlerFunc(k.serveStream), ReadHeaderTimeout: 10 * time.Second}
	go k.streams.Serve(ln) //nolint:errcheck // ends with Close
	installFatal()
	return k, nil
}

// Close stops the loopback listener.
func (k *Kubectl) Close() error { return k.streams.Close() }

// Kubeconfig returns an admin kubeconfig for the cluster.
func (k *Kubectl) Kubeconfig() ([]byte, error) {
	ca, cert, key, err := k.srv.Cluster.AdminCredentials()
	if err != nil {
		return nil, err
	}
	cfg := clientcmdapi.NewConfig()
	cfg.Clusters[brand.ContextName] = &clientcmdapi.Cluster{Server: k.Server, CertificateAuthorityData: []byte(ca)}
	cfg.AuthInfos["kubernetes-admin"] = &clientcmdapi.AuthInfo{ClientCertificateData: []byte(cert), ClientKeyData: []byte(key)}
	cfg.Contexts[brand.ContextName] = &clientcmdapi.Context{Cluster: brand.ContextName, AuthInfo: "kubernetes-admin"}
	cfg.CurrentContext = brand.ContextName
	return clientcmd.Write(*cfg)
}

// Command is one kubectl invocation.
type Command struct {
	// Args are the arguments after "kubectl".
	Args []string
	// In is standard input; nil means empty.
	In       io.Reader
	Out, Err io.Writer
	// Terminal tells that input and output belong to a terminal emulator:
	// kubectl's notice that the input is no TTY is left out.
	Terminal bool
	// Record is called for every object request of the command.
	Record func(api.Access)
	// Edit opens a file for "kubectl edit" in builds without processes (the
	// browser); elsewhere kubectl starts $EDITOR.
	Edit func(path string) error
}

// run is the state of a running command.
type run struct {
	ctx    context.Context
	user   sim.User
	record func(api.Access)
	edit   func(string) error
	err    io.Writer

	once sync.Once
	code int
	done chan struct{}
}

func (r *run) finish(code int) {
	r.once.Do(func() {
		r.code = code
		close(r.done)
	})
}

// kubectl reports fatal errors through one global hook. The hook finds the
// run of the calling goroutine; goroutines started by kubectl itself (cp)
// belong to the run that started last.
var (
	fatalOnce sync.Once
	activeMu  sync.Mutex
	active    = map[string]*run{} // by goroutine
	latest    []*run
)

func goroutine() string {
	buf := make([]byte, 64)
	buf = buf[:runtime.Stack(buf, false)]
	return string(bytes.SplitN(buf, []byte(" "), 3)[1])
}

func installFatal() {
	fatalOnce.Do(func() {
		klog.LogToStderr(false)
		fs := flag.NewFlagSet("klog", flag.ContinueOnError)
		klog.InitFlags(fs)
		_ = fs.Set("stderrthreshold", "FATAL")
		_ = fs.Set("one_output", "true")
		klog.SetOutput(logWriter{})
		klog.OsExit = func(code int) { fatal("", code) }
		cmdutil.BehaviorOnFatal(fatal)
	})
}

func currentRun() *run {
	activeMu.Lock()
	defer activeMu.Unlock()
	r := active[goroutine()]
	if r == nil && len(latest) > 0 {
		r = latest[len(latest)-1]
	}
	return r
}

func fatal(msg string, code int) {
	if r := currentRun(); r != nil {
		if msg != "" {
			if !strings.HasSuffix(msg, "\n") {
				msg += "\n"
			}
			_, _ = io.WriteString(r.err, msg)
		}
		r.finish(code)
	}
	// Like os.Exit for this goroutine: no code after CheckErr runs.
	runtime.Goexit()
}

// logWriter sends kubectl's log (-v) to the error output of the command and
// drops messages of the simulated server's connection handling and the note
// that client-go logs in race builds.
type logWriter struct{}

func (logWriter) Write(b []byte) (int, error) {
	if r := currentRun(); r != nil && !bytes.Contains(b, []byte(" conn.go:")) && !bytes.Contains(b, []byte(" withrace.go:")) {
		_, _ = r.err.Write(b)
	}
	return len(b), nil
}

// lockedWriter serializes writes and drops them after the command has ended.
type lockedWriter struct {
	mu sync.Mutex
	w  io.Writer
	r  *run
	// drop is a line that is left out.
	drop string
}

func (w *lockedWriter) Write(b []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.r.ctx.Err() != nil {
		return 0, context.Canceled
	}
	if w.drop != "" && string(b) == w.drop {
		return len(b), nil
	}
	return w.w.Write(b)
}

const notTTY = "Unable to use a TTY - input is not a terminal or the right type of file\n"

// streaming lists the commands that need upgraded connections.
var streaming = []string{"exec", "attach", "cp", "debug", "run", "port-forward"}

// Run executes a command and returns its exit code. Cancelling ctx ends the
// command with the code Canceled.
//
// kubectl keeps state in package variables. Commands may therefore overlap
// only in the WebAssembly build, where one thread runs all goroutines.
func (k *Kubectl) Run(ctx context.Context, c Command) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	r := &run{ctx: ctx, record: c.Record, edit: c.Edit, done: make(chan struct{})}
	out := &lockedWriter{w: c.Out, r: r}
	errOut := &lockedWriter{w: c.Err, r: r}
	if c.Terminal {
		errOut.drop = notTTY
	}
	r.err = errOut
	in := c.In
	if in == nil {
		in = strings.NewReader("")
	}
	if slices.ContainsFunc(c.Args, func(a string) bool {
		return a == "-" || a == "-f-" || strings.HasSuffix(a, "=-") || strings.HasSuffix(a, "/dev/stdin")
	}) {
		// "-f -" reads the process' standard input directly.
		restore, err := redirectStdin(in)
		if err != nil {
			_, _ = fmt.Fprintf(errOut, "error: %v\n", err)
			return 1
		}
		defer restore()
	}
	defer captureStderr(errOut)()
	var tok [16]byte
	_, _ = rand.Read(tok[:])
	token := hex.EncodeToString(tok[:])
	k.mu.Lock()
	k.runs[token] = r
	k.mu.Unlock()
	defer func() {
		k.mu.Lock()
		delete(k.runs, token)
		k.mu.Unlock()
	}()
	go func() {
		id := goroutine()
		activeMu.Lock()
		active[id] = r
		latest = append(latest, r)
		activeMu.Unlock()
		defer func() {
			if p := recover(); p != nil {
				_, _ = fmt.Fprintf(errOut, "panic: %v\n", p)
			}
			activeMu.Lock()
			delete(active, id)
			latest = slices.DeleteFunc(latest, func(x *run) bool { return x == r })
			activeMu.Unlock()
			r.finish(1)
		}()
		k.execute(r, token, c.Args, genericiooptions.IOStreams{In: in, Out: out, ErrOut: errOut})
		r.finish(0)
	}()
	select {
	case <-r.done:
		return r.code
	case <-ctx.Done():
		r.finish(Canceled)
		return r.code
	}
}

func redirectStdin(in io.Reader) (func(), error) {
	f, err := os.CreateTemp("", "stdin-*")
	if err != nil {
		return nil, err
	}
	if _, err = io.Copy(f, in); err == nil {
		_, err = f.Seek(0, io.SeekStart)
	}
	old := os.Stdin
	os.Stdin = f
	return func() {
		os.Stdin = old
		_ = f.Close()
		_ = os.Remove(f.Name())
	}, err
}

func (k *Kubectl) execute(r *run, token string, args []string, streams genericiooptions.IOStreams) {
	needStream := false
	flags := genericclioptions.NewConfigFlags(true).WithDeprecatedPasswordFlag().WithWrapConfigFn(func(c *rest.Config) *rest.Config {
		return k.config(r, token, c, needStream)
	})
	cmd := kcmd.NewKubectlCommand(kcmd.KubectlOptions{ConfigFlags: flags, Arguments: append([]string{"kubectl"}, args...), IOStreams: streams})
	cmd.SetArgs(args)
	cmd.SetIn(streams.In)
	cmd.SetOut(streams.Out)
	cmd.SetErr(streams.ErrOut)
	if sub, _, err := cmd.Find(args); err == nil {
		needStream = slices.Contains(streaming, sub.Name())
	}
	replaceDiff(cmd, flags, streams)
	replaceCanI(cmd, flags, streams)
	cmdutil.CheckErr(cli.RunNoErrOutput(cmd))
}

// config turns the client configuration of a kubeconfig into one that talks
// to the simulated cluster in this process.
func (k *Kubectl) config(r *run, token string, c *rest.Config, stream bool) *rest.Config {
	out := &rest.Config{Host: c.Host, APIPath: c.APIPath, ContentConfig: c.ContentConfig, Impersonate: c.Impersonate,
		Timeout: c.Timeout, UserAgent: c.UserAgent, WarningHandler: c.WarningHandler, WarningHandlerWithContext: c.WarningHandlerWithContext, QPS: 1000, Burst: 1000}
	t := &transport{k: k, r: r}
	user, err := k.user(c)
	if err != nil {
		t.reject = true
	}
	r.user = user
	if stream && err == nil && k.serves(c.Host) {
		out.Host = "http://" + k.ln.Addr().String()
		out.BearerToken = token
	}
	out.Transport = t
	return out
}

// serves reports whether an address is that of the simulated cluster.
func (k *Kubectl) serves(host string) bool {
	want, _ := url.Parse(k.Server)
	got, err := url.Parse(host)
	return err == nil && want != nil && (got.Host == want.Host && got.Scheme == want.Scheme || got.Host == k.ln.Addr().String())
}

// user authenticates the credentials of a kubeconfig.
func (k *Kubectl) user(c *rest.Config) (sim.User, error) {
	file := func(data []byte, path string) []byte {
		if len(data) == 0 && path != "" {
			data, _ = os.ReadFile(path) //nolint:gosec // path from the kubeconfig
		}
		return data
	}
	if t := string(file([]byte(c.BearerToken), c.BearerTokenFile)); t != "" {
		return k.srv.Cluster.TokenUser(strings.TrimSpace(t))
	}
	if cert := file(c.CertData, c.CertFile); len(cert) > 0 {
		return k.srv.Cluster.CertificateUser(cert)
	}
	if c.Username != "" {
		return sim.User{}, errors.New("basic authentication is not supported")
	}
	return sim.User{Name: "system:anonymous", Groups: []string{"system:unauthenticated"}}, nil
}

// context adds identity and recorder to the context of a request.
func (r *run) context(ctx context.Context) context.Context {
	ctx = api.WithUser(ctx, r.user)
	if r.record != nil {
		ctx = api.WithRecorder(ctx, r.record)
	}
	return ctx
}

// serveStream handles requests of the loopback listener.
func (k *Kubectl) serveStream(w http.ResponseWriter, req *http.Request) {
	k.mu.Lock()
	r := k.runs[strings.TrimPrefix(req.Header.Get("Authorization"), "Bearer ")]
	k.mu.Unlock()
	if r == nil {
		http.Error(w, "Unauthorized", http.StatusUnauthorized)
		return
	}
	// Hijacked connections end with the command, not with the request.
	k.srv.ServeHTTP(w, req.WithContext(r.context(r.ctx)))
}

// transport answers HTTP requests with the API server. Bodies are streamed,
// so watches work.
type transport struct {
	k      *Kubectl
	r      *run
	reject bool
}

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
func (t *transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if err := t.r.ctx.Err(); err != nil {
		return nil, err
	}
	if !t.k.serves(req.URL.Scheme + "://" + req.URL.Host) {
		return nil, &net.OpError{Op: "dial", Net: "tcp", Addr: address(req.URL.Host), Err: os.NewSyscallError("connect", syscall.ECONNREFUSED)}
	}
	ctx, cancel := context.WithCancel(req.Context())
	stop := context.AfterFunc(t.r.ctx, cancel)
	in := req.WithContext(t.r.context(ctx))
	if t.reject {
		in = req.WithContext(ctx)
		in.Header = req.Header.Clone()
		in.Header.Set("Authorization", "Bearer invalid")
	}
	if in.Body == nil {
		in.Body = http.NoBody
	}
	in.RequestURI = req.URL.RequestURI()
	pr, pw := io.Pipe()
	w := &respWriter{h: http.Header{}, pw: pw, ready: make(chan struct{})}
	go func() {
		defer stop()
		t.k.srv.ServeHTTP(w, in)
		w.WriteHeader(http.StatusOK)
		_ = pw.Close()
	}()
	select {
	case <-w.ready:
	case <-ctx.Done():
		cancel()
		return nil, context.Cause(ctx)
	}
	context.AfterFunc(ctx, func() { _ = pw.CloseWithError(ctx.Err()) })
	return &http.Response{StatusCode: w.code, Status: fmt.Sprintf("%d %s", w.code, http.StatusText(w.code)), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
		Header: w.h.Clone(), Body: body{pr, cancel}, ContentLength: -1, Request: req}, nil
}

type address string

func (address) Network() string  { return "tcp" }
func (a address) String() string { return string(a) }

type body struct {
	*io.PipeReader
	cancel context.CancelFunc
}

func (b body) Close() error { b.cancel(); return b.PipeReader.Close() }
