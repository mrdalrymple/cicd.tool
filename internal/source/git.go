package source

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"

	"cicd/internal/build"
)

type Git struct {
	Executable string
}

var _ build.Source = Git{}

func (g Git) Checkout(ctx context.Context, repositoryURL, commit, destination string) error {
	executable := g.Executable
	if executable == "" {
		executable = "git"
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return fmt.Errorf("create checkout directory: %w", err)
	}
	if output, err := exec.CommandContext(ctx, executable, "-C", destination, "init", "--quiet").CombinedOutput(); err != nil {
		return fmt.Errorf("%s init: %w: %s", executable, err, strings.TrimSpace(string(output)))
	}
	output, err := exec.CommandContext(ctx, executable, "-C", destination, "remote", "add", "origin", repositoryURL).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s add origin: %w: %s", executable, err, strings.TrimSpace(string(output)))
	}
	output, err = exec.CommandContext(ctx, executable, "-C", destination, "fetch", "--depth", "1", "origin", commit).CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s fetch commit %q: %w: %s", executable, commit, err, strings.TrimSpace(string(output)))
	}
	output, err = exec.CommandContext(ctx, executable, "-C", destination, "checkout", "--detach", "FETCH_HEAD").CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s checkout commit %q: %w: %s", executable, commit, err, strings.TrimSpace(string(output)))
	}
	return nil
}
