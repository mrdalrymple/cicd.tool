package execution

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
)

func TestDockerCLIReadinessReportsMissingExecutable(t *testing.T) {
	docker := DockerCLI{Executable: filepath.Join(t.TempDir(), "missing-docker")}

	err := docker.CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Docker CLI is unavailable") ||
		!strings.Contains(err.Error(), "Install Docker") {
		t.Fatalf("readiness error = %v; want missing Docker CLI and installation guidance", err)
	}
}

func TestDockerStartInstructionsArePlatformSpecific(t *testing.T) {
	for _, testCase := range []struct {
		goos string
		want string
	}{
		{goos: "windows", want: "Start Docker Desktop from the Start menu"},
		{goos: "darwin", want: "open -a Docker"},
		{goos: "linux", want: "sudo systemctl start docker"},
	} {
		t.Run(testCase.goos, func(t *testing.T) {
			if instructions := dockerStartInstructions(testCase.goos); !strings.Contains(instructions, testCase.want) {
				t.Fatalf("instructions = %q; want %q", instructions, testCase.want)
			}
		})
	}
}

func TestDockerReadinessAttemptsStartupOnceAndWaitsForDaemon(t *testing.T) {
	daemonReady := false
	startCalls := 0
	startMessages := 0
	docker := &DockerCLI{
		OnStart: func() { startMessages++ },
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "info --format {{.ServerVersion}}":
				if daemonReady {
					return []byte("28.0"), nil
				}
				return nil, errors.New("daemon unavailable")
			case "desktop start --detach":
				startCalls++
				daemonReady = true
				return nil, nil
			default:
				t.Fatalf("unexpected Docker command: %v", args)
				return nil, nil
			}
		},
	}

	if err := docker.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatalf("readiness after automatic start = %v; want success", err)
	}
	if startCalls != 1 || startMessages != 1 {
		t.Fatalf("start calls/messages = %d/%d; want 1/1", startCalls, startMessages)
	}

	daemonReady = false
	err := docker.CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Automatic startup was already attempted") {
		t.Fatalf("readiness after daemon stopped again = %v; want actionable failure", err)
	}
	if startCalls != 1 {
		t.Fatalf("start calls after retry = %d; want only one attempt", startCalls)
	}
}
