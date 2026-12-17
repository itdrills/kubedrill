//go:build js && wasm

// Command kubedrill-wasm is KubeDrill for JavaScript: a simulated cluster and
// the real kubectl in one WebAssembly module. web/kubedrill.mjs is its public
// interface; the object passed to the global kubedrillReady is internal.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"strings"
	"syscall/js"
	"time"

	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/kubectl/pkg/describe"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/inproc"
	"github.com/itdrills/kubedrill/internal/sim"
)

type app struct {
	cluster *sim.Cluster
	kubectl *inproc.Kubectl
}

func main() {
	opts := js.Global().Get("kubedrillOptions")
	speed := 5.0
	if v := opts.Get("speed"); v.Type() == js.TypeNumber {
		speed = v.Float()
	}
	a := &app{cluster: sim.New(sim.Options{Clock: sim.NewRealClock(speed), Seed: stringOr(opts.Get("random"), "kubedrill")})}
	k, err := inproc.New(&api.Server{Cluster: a.cluster})
	if err != nil {
		panic(err)
	}
	a.kubectl = k
	describe.Now = a.cluster.Clock.Now // only in the patched kubectl (see wasm/patches)
	js.Global().Call("kubedrillReady", map[string]any{
		"run":      js.FuncOf(a.run),
		"seed":     promise(a.seed),
		"snapshot": promise(a.snapshot),
		"restore":  promise(a.restore),
		"state":    promise(a.state),
		"advance":  promise(a.advance),
	})
	for {
		// Simulated time has a resolution of one second.
		time.Sleep(time.Duration(max(50, min(500, 1000/speed))) * time.Millisecond)
		a.cluster.Tick()
	}
}

func stringOr(v js.Value, def string) string {
	if v.Type() == js.TypeString {
		return v.String()
	}
	return def
}

// promise exports fn as an asynchronous function. Arguments and results are
// strings, most of them JSON.
func promise(fn func(args []string) (string, error)) js.Func {
	return js.FuncOf(func(_ js.Value, in []js.Value) any {
		args := make([]string, len(in))
		for i, v := range in {
			args[i] = stringOr(v, "")
		}
		var executor js.Func
		executor = js.FuncOf(func(_ js.Value, p []js.Value) any {
			go func() {
				defer executor.Release()
				out, err := fn(args)
				if err != nil {
					p[1].Invoke(js.Global().Get("Error").New(err.Error()))
					return
				}
				p[0].Invoke(out)
			}()
			return nil
		})
		return js.Global().Get("Promise").New(executor)
	})
}

type writer struct{ fn js.Value }

func (w writer) Write(b []byte) (int, error) {
	a := js.Global().Get("Uint8Array").New(len(b))
	js.CopyBytesToJS(a, b)
	w.fn.Invoke(a)
	return len(b), nil
}

// run(args, stdin, callbacks) starts a command and returns a function that
// cancels it.
func (a *app) run(_ js.Value, in []js.Value) any {
	args := make([]string, in[0].Length())
	for i := range args {
		args[i] = in[0].Index(i).String()
	}
	cb := in[2]
	ctx, cancel := context.WithCancel(context.Background())
	stop := js.FuncOf(func(js.Value, []js.Value) any { cancel(); return nil })
	go func() {
		code := a.kubectl.Run(ctx, inproc.Command{
			Args: args, In: strings.NewReader(in[1].String()), Out: writer{cb.Get("stdout")}, Err: writer{cb.Get("stderr")}, Terminal: true,
			Record: func(acc api.Access) {
				b, _ := json.Marshal(acc)
				cb.Call("access", string(b))
			},
			Edit: func(path string) error { return await(ctx, cb.Call("edit", path)) },
		})
		cancel()
		cb.Call("done", code)
	}()
	return stop
}

// await waits for a promise.
func await(ctx context.Context, p js.Value) error {
	done := make(chan error, 1)
	ok := js.FuncOf(func(js.Value, []js.Value) any { done <- nil; return nil })
	bad := js.FuncOf(func(_ js.Value, e []js.Value) any { done <- errors.New(e[0].Call("toString").String()); return nil })
	p.Call("then", ok, bad)
	select {
	case err := <-done:
		ok.Release()
		bad.Release()
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

type seedOptions struct {
	ClusterAge string         `json:"clusterAge"`
	DefaultAge string         `json:"defaultAge"`
	Nodes      []sim.NodeSpec `json:"nodes"`
	Bare       bool           `json:"bare"`
}

func (a *app) seed(args []string) (string, error) {
	var in seedOptions
	dec := json.NewDecoder(strings.NewReader(args[1]))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&in); err != nil {
		return "", fmt.Errorf("seed options: %w", err)
	}
	o := sim.SeedOptions{Nodes: in.Nodes, Bare: in.Bare}
	for _, n := range in.Nodes {
		if n.Name == "" || n.CPU == "" || n.Memory == "" || n.IP == "" {
			return "", errors.New("seed options: a node needs name, cpu, memory and ip")
		}
	}
	var err error
	if in.ClusterAge != "" {
		if o.ClusterAge, err = sim.ParseAge(in.ClusterAge); err != nil {
			return "", err
		}
	}
	if in.DefaultAge != "" {
		if o.DefaultAge, err = sim.ParseAge(in.DefaultAge); err != nil {
			return "", err
		}
	}
	if err := a.cluster.Seed([]byte(args[0]), o); err != nil {
		return "", err
	}
	cfg, err := a.kubectl.Kubeconfig()
	return string(cfg), err
}

type snapshot struct {
	Time    time.Time     `json:"time"`
	Cluster *sim.Snapshot `json:"cluster"`
}

func (a *app) snapshot([]string) (string, error) {
	s, err := a.cluster.Snapshot()
	if err != nil {
		return "", err
	}
	b, err := json.Marshal(snapshot{Time: a.cluster.Clock.Now(), Cluster: s})
	return string(b), err
}

func (a *app) restore(args []string) (string, error) {
	var s snapshot
	if err := json.Unmarshal([]byte(args[0]), &s); err != nil {
		return "", fmt.Errorf("snapshot: %w", err)
	}
	if s.Time.IsZero() || s.Cluster == nil {
		return "", errors.New("snapshot: not a KubeDrill snapshot")
	}
	a.cluster.SetTime(s.Time)
	return "", a.cluster.Restore(s.Cluster)
}

// state returns the canonical state of the cluster and of the kubeconfig.
func (a *app) state(args []string) (string, error) {
	out := struct {
		sim.Canonical
		Kubeconfig map[string]any `json:"kubeconfig"`
	}{Canonical: a.cluster.Canonical(args[0] == "all"), Kubeconfig: map[string]any{}}
	if cfg, err := clientcmd.LoadFromFile(os.Getenv("KUBECONFIG")); err == nil {
		contexts := map[string]any{}
		for n, c := range cfg.Contexts {
			contexts[n] = map[string]string{"cluster": c.Cluster, "user": c.AuthInfo, "namespace": c.Namespace}
		}
		clusters := map[string]string{}
		for n, c := range cfg.Clusters {
			clusters[n] = c.Server
		}
		users := map[string]bool{}
		for u := range maps.Keys(cfg.AuthInfos) {
			users[u] = true
		}
		out.Kubeconfig = map[string]any{"currentContext": cfg.CurrentContext, "contexts": contexts, "clusters": clusters, "users": users}
	}
	b, err := json.Marshal(out)
	return string(b), err
}

func (a *app) advance(args []string) (string, error) {
	d, err := sim.ParseAge(args[0])
	if err != nil {
		return "", err
	}
	a.cluster.Advance(d)
	return "", nil
}
