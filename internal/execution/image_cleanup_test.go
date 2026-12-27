package execution

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
)

func TestImageCleanupNeverStartsAnEngineOrForces(t *testing.T) {
	up := false
	var removals []string
	docker := &DockerCLI{
		goos:     "linux",
		Contexts: map[string]string{"linux": "linux-engine"},
		startCmd: func(context.Context, string, ...string) error {
			t.Error("cleanup started a Docker engine")
			return nil
		},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			line := strings.Join(args, " ")
			switch {
			case args[0] == "context":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case slices.Contains(args, "info"):
				if !up {
					return nil, errors.New("cannot connect to the Docker daemon")
				}
				return []byte("linux"), nil
			case strings.Contains(line, "image ls"):
				if strings.HasSuffix(line, "ci/app:1") {
					return []byte("abc123\n"), nil
				}
				return nil, nil
			}
			removals = append(removals, line)
			return nil, nil
		},
	}
	ctx := context.Background()
	if err := docker.EngineRunning(ctx, "linux/amd64"); err == nil {
		t.Fatal("a stopped engine was reported as running")
	}
	up = true
	if err := docker.EngineRunning(ctx, "linux/amd64"); err != nil {
		t.Fatal(err)
	}
	if removed, err := docker.RemoveImage(ctx, "linux/amd64", "ci/app:1"); err != nil || !removed {
		t.Fatalf("removed = %v, %v", removed, err)
	}
	if removed, err := docker.RemoveImage(ctx, "linux/amd64", "ci/gone:1"); err != nil || removed {
		t.Fatalf("a missing image: removed = %v, %v", removed, err)
	}
	if want := []string{"--context linux-engine image rm ci/app:1"}; !slices.Equal(removals, want) {
		t.Fatalf("commands = %q, want %q", removals, want)
	}
}
