package inproc

import (
	"context"
	"io"
	"os"
	"testing"
	"time"

	"github.com/itdrills/kubedrill/internal/api"
	"github.com/itdrills/kubedrill/internal/sim"
)

// startCluster runs a cluster 20 times faster than real time and writes its
// kubeconfig to $KUBECONFIG.
func startCluster(t *testing.T) func(ctx context.Context, args []string, in io.Reader, out io.Writer) int {
	c := sim.New(sim.Options{Clock: sim.NewRealClock(20)})
	if err := c.Seed(nil, sim.SeedOptions{}); err != nil {
		t.Fatal(err)
	}
	k, err := New(&api.Server{Cluster: c})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := k.Kubeconfig()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(os.Getenv("KUBECONFIG"), cfg, 0o600); err != nil {
		t.Fatal(err)
	}
	stop := make(chan struct{})
	t.Cleanup(func() { close(stop); _ = k.Close() })
	go func() {
		for {
			select {
			case <-stop:
				return
			case <-time.After(25 * time.Millisecond):
				c.Tick()
			}
		}
	}()
	return func(ctx context.Context, args []string, in io.Reader, out io.Writer) int {
		return k.Run(ctx, Command{Args: args, In: in, Out: out, Err: out})
	}
}
