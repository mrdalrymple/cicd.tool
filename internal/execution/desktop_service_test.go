package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

const (
	desktopWindowsHost = "npipe:////./pipe/dockerDesktopWindowsEngine"
	serviceStopped     = "SERVICE_NAME: docker \r\n        STATE              : 1  STOPPED \r\n"
	serviceRunning     = "SERVICE_NAME: docker \r\n        STATE              : 4  RUNNING \r\n"
	engineError        = "request returned 500 Internal Server Error for API route and version"
)

// desktopWithDeadWindowsEngine is Docker Desktop while its Windows engine is
// down: its CLI prints the error where the OS belongs and exits with success.
func desktopWithDeadWindowsEngine(t *testing.T, host, service string, queryErr error) *DockerCLI {
	return &DockerCLI{
		goos: "windows", Contexts: map[string]string{"windows": "desktop-windows"},
		StartTimeout: 20 * time.Millisecond, startInterval: time.Millisecond,
		runCommand: func(ctx context.Context, exe string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "desktop start --detach":
				return nil, nil
			case "--context desktop-windows info --format {{.OSType}}":
				return []byte(engineError + "\n"), nil
			}
			up := false
			return engineDownThenUp(t, "desktop-windows", host, "windows", &up)(ctx, exe, args...)
		},
		queryService: func(_ context.Context, name string) (string, error) {
			if name != "docker" {
				t.Errorf("asked about service %q", name)
			}
			return service, queryErr
		},
	}
}

func TestStoppedDesktopWindowsServiceIsReportedWithItsFix(t *testing.T) {
	docker := desktopWithDeadWindowsEngine(t, desktopWindowsHost, serviceStopped, nil)
	// The second check comes within the minute in which no new start is tried.
	for _, attempt := range []string{"first", "second"} {
		err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background())
		if err == nil {
			t.Fatal("a stopped engine was reported ready")
		}
		first, rest, _ := strings.Cut(err.Error(), "\n")
		if !strings.Contains(first, "is stopped") || !strings.Contains(first, "`sc.exe start docker` in an Administrator terminal") {
			t.Errorf("%s: first line = %q", attempt, first)
		}
		if !strings.Contains(rest, engineError) {
			t.Errorf("%s: Docker's own error is missing: %q", attempt, rest)
		}
	}
	info := docker.ResolveEngine(context.Background(), "windows").Engine
	if info.StoppedService != "docker" || !strings.Contains(info.Err, "stopped") {
		t.Errorf("status: %+v", info)
	}
}

func TestOnlyAStoppedDesktopServiceIsReportedAsOne(t *testing.T) {
	for name, docker := range map[string]*DockerCLI{
		"service runs":    desktopWithDeadWindowsEngine(t, desktopWindowsHost, serviceRunning, nil),
		"no such service": desktopWithDeadWindowsEngine(t, desktopWindowsHost, "", errors.New("1060")),
		"another engine":  desktopWithDeadWindowsEngine(t, "npipe:////./pipe/mine", serviceStopped, nil),
	} {
		err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background())
		if err == nil || strings.Contains(err.Error(), "engine is stopped") || !strings.Contains(err.Error(), "did not answer properly: "+engineError) {
			t.Errorf("%s: %v", name, err)
		}
		if strings.Contains(err.Error(), "unsupported server OS") {
			t.Errorf("%s: an error was taken for an operating system: %v", name, err)
		}
	}
}
