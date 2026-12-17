package sim

import (
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
)

func seeded(t *testing.T, manifest string, o SeedOptions) (*Cluster, *FakeClock) {
	t.Helper()
	clock := NewFakeClock(time.Date(2026, 1, 10, 12, 0, 0, 0, time.UTC))
	c := New(Options{Clock: clock, Seed: "test"})
	if err := c.Seed([]byte(manifest), o); err != nil {
		t.Fatal(err)
	}
	return c, clock
}

func TestSeedDefaultClusterIsOldAndHealthy(t *testing.T) {
	c, clock := seeded(t, "", SeedOptions{})
	pods := listTyped[*corev1.Pod](c, gvrPods, "")
	if len(pods) < 7 {
		t.Fatalf("only %d pods", len(pods))
	}
	for _, p := range pods {
		if !podReady(p) {
			t.Errorf("%s/%s is not ready: %s", p.Namespace, p.Name, p.Status.Phase)
		}
		if age := clock.Now().Sub(p.CreationTimestamp.Time); age < 11*24*time.Hour {
			t.Errorf("%s is only %v old", p.Name, age)
		}
		if len(c.PodUsage(p.Namespace, p.Name)) == 0 {
			t.Errorf("no metrics for %s: %+v", p.Name, c.st.Pods[string(p.UID)].Containers[0])
		}
	}
}
