package execution

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/product"
)

// These tests run against a real cluster and are skipped unless
// product.EnvTestKubernetesContext names a kubeconfig context. They create and
// delete pods in a namespace that must already exist, and the cluster needs to
// pull a public image, so use a disposable cluster such as minikube.
func liveKubernetes(t *testing.T) *Kubernetes {
	t.Helper()
	contextName := os.Getenv(product.EnvTestKubernetesContext)
	if contextName == "" {
		t.Skip("set " + product.EnvTestKubernetesContext + " to a disposable cluster's kubeconfig context to run this")
	}
	namespace := os.Getenv(product.EnvTestKubernetesNamespace)
	if namespace == "" {
		namespace = "default"
	}
	return &Kubernetes{Context: contextName, Namespace: namespace, ReadyTimeout: 3 * time.Minute}
}

func TestLiveKubernetesInspect(t *testing.T) {
	status := liveKubernetes(t).Inspect(context.Background())
	if !status.Ready {
		t.Fatalf("status = %+v", status)
	}
	t.Logf("client %s, cluster %s, nodes %+v, skew %q", status.ClientVersion, status.ServerVersion, status.Nodes, status.VersionSkew)
}

// Alpine has busybox tar and Debian has GNU tar, which ends its archives
// differently, so the copying is checked with both.
func TestLiveKubernetesStageRoundTrip(t *testing.T) {
	liveKubernetes(t)
	for _, image := range []string{"alpine:3.19", "debian:12-slim"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			liveStageRoundTrip(t, image)
		})
	}
}

func liveStageRoundTrip(t *testing.T, image string) {
	k := liveKubernetes(t)
	runner := k.ForPlatform("linux/amd64")
	ctx := context.Background()
	if err := runner.CheckBuildReadiness(ctx); err != nil {
		t.Fatal(err)
	}
	source := hostDirectory(t, map[string]string{"input.txt": "from the host", "dir/nested.txt": "nested", "stale.txt": "the stage deletes this"})
	// The build service's order: an empty inbox, Start, then the inbox is filled.
	inbox := hostDirectory(t, nil)
	pod, err := runner.Start(ctx, image, source, inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(inbox, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "dep", "lib.txt"), []byte("from an earlier stage"), 0o644); err != nil {
		t.Fatal(err)
	}
	removed := false
	t.Cleanup(func() {
		if !removed {
			_ = runner.Remove(context.Background(), pod)
		}
	})

	output, err := runner.Exec(ctx, pod, "cat input.txt dir/nested.txt /inbox/dep/lib.txt; pwd; echo built > out.txt; rm stale.txt; echo to-stderr >&2", nil)
	if err != nil {
		t.Fatalf("Exec = %q, %v", output, err)
	}
	for _, want := range []string{"from the host", "nested", "from an earlier stage", "/workspace", "to-stderr"} {
		if !strings.Contains(output, want) {
			t.Errorf("output lacks %q:\n%s", want, output)
		}
	}
	if output, err := runner.Exec(ctx, pod, "echo before-failure; exit 3", nil); err == nil || !strings.Contains(output, "before-failure") {
		t.Errorf("a failing command: output = %q, err = %v; want the output and an error", output, err)
	}

	if err := runner.ReleaseWorkspace(ctx, pod); err != nil {
		t.Fatal(err)
	}
	root, err := runner.CollectOutbox(ctx, pod, []string{"out.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "out.txt")); err != nil || strings.TrimSpace(string(got)) != "built" {
		t.Errorf("out.txt = %q, %v; the declared output must come back", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "input.txt")); err == nil {
		t.Error("a file no pattern names was copied out")
	}
	if err := runner.Remove(ctx, pod); err != nil {
		t.Fatal(err)
	}
	removed = true
	if output, err := k.capture(ctx, nil, "get", "pod", pod, "--ignore-not-found", "--output", "name"); err != nil || (strings.TrimSpace(string(output)) != "" && !strings.Contains(string(output), "Terminating")) {
		// A pod being deleted may still be listed for a moment; it must be going away.
		t.Logf("pod after Remove: %q, %v", output, err)
	}
}

// A script that kills its whole process group takes the shell that would record
// its exit status with it. The stage must still end.
func TestLiveKubernetesStepThatKillsItsProcessGroupEnds(t *testing.T) {
	k := liveKubernetes(t)
	for _, image := range []string{"alpine:3.19", "debian:12-slim"} {
		t.Run(image, func(t *testing.T) {
			t.Parallel()
			runner := k.ForPlatform("linux/amd64")
			pod, err := runner.Start(context.Background(), image, hostDirectory(t, nil), hostDirectory(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			defer runner.Remove(context.Background(), pod)
			ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
			defer cancel()
			stage := runner.(build.StageContinuer)
			if err := stage.Launch(ctx, pod, "trap 'kill 0' EXIT\necho hi", nil); err != nil {
				t.Fatal(err)
			}
			if output, err := stage.Follow(ctx, pod, nil); err == nil || !strings.Contains(err.Error(), "exit status 143") || output != "hi\n" {
				t.Fatalf("Follow = %q, %v; want it ended as killed", output, err)
			}
		})
	}
}

func TestLiveKubernetesPullFailureIsReported(t *testing.T) {
	k := liveKubernetes(t)
	k.ReadyTimeout = 90 * time.Second
	_, err := k.ForPlatform("linux/amd64").Start(context.Background(), "registry.invalid/nothing/here:1", hostDirectory(t, nil), hostDirectory(t, nil))
	if err == nil || !strings.Contains(err.Error(), "registry") {
		t.Fatalf("err = %v, want a pull failure that mentions a registry", err)
	}
}
