package sim

import (
	"bufio"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// Streams are the standard streams of an exec or attach session. Stdin is nil
// without -i.
type Streams struct {
	In       io.Reader
	Out, Err io.Writer
	TTY      bool
}

// blocking runs fn without holding the cluster lock: waiting for input or for
// a slow client must not stop the cluster.
func (p *process) blocking(fn func()) {
	if p.main {
		fn()
		return
	}
	p.c.mu.Unlock()
	defer p.c.mu.Lock()
	fn()
	p.v.now = p.c.Clock.Now()
}

type unlockedReader struct {
	p *process
	r io.Reader
}

func (r *unlockedReader) Read(b []byte) (n int, err error) {
	r.p.blocking(func() { n, err = r.r.Read(b) })
	return n, err
}

type unlockedWriter struct {
	p *process
	w io.Writer
}

func (w *unlockedWriter) Write(b []byte) (n int, err error) {
	w.p.blocking(func() { n, err = w.w.Write(b) })
	return n, err
}

// ttyWriter translates newlines like a terminal in the container does.
type ttyWriter struct{ w io.Writer }

func (w ttyWriter) Write(b []byte) (int, error) {
	_, err := io.WriteString(w.w, strings.ReplaceAll(strings.ReplaceAll(string(b), "\r\n", "\n"), "\n", "\r\n"))
	return len(b), err
}

func (p *process) streams(s Streams) stdio {
	in := io.Reader(strings.NewReader(""))
	if s.In != nil {
		in = s.In
	}
	out, errw := s.Out, s.Err
	if s.TTY {
		out = ttyWriter{out}
		errw = out
	}
	return stdio{in: bufio.NewReader(&unlockedReader{p, in}), out: &unlockedWriter{p, out}, err: &unlockedWriter{p, errw}}
}

// findContainer returns spec and runtime state of a container of any type.
func (c *Cluster) findContainer(pod *corev1.Pod, name string) (*corev1.Container, *podRT, *ctrRT) {
	var spec *corev1.Container
	for i := range pod.Spec.Containers {
		if pod.Spec.Containers[i].Name == name {
			spec = &pod.Spec.Containers[i]
		}
	}
	for i := range pod.Spec.InitContainers {
		if pod.Spec.InitContainers[i].Name == name {
			spec = &pod.Spec.InitContainers[i]
		}
	}
	for i := range pod.Spec.EphemeralContainers {
		if pod.Spec.EphemeralContainers[i].Name == name {
			e := corev1.Container(pod.Spec.EphemeralContainers[i].EphemeralContainerCommon)
			spec = &e
		}
	}
	rt := c.st.Pods[string(pod.UID)]
	if spec == nil || rt == nil {
		return spec, rt, nil
	}
	for _, ct := range rt.Containers {
		if ct.Name == name {
			return spec, rt, ct
		}
	}
	return spec, rt, nil
}

// defaultContainerName picks the container like the API server: the only one
// or an error naming the choices.
func defaultContainerName(pod *corev1.Pod, container string) (string, error) {
	if container != "" {
		return container, nil
	}
	if len(pod.Spec.Containers) == 1 {
		return pod.Spec.Containers[0].Name, nil
	}
	names := func(list []corev1.Container) string {
		var out []string
		for _, ct := range list {
			out = append(out, ct.Name)
		}
		return strings.Join(out, " ")
	}
	msg := fmt.Sprintf("a container name must be specified for pod %s, choose one of: [%s]", pod.Name, names(pod.Spec.Containers))
	if len(pod.Spec.InitContainers) > 0 {
		msg += fmt.Sprintf(" or one of the init containers: [%s]", names(pod.Spec.InitContainers))
	}
	return "", apierrors.NewBadRequest(msg)
}

// CheckStream validates an exec or attach request before the connection is
// upgraded. It returns the container name.
func (c *Cluster) CheckStream(ns, podName, container string) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrPods, ns, podName)
	if err != nil {
		return "", err
	}
	pod := o.(*corev1.Pod)
	if container, err = defaultContainerName(pod, container); err != nil {
		return "", err
	}
	spec, _, ct := c.findContainer(pod, container)
	if spec == nil {
		return "", apierrors.NewBadRequest(fmt.Sprintf("container %s is not valid for pod %s", container, pod.Name))
	}
	if pod.Spec.NodeName == "" {
		return "", apierrors.NewBadRequest(fmt.Sprintf("pod %s does not have a host assigned", pod.Name))
	}
	if ct == nil || ct.Phase != cRunning {
		return "", apierrors.NewInternalError(fmt.Errorf("unable to upgrade connection: container not found (%q)", container))
	}
	return container, nil
}

