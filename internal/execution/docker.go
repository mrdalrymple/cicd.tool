package execution

import (
	"context"
	"fmt"
	"os/exec"
	"strings"

	"cicd/internal/build"
)

type DockerCLI struct {
	Executable string
	Output     func(string)
}

var _ build.Docker = DockerCLI{}

func (d DockerCLI) CheckBuildReadiness(ctx context.Context) error {
	if _, err := d.run(ctx, "info", "--format", "{{.ServerVersion}}"); err != nil {
		return fmt.Errorf("Docker daemon is unavailable: %w", err)
	}
	return nil
}

func (d DockerCLI) ImageExists(ctx context.Context, image string) (bool, error) {
	output, err := d.run(ctx, "image", "ls", "--quiet", image)
	if err != nil {
		return false, fmt.Errorf("check local Docker image %q: %w", image, err)
	}
	return strings.TrimSpace(string(output)) != "", nil
}

func (d DockerCLI) Build(ctx context.Context, contextDir, dockerfile, image string) error {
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

func (d DockerCLI) Start(ctx context.Context, image, source string) (string, error) {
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

func (d DockerCLI) CopyTo(ctx context.Context, container, source, destination string) error {
	if _, err := d.run(ctx, "cp", source, container+":"+destination); err != nil {
		return fmt.Errorf("copy %q into stage container: %w", source, err)
	}
	return nil
}

func (d DockerCLI) Exec(ctx context.Context, container, command string) error {
	if _, err := d.run(ctx, "exec", container, "sh", "-ec", command); err != nil {
		return fmt.Errorf("execute command in stage container: %w", err)
	}
	return nil
}

func (d DockerCLI) Remove(ctx context.Context, container string) error {
	if _, err := d.run(ctx, "rm", "--force", container); err != nil {
		return fmt.Errorf("remove stage container %q: %w", container, err)
	}
	return nil
}

func (d DockerCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	executable := d.Executable
	if executable == "" {
		executable = "docker"
	}
	cmd := exec.CommandContext(ctx, executable, args...)
	output, err := cmd.CombinedOutput()
	if d.Output != nil && len(output) > 0 {
		d.Output(string(output))
	}
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}
