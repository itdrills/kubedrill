package sim

import (
	"fmt"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
)

// LogLine is one line of container output.
type LogLine = logLine

// Logs returns the output of a container as plain lines.
func (c *Cluster) Logs(ns, podName, container string, previous bool) ([]string, error) {
	l, _, err := c.LogLines(ns, podName, container, previous)
	var out []string
	for _, x := range l {
		out = append(out, x.Text)
	}
	return out, err
}

// LogLines returns the output of a container up to now and whether more may
// follow. Errors mirror the messages of API server and kubelet so learners see
// what a real cluster would print.
func (c *Cluster) LogLines(ns, podName, container string, previous bool) ([]LogLine, bool, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	o, err := c.Store.Get(gvrPods, ns, podName)
	if err != nil {
		return nil, false, err
	}
	pod := o.(*corev1.Pod)
	if container, err = defaultContainerName(pod, container); err != nil {
		return nil, false, err
	}
	spec, rt, ct := c.findContainer(pod, container)
	if spec == nil {
		return nil, false, apierrors.NewBadRequest(fmt.Sprintf("container %s is not valid for pod %s", container, pod.Name))
	}
	if previous {
		if ct == nil || ct.Term == nil || ct.Restarts == 0 && ct.Phase == cDone {
			return nil, false, apierrors.NewBadRequest(fmt.Sprintf("previous terminated container %q in pod %q not found", container, pod.Name))
		}
		return ct.PrevLines, false, nil
	}
	if ct == nil || ct.Phase == cNew || ct.Phase == cPulling || ct.Phase == cPullFailed || ct.Phase == cPullBackOff || (ct.Phase == cCreating && ct.Term == nil) {
		reason := "ContainerCreating"
		if len(pod.Spec.InitContainers) > 0 && rt != nil && !rt.Initialized {
			reason = "PodInitializing"
		}
		if ct != nil {
			switch ct.Phase {
			case cPullFailed, cPullBackOff:
				reason = "trying and failing to pull image"
			case cCreating:
				if ct.ConfigError != "" {
					reason = "CreateContainerConfigError"
				}
			}
		}
		return nil, false, apierrors.NewBadRequest(fmt.Sprintf("container %q in pod %q is waiting to start: %s", container, pod.Name, reason))
	}
	if ct.Phase == cTerminated || ct.Phase == cCreating {
		// While in CrashLoopBackOff the "current" logs are those of the last run.
		return ct.PrevLines, true, nil
	}
	now := c.Clock.Now()
	lines := ct.Lines
	for len(lines) > 0 && lines[len(lines)-1].At.After(now) {
		lines = lines[:len(lines)-1]
	}
	return append([]LogLine(nil), lines...), ct.Phase == cRunning, nil
}

// Now returns the simulated time.
func (c *Cluster) Now() time.Time { return c.Clock.Now() }
