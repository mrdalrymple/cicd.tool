package execution

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"cicd/internal/build"
)

type DockerCLI struct {
	Executable string
	Output     func(string)

	runCommand func(context.Context, string, ...string) ([]byte, error)
	startOnce  sync.Once
	startErr   error
	OnStart    func()
}

const (
	dockerStartupTimeout  = time.Minute
	dockerStartupInterval = time.Second
)

var _ build.Docker = (*DockerCLI)(nil)

func (d *DockerCLI) CheckBuildReadiness(ctx context.Context) error {
	if _, err := d.run(ctx, "info", "--format", "{{.ServerVersion}}"); err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("Docker CLI is unavailable: %w\nInstall Docker and ensure the `docker` command is on PATH", err)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}

		started := false
		d.startOnce.Do(func() {
			started = true
			if d.OnStart != nil {
				d.OnStart()
			}
			d.startErr = d.startDocker(ctx)
		})
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if !started {
			return fmt.Errorf("Docker daemon is unavailable: %w\nAutomatic startup was already attempted; %s",
				err, dockerStartInstructions(runtime.GOOS))
		}
		if d.startErr != nil {
			return fmt.Errorf("Docker daemon is unavailable: %w\nCould not start Docker automatically: %v\n%s",
				err, d.startErr, dockerStartInstructions(runtime.GOOS))
		}
		if waitErr := d.waitForDocker(ctx); waitErr != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("Docker daemon is unavailable: %w\nDocker did not become ready after an automatic start attempt: %v\n%s",
				err, waitErr, dockerStartInstructions(runtime.GOOS))
		}
	}
	return nil
}

func (d *DockerCLI) startDocker(ctx context.Context) error {
	startContext, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()

	switch runtime.GOOS {
	case "windows":
		if _, err := d.run(startContext, "desktop", "start", "--detach"); err == nil {
			return nil
		} else if startContext.Err() != nil {
			return startContext.Err()
		} else if launchErr := launchDockerDesktopWindows(); launchErr != nil {
			return fmt.Errorf("`docker desktop start` failed: %v; launching Docker Desktop failed: %w", err, launchErr)
		}
		return nil
	case "darwin":
		if _, err := d.run(startContext, "desktop", "start", "--detach"); err == nil {
			return nil
		} else if startContext.Err() != nil {
			return startContext.Err()
		} else if launchErr := runStartCommand(startContext, "open", "-a", "Docker"); launchErr != nil {
			return fmt.Errorf("`docker desktop start` failed: %v; opening Docker Desktop failed: %w", err, launchErr)
		}
		return nil
	case "linux":
		if _, err := d.run(startContext, "desktop", "start", "--detach"); err == nil {
			return nil
		} else if startContext.Err() != nil {
			return startContext.Err()
		}
		return runStartCommand(startContext, "systemctl", "start", "docker")
	default:
		return fmt.Errorf("automatic Docker startup is not supported on %s", runtime.GOOS)
	}
}

func launchDockerDesktopWindows() error {
	var candidates []string
	for _, root := range []string{os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if root != "" {
			candidates = append(candidates, filepath.Join(root, "Programs", "DockerDesktop", "Docker Desktop.exe"))
			candidates = append(candidates, filepath.Join(root, "Docker", "Docker", "Docker Desktop.exe"))
		}
	}
	for _, path := range candidates {
		if _, err := os.Stat(path); err != nil {
			continue
		}
		command := exec.Command(path)
		if err := command.Start(); err != nil {
			return fmt.Errorf("start %q: %w", path, err)
		}
		if err := command.Process.Release(); err != nil {
			return fmt.Errorf("release Docker Desktop process: %w", err)
		}
		return nil
	}
	return fmt.Errorf("could not find Docker Desktop in its standard installation locations")
}

func runStartCommand(ctx context.Context, executable string, args ...string) error {
	command := exec.CommandContext(ctx, executable, args...)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (d *DockerCLI) waitForDocker(ctx context.Context) error {
	startupContext, cancel := context.WithTimeout(ctx, dockerStartupTimeout)
	defer cancel()
	ticker := time.NewTicker(dockerStartupInterval)
	defer ticker.Stop()

	for {
		if _, err := d.run(startupContext, "info", "--format", "{{.ServerVersion}}"); err == nil {
			return nil
		}
		if err := startupContext.Err(); err != nil {
			return err
		}
		select {
		case <-startupContext.Done():
			return startupContext.Err()
		case <-ticker.C:
		}
	}
}

func dockerStartInstructions(goos string) string {
	switch goos {
	case "windows":
		return "Start Docker Desktop from the Start menu, wait for the engine to finish starting, then retry"
	case "darwin":
		return "Start Docker Desktop from Applications (or run `open -a Docker`), wait for the engine to finish starting, then retry"
	default:
		return "Start the Docker service (for example, `sudo systemctl start docker`), then retry; use your system's service manager if it does not use systemd"
	}
}

func (d *DockerCLI) ImageExists(ctx context.Context, image string) (bool, error) {
	output, err := d.run(ctx, "image", "ls", "--quiet", image)
	if err != nil {
		return false, fmt.Errorf("check local Docker image %q: %w", image, err)
	}
	return strings.TrimSpace(string(output)) != "", nil
}

func (d *DockerCLI) Build(ctx context.Context, contextDir, dockerfile, image string) error {
	if err := d.CheckBuildReadiness(ctx); err != nil {
		return err
	}
	args := []string{"build", "--tag", image, "--file", dockerfile, contextDir}
	_, err := d.run(ctx, args...)
	if err != nil {
		return fmt.Errorf("docker build: %w", err)
	}
	return nil
}

func (d *DockerCLI) Start(ctx context.Context, image, source string) (string, error) {
	output, err := d.run(ctx, "run", "--detach", "--rm",
		"--volume", source+":/workspace", "--workdir", "/workspace", "--entrypoint", "sh",
		image, "-c", "while :; do sleep 3600; done")
	if err != nil {
		return "", fmt.Errorf("start stage container: %w", err)
	}
	containerID := strings.TrimSpace(string(output))
	if containerID == "" {
		return "", fmt.Errorf("start stage container: Docker returned no container ID")
	}
	return containerID, nil
}

func (d *DockerCLI) CopyTo(ctx context.Context, container, source, destination string) error {
	if _, err := d.run(ctx, "cp", source, container+":"+destination); err != nil {
		return fmt.Errorf("copy %q into stage container: %w", source, err)
	}
	return nil
}

func (d *DockerCLI) Exec(ctx context.Context, container, command string) error {
	if _, err := d.run(ctx, "exec", container, "sh", "-ec", command); err != nil {
		return fmt.Errorf("execute command in stage container: %w", err)
	}
	return nil
}

func (d *DockerCLI) Remove(ctx context.Context, container string) error {
	if _, err := d.run(ctx, "rm", "--force", container); err != nil {
		return fmt.Errorf("remove stage container %q: %w", container, err)
	}
	return nil
}

func (d *DockerCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	executable := d.Executable
	if executable == "" {
		executable = "docker"
	}
	var output []byte
	var err error
	if d.runCommand != nil {
		output, err = d.runCommand(ctx, executable, args...)
	} else {
		cmd := exec.CommandContext(ctx, executable, args...)
		output, err = cmd.CombinedOutput()
	}
	if d.Output != nil && len(output) > 0 {
		d.Output(string(output))
	}
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}
