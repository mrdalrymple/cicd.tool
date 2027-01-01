package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/product"
)

type DockerCLI struct {
	Executable string
	Contexts   map[string]string
	WSLDistro  string // WSL distro hosting the Linux engine; started instead of Docker Desktop.
	// Engine is the Windows engine setup arranged (config.EngineDesktop or
	// config.EngineNative). Empty means unknown: the runner then assumes Docker
	// Desktop, as it did before setup recorded a choice.
	Engine string
	// Services names, per container OS ("linux", "windows"), the service that
	// runs the user's own engine; when set it is started by name instead of the
	// defaults.
	Services map[string]string
	// StartTimeout is how long to wait for an engine that is started, including
	// the start of its WSL distro; 0 is config.DefaultDockerStartTimeout.
	StartTimeout time.Duration
	Output       func(string)
	OnStart      func()
	// BuildWaiting reports whether a build is waiting for a worker. A worker
	// that finds no engine then tries to start one again; without it, or while
	// nothing waits, it tries only once.
	BuildWaiting func(context.Context) (bool, error)
	// OnNotice is told what was chosen when the settings leave a choice.
	OnNotice func(string)
	// OnDistroFound is told, once, which WSL distro hosts an engine that builds
	// use, when the settings do not say. Whoever saves this spares a later start
	// from searching the distros for it.
	OnDistroFound func(contextName, distro string)

	runCommand    func(context.Context, string, ...string) ([]byte, error)
	contextsMu    sync.Mutex
	resolved      map[string]dockerEngineContext
	noticed       map[string]string // context last reported as chosen, per container OS
	lookedAt      time.Time         // when an idle worker last looked for a Linux engine
	distrosMu     sync.Mutex
	distros       map[string]wslLookup // by engine host
	distrosTold   map[string]bool      // by engine host: OnDistroFound was called
	searchMu      sync.Mutex           // held while WSL distros are searched
	searchedAt    time.Time            // when a search last found nothing
	searchErr     error                // what that search said
	wslCommand    func(ctx context.Context, args ...string) (string, error)
	machinesMu    sync.Mutex
	machines      map[string]string // by context name: the engine's host name
	startsMu      sync.Mutex
	starts        map[string]*dockerStartAttempt
	startInterval time.Duration // between checks of an engine that is starting; 0 is dockerStartupInterval
	now           func() time.Time
	holdMu        sync.Mutex
	held          map[string]<-chan struct{} // per WSL distro; closed when its holder process exits
	holdDistro    func(distro string) (<-chan struct{}, error)
	wslPath       func(ctx context.Context, distro, path string) (string, error)
	hostname      func() (string, error)                                       // this machine's name; os.Hostname unless a test sets it
	goos          string                                                       // host OS; runtime.GOOS unless a test sets it
	queryService  func(ctx context.Context, name string) (string, error)       // what sc.exe says about a service; queryWindowsService unless a test sets it
	startCmd      func(ctx context.Context, name string, args ...string) error // starts a local engine; runStartCommand unless a test sets it
}

var _ build.Docker = (*DockerCLI)(nil)

func (d *DockerCLI) CheckBuildReadiness(ctx context.Context) error {
	return d.checkAnyEngine(ctx)
}

// dockerDesktopCandidates lists where Docker Desktop's executable is installed
// on Windows, for either an all-users or a per-user install.
func dockerDesktopCandidates() []string {
	var candidates []string
	for _, root := range []string{os.Getenv("LOCALAPPDATA"), os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
		if root != "" {
			candidates = append(candidates, filepath.Join(root, "Programs", "DockerDesktop", "Docker Desktop.exe"))
			candidates = append(candidates, filepath.Join(root, "Docker", "Docker", "Docker Desktop.exe"))
		}
	}
	return candidates
}

// DockerDesktopInstalled reports whether Docker Desktop is installed on this
// Windows machine. Setup and the runner both use it, so they cannot disagree.
func DockerDesktopInstalled() bool {
	return DockerDesktopExecutable() != ""
}

