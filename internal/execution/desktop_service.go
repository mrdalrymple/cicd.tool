package execution

import (
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// desktopWindowsService is the Windows service that runs Docker Desktop's engine
// for Windows containers. It is separate from Docker Desktop, which can be up
// while the service is stopped, and which then does not start it again.
const desktopWindowsService = "docker"

// stoppedDesktopService returns the name of the stopped service behind an
// engine, or "" when the engine is not Docker Desktop's Windows engine, its
// service is not stopped, or Windows does not say. It changes nothing.
func (d *DockerCLI) stoppedDesktopService(ctx context.Context, engine dockerEngineContext) string {
	if d.hostOS() != "windows" || !strings.HasSuffix(strings.ToLower(engine.host), "/dockerdesktopwindowsengine") {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	query := d.queryService
	if query == nil {
		query = queryWindowsService
	}
	output, err := query(ctx, desktopWindowsService)
	if err != nil {
		return ""
	}
	for _, line := range strings.Split(output, "\n") {
		// "STATE : 1 STOPPED"; 1 is SERVICE_STOPPED.
		if fields := strings.Fields(line); len(fields) >= 3 && fields[0] == "STATE" && fields[2] == "1" {
			return desktopWindowsService
		}
	}
	return ""
}

func queryWindowsService(ctx context.Context, name string) (string, error) {
	command := exec.CommandContext(ctx, "sc.exe", "query", name)
	detachConsole(command)
	output, err := command.Output()
	return string(output), err
}

// stoppedDesktopServiceError puts what is wrong and the fix on the first line,
// which is all that the Builds page shows at first.
func stoppedDesktopServiceError(service string, cause error) error {
	return fmt.Errorf("Docker Desktop's Windows engine is stopped. To start it, run `sc.exe start %s` in an Administrator terminal.\n"+
		"Docker Desktop itself may be running: this engine is a Windows service of its own, which only an administrator can start. If it does not start, or still does not answer, restart Docker Desktop.\n%w", service, cause)
}
