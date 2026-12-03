package execution

import (
	"context"
	"fmt"
	"os"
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

func (d DockerCLI) Run(ctx context.Context, image, source, inboxRoot string, steps []string) error {
	args := []string{"run", "--rm", "--volume", source + ":/workspace", "--workdir", "/workspace"}
	entries, err := os.ReadDir(inboxRoot)
	if err != nil {
		return fmt.Errorf("read stage inbox: %w", err)
	}
	for _, entry := range entries {
		args = append(args, "--volume", entryPath(inboxRoot, entry.Name())+":/cicd/inbox/"+entry.Name()+":ro")
	}
	args = append(args, image)
	if len(steps) > 0 {
		args = append(args, "sh", "-ec", strings.Join(steps, "\n"))
	}
	if _, err := d.run(ctx, args...); err != nil {
		return fmt.Errorf("docker run: %w", err)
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

func entryPath(root, name string) string {
	return root + string(os.PathSeparator) + name
}
