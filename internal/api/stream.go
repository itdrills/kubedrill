package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/remotecommand"
	"k8s.io/klog/v2"
	"k8s.io/streaming/pkg/httpstream/wsstream"

	"github.com/itdrills/kubedrill/internal/sim"
)

// Channels of the remotecommand protocol.
const (
	chStdin = iota
	chStdout
	chStderr
	chError
	chResize
)

// serveStream implements exec and attach over WebSocket (v4 and v5 of the
// channel.k8s.io protocol, used by kubectl since 1.31).
func (s *Server) serveStream(w http.ResponseWriter, r *http.Request, req *request) {
	q := r.URL.Query()
	on := func(k string) bool { v := q.Get(k); return v == "true" || v == "1" }
	container, err := s.Cluster.CheckStream(req.namespace, req.name, q.Get("container"))
	if err != nil {
		writeStatus(w, err)
		return
	}
	argv := q["command"]
	if req.subresource == "exec" && len(argv) == 0 {
		writeStatus(w, apierrors.NewBadRequest("you must specify at least 1 container command"))
		return
	}
	if !wsstream.IsWebSocketRequest(r) {
		writeStatus(w, apierrors.NewBadRequest("the simulator supports exec and attach only over WebSocket: use kubectl 1.31 or newer"))
		return
	}
	r = r.WithContext(klog.NewContext(r.Context(), logr.Discard()))
	cfg := wsstream.ChannelProtocolConfig{Binary: true, Channels: []wsstream.ChannelType{wsstream.ReadChannel, wsstream.WriteChannel, wsstream.WriteChannel, wsstream.WriteChannel, wsstream.ReadChannel}}
	conn := wsstream.NewConn(map[string]wsstream.ChannelProtocolConfig{"": cfg, remotecommand.StreamProtocolV4Name: cfg, remotecommand.StreamProtocolV5Name: cfg})
	_, ch, err := conn.Open(w, r)
	if err != nil {
		return
	}
	defer conn.Close() //nolint:errcheck // nothing left to do
	ctx, cancel := context.WithCancel(r.Context())
	defer cancel()
	defer context.AfterFunc(ctx, func() { _ = conn.Close() })()
	go func() {
		// The window size is not simulated; the channel ends with the connection.
		_, _ = io.Copy(io.Discard, ch[chResize])
		cancel()
	}()
	std := sim.Streams{Out: ch[chStdout], Err: ch[chStderr], TTY: on("tty")}
	if on("stdin") {
		std.In = ch[chStdin]
	} else {
		go io.Copy(io.Discard, ch[chStdin]) //nolint:errcheck // no stdin requested
	}
	st := metav1.Status{Status: metav1.StatusSuccess}
	if req.subresource == "attach" {
		err = s.Cluster.Attach(req.namespace, req.name, container, std, ctx.Done())
	} else {
		var code int
		code, err = s.Cluster.Exec(req.namespace, req.name, container, argv, std)
		if err == nil && code != 0 {
			st = metav1.Status{Status: metav1.StatusFailure, Reason: remotecommand.NonZeroExitCodeReason,
				Message: fmt.Sprintf("command terminated with non-zero exit code: exit status %d", code),
				Details: &metav1.StatusDetails{Causes: []metav1.StatusCause{{Type: remotecommand.ExitCodeCauseType, Message: strconv.Itoa(code)}}}}
		}
	}
	if err != nil {
		st = metav1.Status{Status: metav1.StatusFailure, Reason: metav1.StatusReasonInternalError, Code: http.StatusInternalServerError, Message: err.Error()}
	}
	b, _ := json.Marshal(st)
	_, _ = ch[chError].Write(b)
}

var errNoPortForward = errors.New("port-forward is not available in the simulator: containers are simulated and open no real ports. " +
	"Use a temporary pod instead, for example: kubectl run tmp --rm -it --image=busybox:1.37 --restart=Never -- wget -qO- http://<service>")

func (s *Server) serveLogs(w http.ResponseWriter, r *http.Request, req *request) {
	q := r.URL.Query()
	on := func(k string) bool { v := q.Get(k); return v == "true" || v == "1" }
	lines, more, err := s.Cluster.LogLines(req.namespace, req.name, q.Get("container"), on("previous"))
	if err != nil {
		writeStatus(w, err)
		return
	}
	total := len(lines)
	var since time.Time
	if v := q.Get("sinceSeconds"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeStatus(w, apierrors.NewBadRequest("sinceSeconds must be greater than 0"))
			return
		}
		since = s.Cluster.Now().Add(-time.Duration(n) * time.Second)
	}
	if v := q.Get("sinceTime"); v != "" {
		if since, err = time.Parse(time.RFC3339, v); err != nil {
			writeStatus(w, apierrors.NewBadRequest(err.Error()))
			return
		}
	}
	for len(lines) > 0 && lines[0].At.Before(since) {
		lines = lines[1:]
	}
	if n, err := strconv.Atoi(q.Get("tailLines")); err == nil && n >= 0 && n < len(lines) {
		lines = lines[len(lines)-n:]
	}
	limit := -1
	if n, err := strconv.Atoi(q.Get("limitBytes")); err == nil && n > 0 {
		limit = n
	}
	w.Header().Set("Content-Type", "text/plain")
	w.WriteHeader(http.StatusOK)
	flusher, _ := w.(http.Flusher)
	write := func(lines []sim.LogLine) bool {
		var b strings.Builder
		for _, l := range lines {
			if on("timestamps") {
				// The simulated clock has a resolution of one second.
				b.WriteString(l.At.UTC().Format("2006-01-02T15:04:05.000000000Z") + " ")
			}
			b.WriteString(l.Text + "\n")
		}
		out := b.String()
		if limit >= 0 && len(out) > limit {
			out = out[:limit]
		}
		if limit >= 0 {
			limit -= len(out)
		}
		_, err := io.WriteString(w, out)
		if flusher != nil {
			flusher.Flush()
		}
		return err == nil && limit != 0
	}
	if !write(lines) || !on("follow") {
		return
	}
	end := time.NewTimer(30 * time.Minute)
	defer end.Stop()
	for more {
		select {
		case <-r.Context().Done():
			return
		case <-end.C:
			return
		case <-time.After(50 * time.Millisecond):
		}
		lines, more, err = s.Cluster.LogLines(req.namespace, req.name, q.Get("container"), false)
		if err != nil {
			return
		}
		if len(lines) < total {
			total = 0
		}
		if len(lines) > total && !write(lines[total:]) {
			return
		}
		total = len(lines)
	}
}