// Exec runs a command in a container and returns its exit code. The error is
// set if the command could not be started.
func (c *Cluster) Exec(ns, podName, container string, argv []string, s Streams) (int, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	defer c.reconcile()
	o, err := c.Store.Get(gvrPods, ns, podName)
	if err != nil {
		return 0, err
	}
	pod := o.(*corev1.Pod)
	spec, rt, ct := c.findContainer(pod, container)
	if ct == nil || ct.Phase != cRunning || len(argv) == 0 {
		return 0, fmt.Errorf("container not found (%q)", container)
	}
	env, _ := c.resolveEnv(pod, spec)
	p := c.newProcess(pod, rt, ct, spec, env, s.TTY)
	if !p.canExec(argv[0]) {
		return 0, fmt.Errorf("Internal error occurred: error executing command in container: failed to exec in container: failed to start exec %q: OCI runtime exec failed: exec failed: unable to start container process: %s: unknown", c.hex(64), execError(p, argv[0])) //nolint:staticcheck // original text
	}
	return p.call(p.program(argv), p.streams(s)), nil
}

// program strips the path of a known program, as execve accepts full paths.
func (p *process) program(argv []string) []string {
	base := argv[0][strings.LastIndex(argv[0], "/")+1:]
	if _, ok := commands[base]; ok && hasTool(profileOf(p.spec.Image), base) {
		return append([]string{base}, argv[1:]...)
	}
	return argv
}

// Attach connects to the main process of a container. A process that waits
// for input runs now; otherwise the output since the start is streamed until
// the container ends.
func (c *Cluster) Attach(ns, podName, container string, s Streams, done <-chan struct{}) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrPods, ns, podName)
	if err != nil {
		return err
	}
	pod := o.(*corev1.Pod)
	uid := pod.UID
	spec, rt, ct := c.findContainer(pod, container)
	if ct == nil {
		return fmt.Errorf("container not found (%q)", container)
	}
	if ct.Phase == cRunning && ct.Plan.NeedStdin && s.In != nil {
		env, _ := c.resolveEnv(pod, spec)
		p := c.newProcess(pod, rt, ct, spec, env, spec.TTY)
		prof := profileOf(ct.Image)
		argv := slices.Clone(spec.Command)
		if len(argv) == 0 {
			if argv = slices.Clone(prof.Entry); len(spec.Args) == 0 {
				argv = append(argv, prof.Cmd...)
			}
		}
		argv = append(argv, spec.Args...)
		std := p.streams(Streams{In: s.In, Out: s.Out, Err: s.Err, TTY: spec.TTY})
		w := &lineWriter{p: p, out: &ct.Lines}
		std.out, std.err = io.MultiWriter(std.out, w), io.MultiWriter(std.err, w)
		ct.Plan.NeedStdin = false
		code := p.call(p.program(argv), std)
		w.flush()
		if ct.Phase == cRunning {
			now := c.Clock.Now()
			if o, err := c.Store.Get(gvrPods, ns, podName); err == nil && o.(*corev1.Pod).UID == uid {
				c.terminate(o.(*corev1.Pod), ct, int32(code), "", now)
				c.reconcile()
			}
		}
		return nil
	}
	sent := 0
	id := ct.ContainerID
	out := s.Out
	if s.TTY {
		out = ttyWriter{out}
	}
	for {
		now := c.Clock.Now()
		var text strings.Builder
		for ; sent < len(ct.Lines) && !ct.Lines[sent].At.After(now); sent++ {
			text.WriteString(ct.Lines[sent].Text + "\n")
		}
		over := ct.Phase != cRunning || ct.ContainerID != id || c.st.Pods[string(uid)] != rt
		c.mu.Unlock()
		if text.Len() > 0 {
			_, err = io.WriteString(out, text.String())
		}
		stop := over || err != nil
		if !stop {
			select {
			case <-done:
				stop = true
			case <-time.After(50 * time.Millisecond):
			}
		}
		c.mu.Lock()
		if stop {
			return err
		}
	}
}