// DockerDesktopExecutable returns the path of Docker Desktop.exe, or "" when
// Docker Desktop is not installed.
func DockerDesktopExecutable() string {
	for _, path := range dockerDesktopCandidates() {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

func launchDockerDesktopWindows() error {
	path := DockerDesktopExecutable()
	if path == "" {
		return fmt.Errorf("could not find Docker Desktop in its standard installation locations")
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

func runStartCommand(ctx context.Context, executable string, args ...string) error {
	command := exec.CommandContext(ctx, executable, args...)
	detachConsole(command)
	output, err := command.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (d *DockerCLI) hostOS() string {
	if d.goos != "" {
		return d.goos
	}
	return runtime.GOOS
}

// serviceFor returns the configured service for an engine's container OS, or
// fallback when none is set. A name set for one OS is never used for the other.
func (d *DockerCLI) serviceFor(targetOS, fallback string) string {
	if name := strings.TrimSpace(d.Services[targetOS]); name != "" {
		return name
	}
	return fallback
}

// rootlessLinuxEngine reports whether a Linux engine's socket is the per-user
// one that rootless Docker uses, which is run as a systemd user unit.
func rootlessLinuxEngine(host string) bool {
	return strings.HasPrefix(host, "unix:///run/user/")
}

func (d *DockerCLI) startProcess(ctx context.Context, name string, args ...string) error {
	if d.startCmd != nil {
		return d.startCmd(ctx, name, args...)
	}
	return runStartCommand(ctx, name, args...)
}

// startInstructions says how to start a stopped engine for targetOS ("" when
// any engine will do) on this host, or how to get one when none is installed.
// The tool's own setup comes first on Windows because it works with or without
// Docker Desktop.
func (d *DockerCLI) startInstructions(targetOS string) string {
	setup := "`" + product.Name + " setup docker`"
	switch d.hostOS() {
	case "windows":
		if targetOS == "linux" && d.WSLDistro != "" {
			return "Start the Linux engine in WSL (`wsl -d " + d.WSLDistro + " -u root -- systemctl start " + d.serviceFor("linux", "docker") + "`), or run " + setup + " to check what is missing"
		}
		if targetOS == "windows" && (d.Engine == config.EngineNative || d.Services["windows"] != "") {
			return "Start the Windows engine service from an Administrator terminal (`sc.exe start " + d.serviceFor("windows", product.DockerService) + "`), or run " + setup +
				" to check what is missing. Installing it needs Administrator rights, which setup prints the command for"
		}
		return "Run " + setup + ": it uses Docker Desktop if it is installed and otherwise installs the engines itself, " +
			"printing any step that needs an Administrator terminal. Or start Docker Desktop from the Start menu and wait for its engine to finish starting, then retry"
	case "darwin":
		return "Start Docker Desktop from Applications (or run `open -a Docker`), wait for the engine to finish starting, then retry"
	default:
		return "Start the Docker service (for example, `sudo systemctl start " + d.serviceFor("linux", "docker") + "`, or `systemctl --user start` for rootless Docker), then retry; use your system's service manager if it does not use systemd. " +
			"If Docker is not installed, run scripts/setup-docker.sh from the source checkout, or run " + setup + " to check this machine"
	}
}

// installInstructions is appended when the docker executable cannot be found.
func (d *DockerCLI) installInstructions() string {
	setup := "`" + product.Name + " setup docker`"
	if d.hostOS() == "windows" {
		return "Run " + setup + " to install what is missing (Docker Desktop is optional)."
	}
	return "On Linux, run scripts/setup-docker.sh from the source checkout or see https://docs.docker.com/engine/install/; " +
		"run " + setup + " to check this machine afterwards."
}

func (d *DockerCLI) ImageExists(ctx context.Context, image string) (bool, error) {
	return d.ForPlatform("").ImageExists(ctx, image)
}

func (d *DockerCLI) Build(ctx context.Context, contextDir, dockerfile, image string, labels, args map[string]string, live io.Writer) (string, error) {
	return d.ForPlatform("").Build(ctx, contextDir, dockerfile, image, labels, args, live)
}

func (d *DockerCLI) Tag(ctx context.Context, image, reference string) error {
	return d.ForPlatform("").Tag(ctx, image, reference)
}

func (d *DockerCLI) Push(ctx context.Context, image string, login *build.RegistryLogin) (string, error) {
	return d.ForPlatform("").Push(ctx, image, login)
}

func (d *DockerCLI) Start(ctx context.Context, image, source, inbox string) (string, error) {
	return d.ForPlatform("").Start(ctx, image, source, inbox)
}

func (d *DockerCLI) Exec(ctx context.Context, container, command string, live io.Writer) (string, error) {
	return d.ForPlatform("").Exec(ctx, container, command, live)
}

func (d *DockerCLI) ExecEnv(ctx context.Context, container, command string, env map[string]string, live io.Writer) (string, error) {
	return dockerPlatform{cli: d}.ExecEnv(ctx, container, command, env, live)
}

func (d *DockerCLI) ReleaseWorkspace(ctx context.Context, container string) error {
	return d.ForPlatform("").ReleaseWorkspace(ctx, container)
}

func (d *DockerCLI) CollectOutbox(ctx context.Context, container string, patterns []string) (string, error) {
	return d.ForPlatform("").CollectOutbox(ctx, container, patterns)
}

func (d *DockerCLI) Remove(ctx context.Context, container string) error {
	return d.ForPlatform("").Remove(ctx, container)
}

// executableMissing reports whether a command failed because its program does
// not exist: not found on PATH, or (on Linux and macOS, where a path with a
// separator is started without a PATH lookup) no file at the path given.
func executableMissing(err error) bool {
	return errors.Is(err, exec.ErrNotFound) || errors.Is(err, fs.ErrNotExist)
}

func (d *DockerCLI) run(ctx context.Context, args ...string) ([]byte, error) {
	return d.runWith(ctx, runOptions{}, args...)
}

// runOptions is what a docker command is run with. A runCommand test hook
// cannot see it.
type runOptions struct {
	// env has extra KEY=value entries for the docker process's own environment.
	// That is how a credential reaches `docker exec -e KEY` without its value
	// appearing in an argument list, which other local users can read.
	env []string
	// live, if set, is written the output as it comes. It must not fail.
	live io.Writer
}

func (d *DockerCLI) runWith(ctx context.Context, options runOptions, args ...string) ([]byte, error) {
	executable := d.Executable
	if executable == "" {
		executable = "docker"
	}
	var output []byte
	var err error
	if d.runCommand != nil {
		output, err = d.runCommand(ctx, executable, args...)
	} else {
		output, err = runHoldingStdin(ctx, options, executable, args...)
	}
	if d.Output != nil && len(output) > 0 {
		d.Output(string(output))
	}
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", executable, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

// withLive returns a writer to output, and to live unless that is nil.
func withLive(output, live io.Writer) io.Writer {
	if live == nil {
		return output
	}
	return io.MultiWriter(output, live)
}

// runHoldingStdin runs a command and returns its combined output, keeping the
// child's standard input open until it exits. `docker exec -i` half-closes its
// connection to the engine as soon as stdin reaches EOF; through the WSL relay
// that tears the stream down while the command is still running, so the CLI
// returns early with exit code 0 and no output. Holding stdin open makes the
// CLI wait for the real exit status. Go closes the pipe after Wait.
func runHoldingStdin(ctx context.Context, options runOptions, executable string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, executable, args...)
	if len(options.env) > 0 {
		cmd.Env = append(os.Environ(), options.env...)
	}
	if _, err := cmd.StdinPipe(); err != nil {
		return nil, err
	}
	var output bytes.Buffer
	target := withLive(&output, options.live)
	// One writer for both keeps their lines in order.
	cmd.Stdout = target
	cmd.Stderr = target
	err := cmd.Run()
	return output.Bytes(), err
}
