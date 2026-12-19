package execution

import (
	"context"
	"errors"
	"strings"
	"testing"

	"app/internal/build"
)

type stubDocker struct {
	build.Docker
	ready error
	calls *[]string
}

func (s stubDocker) CheckBuildReadiness(context.Context) error {
	*s.calls = append(*s.calls, "docker readiness")
	return s.ready
}

type stubDockers struct{ stubDocker }

func (s stubDockers) ForPlatform(string) build.Docker { return s.stubDocker }

// Docker readiness is what starts a stopped engine and keeps a WSL distro
// running. With the Kubernetes backend the images still come from that engine,
// so the cluster's readiness has to include it, and before the cluster.
func TestClusterReadinessChecksTheImageBuilderFirst(t *testing.T) {
	var calls []string
	fake := newFakeCluster(t)
	cluster := &Cluster{Images: stubDockers{stubDocker{ready: nil, calls: &calls}}, Pods: fake.kubernetes()}
	if err := cluster.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != 1 || len(fake.calls) == 0 {
		t.Fatalf("docker calls = %v, kubectl calls = %d; both must be checked when both are ready", calls, len(fake.calls))
	}

	calls, fake.calls = nil, nil
	cluster = &Cluster{Images: stubDockers{stubDocker{ready: errors.New("Docker daemon for linux is unavailable"), calls: &calls}}, Pods: fake.kubernetes()}
	err := cluster.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "builds stage images is not ready") || !strings.Contains(err.Error(), "unavailable") {
		t.Fatalf("err = %v, want the image builder's failure named", err)
	}
	if len(fake.calls) != 0 {
		t.Errorf("the cluster was contacted (%d calls) although the image builder was not ready", len(fake.calls))
	}
}
