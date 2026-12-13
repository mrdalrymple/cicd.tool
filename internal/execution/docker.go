package execution

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"cicd/internal/build"
)

type DockerCLI struct {
	Executable string
	Contexts   map[string]string
	WSLDistro  string // WSL distro hosting the Linux engine; started instead of Docker Desktop.
	Output     func(string)
	OnStart    func()

	runCommand func(context.Context, string, ...string) ([]byte, error)
	contextsMu sync.Mutex
	resolved   map[string]dockerEngineContext
	startsMu   sync.Mutex
	starts     map[string]*dockerStartAttempt
	now        func() time.Time
	holdMu     sync.Mutex
	held       <-chan struct{} // closed when the WSL holder process exits
	holdDistro func(distro string) (<-chan struct{}, error)
	wslPath    func(ctx context.Context, distro, path string) (string, error)
}

var _ build.Docker = (*DockerCLI)(nil)

func (d *DockerCLI) CheckBuildReadiness(ctx context.Context) error {
	return d.checkAnyEngine(ctx)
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
	detachConsole(command)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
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
	return d.ForPlatform("").ImageExists(ctx, image)
}

func (d *DockerCLI) Build(ctx context.Context, contextDir, dockerfile, image string, labels map[string]string) (string, error) {
	return d.ForPlatform("").Build(ctx, contextDir, dockerfile, image, labels)
}

func (d *DockerCLI) Tag(ctx context.Context, image, reference string) error {
	return d.ForPlatform("").Tag(ctx, image, reference)
}

func (d *DockerCLI) Start(ctx context.Context, image, source, inbox string) (string, error) {
	return d.ForPlatform("").Start(ctx, image, source, inbox)
}

func (d *DockerCLI) Exec(ctx context.Context, container, command string) (string, error) {
	return d.ForPlatform("").Exec(ctx, container, command)
}

func (d *DockerCLI) ReleaseWorkspace(ctx context.Context, container string) error {
	return d.ForPlatform("").ReleaseWorkspace(ctx, container)
}

func (d *DockerCLI) Remove(ctx context.Context, container string) error {
	return d.ForPlatform("").Remove(ctx, container)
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
		output, err = runHoldingStdin(ctx, executable, args...)
	}
	if d.Output != nil && len(output) > 0 {
		d.Output(string(output))
	}
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

// runHoldingStdin runs a command and returns its combined output, keeping the
// child's standard input open until it exits. `docker exec -i` half-closes its
// connection to the engine as soon as stdin reaches EOF; through the WSL relay
// that tears the stream down while the command is still running, so the CLI
// returns early with exit code 0 and no output. Holding stdin open makes the
// CLI wait for the real exit status. Go closes the pipe after Wait.
func runHoldingStdin(ctx context.Context, executable string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	if _, err := cmd.StdinPipe(); err != nil {
		return nil, err
	}
	var output bytes.Buffer
	cmd.Stdout = &output
	cmd.Stderr = &output
	err := cmd.Run()
	return output.Bytes(), err
}
