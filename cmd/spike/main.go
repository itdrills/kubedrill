package main

import (
	"bytes"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/inproc"
	"github.com/itdrills/kubedrill/internal/sim"
)

func main() {
	t0 := time.Now()
	c := sim.New(sim.Options{Clock: sim.NewRealClock(20)})
	srv := &api.Server{Cluster: c}
	go func() { for { time.Sleep(50 * time.Millisecond); c.Tick() } }()
	fmt.Fprintf(os.Stderr, "start %v\n", time.Since(t0))
	b, _ := os.ReadFile("/dev/stdin")
	for _, l := range strings.Split(strings.TrimSpace(string(b)), "\n") {
		var o, e bytes.Buffer
		t := time.Now()
		code := inproc.Run(srv, strings.Fields(l)[1:], strings.NewReader(""), &o, &e)
		fmt.Printf("$ %s   [exit %d, %v]\n%s%s", l, code, time.Since(t).Round(time.Millisecond), o.String(), e.String())
	}
}
