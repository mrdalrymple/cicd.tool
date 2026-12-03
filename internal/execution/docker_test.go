package execution

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerCLIReadinessReportsMissingExecutable(t *testing.T) {
	docker := DockerCLI{Executable: filepath.Join(t.TempDir(), "missing-docker")}

	err := docker.CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Docker daemon is unavailable") {
		t.Fatalf("readiness error = %v; want missing Docker executable reported", err)
	}
}
