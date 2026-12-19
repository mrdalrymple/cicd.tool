// Package dockersetup prepares a host to run container stages.
//
// A Windows host can run Linux and Windows containers at the same time, but
// Docker Desktop serves only one container OS at a time. So Linux containers
// always run on a Docker Engine inside WSL 2 that listens on a loopback TCP
// port, and Windows containers run on a second engine: Docker Desktop's when it
// is installed, otherwise a Docker Engine for Windows that the setup script
// installs as a service. A Linux host runs Linux containers only, on its own
// Docker Engine. Setup is idempotent: every step detects its current state and
// only acts when something is missing. Steps that need Administrator or root
// rights are left to the scripts in the scripts directory, which setup points
// to, so this program never elevates itself.
package dockersetup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"app/internal/config"
	"app/internal/execution"
	"app/internal/product"
)

const (
	DefaultContextName    = product.DockerContext
	DefaultPort           = 2375
	WindowsContextName    = "desktop-windows" // Docker Desktop's Windows engine context.
	nativePipe            = "npipe:////./pipe/" + product.Name + "_engine"
	windowsScript         = `scripts\setup-docker.ps1`
	linuxScript           = "scripts/setup-docker.sh"
	pollInterval          = 2 * time.Second
	linuxReadyTimeout     = 30 * time.Second
	windowsEngineTimeout  = 3 * time.Minute
	dockerInstallerSource = "https://get.docker.com"
)

// Runner runs a command and returns its combined output. stdin may be empty.
type Runner interface {
	Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error)
}

type ExecRunner struct{}

func (ExecRunner) Run(ctx context.Context, stdin string, name string, args ...string) ([]byte, error) {
	command := exec.CommandContext(ctx, name, args...)
	if stdin != "" {
		command.Stdin = strings.NewReader(stdin)
	}
	output, err := command.CombinedOutput()
	// wsl.exe writes UTF-16 for its own messages; dropping NUL bytes leaves readable ASCII.
	output = bytes.ReplaceAll(output, []byte{0}, nil)
	if err != nil {
		return output, fmt.Errorf("%s %s: %w: %s", name, strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

type Options struct {
	Distro      string // WSL distro to use; empty selects the default WSL 2 distro.
	ContextName string // Docker context created for the Linux engine.
	Port        int    // Loopback TCP port the WSL engine listens on.
	Yes         bool   // Skip confirmation prompts.
	// Engine picks the Windows engine: "" or "auto" prefers the installed native
	// engine, then an installed Docker Desktop; "desktop" and "native" force one
	// and fail if it is not installed.
	Engine string
	// LinuxOnly skips the Windows engine on a Windows host.
	LinuxOnly bool
	In        io.Reader
	Out       io.Writer
	Runner    Runner
	Docker    string // Docker CLI executable; defaults to "docker".
	GOOS      string // Defaults to runtime GOOS; set by tests.

	// Seams for tests; the defaults inspect this machine.
	DesktopInstalled func() bool
	LookPath         func(string) (string, error)
	ProgramFiles     string // Where the setup script installs docker.exe; defaults to %ProgramFiles%.
}

func goos() string { return runtime.GOOS }

type Result struct {
	Engine         string // config.EngineDesktop or config.EngineNative; empty when nothing is saved.
	Distro         string
	LinuxContext   string
	WindowsContext string
	// Pending is a step setup could not do itself (it needs Administrator
	// rights). The rest of the result is still valid and should be saved.
	Pending string
}

type setup struct {
	Options
	input *bufio.Reader
}

// Setup arranges the engines this host needs and returns the context names to
// save in the workspace config.
func Setup(ctx context.Context, options Options) (Result, error) {
	s := setup{Options: options}
	if s.GOOS == "" {
		s.GOOS = goos()
	}
	if s.ContextName == "" {
		s.ContextName = DefaultContextName
	}
	if s.Port == 0 {
		s.Port = DefaultPort
	}
	if s.Port < 1 || s.Port > 65535 {
		return Result{}, fmt.Errorf("port %d is out of range", s.Port)
	}
	if s.Docker == "" {
		s.Docker = "docker"
	}
	if s.Runner == nil {
		s.Runner = ExecRunner{}
	}
	if s.Out == nil {
		s.Out = io.Discard
	}
	if s.In == nil {
		s.In = strings.NewReader("")
	}
	if s.DesktopInstalled == nil {
		s.DesktopInstalled = execution.DockerDesktopInstalled
	}
	if s.LookPath == nil {
		s.LookPath = exec.LookPath
	}
	if s.ProgramFiles == "" {
		s.ProgramFiles = os.Getenv("ProgramFiles")
	}
	s.input = bufio.NewReader(s.In)

	switch s.GOOS {
	case "windows":
		return s.setupWindows(ctx)
	case "linux":
		return s.setupLinux(ctx)
	default:
		return Result{}, fmt.Errorf("setup docker supports Windows and Linux hosts, not %s; on macOS use Docker Desktop and the default Docker context", s.GOOS)
	}
}

// nativeInstalled reports whether the Windows engine that setup-docker.ps1
// installs is registered as a service on this machine. It says nothing about
// whether the engine is running.
func (s *setup) nativeInstalled(ctx context.Context) bool {
	_, err := s.Runner.Run(ctx, "", "sc.exe", "query", product.DockerService)
	return err == nil
}

// chooseEngine decides between the native engine and Docker Desktop for Windows
// containers.
//
//	auto:    the native engine if it is installed, else Docker Desktop if it is
//	         installed, else the native flow, which prints how to install it.
//	native:  the native engine, and an error if it is not installed.
//	desktop: Docker Desktop, and an error if it is not installed.
func (s *setup) chooseEngine(ctx context.Context) (string, error) {
	switch s.Engine {
	case "", "auto":
		switch {
		case s.nativeInstalled(ctx):
			return config.EngineNative, nil
		case s.DesktopInstalled():
			return config.EngineDesktop, nil
		default:
			return config.EngineNative, nil
		}
	case config.EngineNative:
		if !s.nativeInstalled(ctx) {
			return "", fmt.Errorf("--engine native needs the native Windows engine, and the %q service is not installed. "+
				"In an Administrator PowerShell, from the source checkout, run:\n\n"+
				"    powershell -ExecutionPolicy Bypass -File %s\n\n"+
				"then run `%s setup docker --engine native` again. To use whichever engine is available instead, omit --engine",
				product.DockerService, windowsScript, product.Name)
		}
		return config.EngineNative, nil
	case config.EngineDesktop:
		if !s.DesktopInstalled() {
			return "", errors.New("Docker Desktop is not installed; install it, or use --engine native once the native engine is installed")
		}
		return config.EngineDesktop, nil
	default:
		return "", fmt.Errorf("unknown engine %q; use auto, desktop or native", s.Engine)
	}
}

func (s *setup) setupWindows(ctx context.Context) (Result, error) {
	engine, err := s.chooseEngine(ctx)
	if err != nil {
		return Result{}, err
	}
	if engine == config.EngineNative {
		return s.setupNativeWindows(ctx)
	}
	s.say("Windows engine: Docker Desktop (installed).")
	distro, err := s.selectDistro(ctx)
	if err != nil {
		return Result{}, err
	}
	s.say("Linux engine: WSL distro %q", distro)
	if err := s.prepareWSLEngine(ctx, distro); err != nil {
		return Result{}, err
	}
	if err := s.configureLinuxContext(ctx); err != nil {
		return Result{}, err
	}
	result := Result{Engine: engine, Distro: distro, LinuxContext: s.ContextName}
	if s.LinuxOnly {
		// No Windows engine was arranged, so there is no engine mode to record.
		result.Engine = ""
		s.say("Done. Linux stages use context %q (WSL). Windows stages were skipped (--linux-only).", s.ContextName)
		return result, nil
	}
	if err := s.ensureWindowsEngine(ctx); err != nil {
		return Result{}, err
	}
	result.WindowsContext = WindowsContextName
	s.say("Done. Linux stages use context %q (WSL) and Windows stages use %q (Docker Desktop).", s.ContextName, WindowsContextName)
	return result, nil
}

// setupNativeWindows is the flow for a Windows host without Docker Desktop.
func (s *setup) setupNativeWindows(ctx context.Context) (Result, error) {
	s.say("Windows engine: Docker Desktop is not used; a Docker Engine for Windows is used instead.")
	cli, err := s.findDockerCLI()
	if err != nil {
		return Result{}, err
	}
	s.Docker = cli
	distro, err := s.selectDistro(ctx)
	if err != nil {
		return Result{}, err
	}
	s.say("Linux engine: WSL distro %q", distro)
	if err := s.prepareWSLEngine(ctx, distro); err != nil {
		return Result{}, err
	}
	if err := s.configureLinuxContext(ctx); err != nil {
		return Result{}, err
	}
	result := Result{Engine: config.EngineNative, Distro: distro, LinuxContext: s.ContextName}
	if s.LinuxOnly {
		// No Windows engine was arranged, so there is no engine mode to record.
		result.Engine = ""
		s.say("Done. Linux stages use context %q (WSL). Windows stages were skipped (--linux-only).", s.ContextName)
		return result, nil
	}

	name := product.DockerWindowsContext
	if err := s.upsertContext(ctx, name, nativePipe); err != nil {
		return Result{}, err
	}
	result.WindowsContext = name
	if osType, err := s.engineOS(ctx, name); err != nil || osType != "windows" {
		result.Pending = fmt.Sprintf("The Windows engine is not running yet. In an Administrator PowerShell, from the source checkout, run:\n\n"+
			"    powershell -ExecutionPolicy Bypass -File %s\n\n"+
			"It enables the Windows container features (a reboot may be needed), installs the engine as a service and lets your user reach it. "+
			"After it finishes, sign out and back in, then run `%s setup docker` again to confirm. "+
			"If you only build Linux stages, run `%s setup docker --linux-only` instead", windowsScript, product.Name, product.Name)
		s.say("Done for Linux stages (context %q). Windows stages are not ready.", s.ContextName)
		return result, nil
	}
	s.say("Done. Linux stages use context %q (WSL) and Windows stages use %q (native engine).", s.ContextName, name)
	return result, nil
}

// findDockerCLI locates docker.exe for the native flow, which needs a CLI that
// Docker Desktop would otherwise have provided. It also checks where the setup
// script installs it, because the current terminal's PATH may predate that.
func (s *setup) findDockerCLI() (string, error) {
	if path, err := s.LookPath(s.Docker); err == nil {
		return path, nil
	}
	if s.ProgramFiles != "" {
		installed := filepath.Join(s.ProgramFiles, "Docker", "docker.exe")
		if _, err := os.Stat(installed); err == nil {
			return installed, nil
		}
	}
	return "", fmt.Errorf("the docker command was not found. Docker Desktop is not installed, so install the Docker CLI and engines first: "+
		"in an Administrator PowerShell, from the source checkout, run:\n\n"+
		"    powershell -ExecutionPolicy Bypass -File %s\n\n"+
		"then open a new terminal and run `%s setup docker` again", windowsScript, product.Name)
}

// setupLinux checks a Linux host. Installing Docker Engine needs root and, for
// the user to reach it, a group change that only takes effect on the next login,
// so setup checks and explains instead of running sudo itself.
func (s *setup) setupLinux(ctx context.Context) (Result, error) {
	s.say("Linux host: this machine runs Linux containers only. Windows stages need a Windows host (or Kubernetes, which is planned).")
	if s.Engine != "" && s.Engine != "auto" {
		return Result{}, fmt.Errorf("--engine %s only applies to Windows hosts", s.Engine)
	}
	osType, err := s.engineOS(ctx, "")
	switch {
	case err == nil && osType == "linux":
		s.say("Docker Engine is running and serves Linux containers. Nothing to change.")
		return Result{}, nil
	case err == nil:
		return Result{}, fmt.Errorf("the current Docker context serves %q containers; this host can only build Linux stages", osType)
	case errors.Is(err, exec.ErrNotFound):
		return Result{}, fmt.Errorf("Docker is not installed. Run %s from the source checkout (it asks before using sudo), "+
			"or follow https://docs.docker.com/engine/install/, then run `%s setup docker` again", linuxScript, product.Name)
	case strings.Contains(strings.ToLower(err.Error()), "permission denied"):
		return Result{}, fmt.Errorf("Docker is installed but your user cannot reach it. Add yourself to the docker group with "+
			"`sudo usermod -aG docker $USER`, then log out and back in (or run %s, which does this): %w", linuxScript, err)
	default:
		return Result{}, fmt.Errorf("Docker is installed but its daemon is not reachable. Start it with `sudo systemctl enable --now docker` "+
			"(or run %s, which also installs it if missing): %w", linuxScript, err)
	}
}

func (s *setup) say(format string, args ...any) {
	fmt.Fprintf(s.Out, "[setup docker] "+format+"\n", args...)
}

func (s *setup) confirm(question string) (bool, error) {
	if s.Yes {
		return true, nil
	}
	fmt.Fprintf(s.Out, "[setup docker] %s [y/N] ", question)
	line, err := s.input.ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return false, err
	}
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes", nil
}

func (s *setup) require(question, declined string) error {
	ok, err := s.confirm(question)
	if err != nil {
		return err
	}
	if !ok {
		return errors.New(declined)
	}
	return nil
}

type distroInfo struct {
	name    string
	state   string // Running or Stopped
	version string
	isDflt  bool
}

func parseDistros(output string) []distroInfo {
	var distros []distroInfo
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimRight(line, "\r")
		isDefault := strings.HasPrefix(strings.TrimSpace(line), "*")
		fields := strings.Fields(strings.TrimPrefix(strings.TrimSpace(line), "*"))
		if len(fields) != 3 || fields[0] == "NAME" {
			continue
		}
		distros = append(distros, distroInfo{name: fields[0], state: fields[1], version: fields[2], isDflt: isDefault})
	}
	return distros
}

func (s *setup) selectDistro(ctx context.Context) (string, error) {
	output, err := s.Runner.Run(ctx, "", "wsl.exe", "--list", "--verbose")
	if err != nil {
		return "", fmt.Errorf("WSL is unavailable: %w\nInstall it from an administrator prompt with `wsl --install`, then retry", err)
	}
	distro, err := pickDistro(parseDistros(string(output)), s.Distro)
	if err != nil {
		return "", err
	}
	return distro.name, nil
}

// pickDistro chooses the WSL 2 distro that hosts the Linux engine: the one
// named, or else the default WSL 2 distro, or else the first. Docker Desktop's
// own distros and WSL 1 distros are never candidates.
func pickDistro(distros []distroInfo, wanted string) (distroInfo, error) {
	var candidates []distroInfo
	for _, distro := range distros {
		if strings.HasPrefix(distro.name, "docker-desktop") || distro.version != "2" {
			continue
		}
		if wanted != "" {
			if strings.EqualFold(distro.name, wanted) {
				return distro, nil
			}
			continue
		}
		candidates = append(candidates, distro)
	}
	if wanted != "" {
		return distroInfo{}, fmt.Errorf("WSL 2 distro %q was not found; run `wsl --list --verbose` to see installed distros", wanted)
	}
	for _, distro := range candidates {
		if distro.isDflt {
			return distro, nil
		}
	}
	if len(candidates) > 0 {
		return candidates[0], nil
	}
	return distroInfo{}, errors.New("no WSL 2 Linux distro is installed; run `wsl --install -d Ubuntu`, then retry")
}

// probeScript prints key=value facts about the distro. It changes nothing.
const probeScript = `
printf 'systemd=%s\n' "$([ "$(ps -p 1 -o comm= 2>/dev/null)" = systemd ] && echo yes || echo no)"
docker_path=$(command -v docker 2>/dev/null || true)
printf 'docker=%s\n' "${docker_path:-none}"
resolved=$([ -n "$docker_path" ] && readlink -f "$docker_path" || true)
case "$resolved" in *docker-desktop*) echo desktop_integration=yes ;; *) echo desktop_integration=no ;; esac
printf 'daemon_hosts=%s\n' "$(grep -qs '"hosts"' /etc/docker/daemon.json && echo yes || echo no)"
printf 'listening=%s\n' "$(ss -ltn 2>/dev/null | grep -q "127.0.0.1:$1 " && echo yes || echo no)"
`

// configureScript writes the systemd drop-in so dockerd listens on loopback TCP
// in addition to its socket. The stock unit passes -H fd://, and a second "hosts"
// source in daemon.json would stop dockerd from starting, so the drop-in replaces
// ExecStart instead. It restarts dockerd only when something changed.
const configureScript = `
set -eu
dropin=/etc/systemd/system/docker.service.d/wsl-tcp.conf
mkdir -p "$(dirname "$dropin")"
cat > "$dropin.new" <<EOF
# Managed by ` + product.Name + ` setup docker.
[Service]
ExecStart=
ExecStart=/usr/bin/dockerd -H unix:///var/run/docker.sock -H tcp://127.0.0.1:$1 --containerd=/run/containerd/containerd.sock
EOF
changed=no
if ! cmp -s "$dropin.new" "$dropin" 2>/dev/null; then mv "$dropin.new" "$dropin"; changed=yes; else rm -f "$dropin.new"; fi
systemctl daemon-reload
systemctl enable docker >/dev/null 2>&1 || true
if [ "$changed" = yes ] || ! systemctl is-active --quiet docker; then systemctl restart docker; fi
for _ in $(seq 1 30); do docker info >/dev/null 2>&1 && exit 0; sleep 1; done
echo "Docker Engine did not become ready in WSL; see: wsl -d $DISTRO -u root -- journalctl -u docker -n 50" >&2
exit 1
`

type probe map[string]string

// inDistro runs a script as root in a WSL distro, starting the distro if it is stopped.
func inDistro(ctx context.Context, runner Runner, distro, script string, args ...string) ([]byte, error) {
	command := append([]string{"-d", distro, "-u", "root", "--", "bash", "-s", "--"}, args...)
	return runner.Run(ctx, strings.ReplaceAll(script, "\r", ""), "wsl.exe", command...)
}

func (s *setup) wsl(ctx context.Context, distro, script string, args ...string) ([]byte, error) {
	return inDistro(ctx, s.Runner, distro, script, args...)
}

func (s *setup) probe(ctx context.Context, distro string) (probe, error) {
	return probeDistro(ctx, s.Runner, distro, s.Port)
}

// probeDistro reads facts about a distro's Docker setup without changing it. It
// starts the distro if it is stopped, so read-only callers must check first.
func probeDistro(ctx context.Context, runner Runner, distro string, port int) (probe, error) {
	output, err := inDistro(ctx, runner, distro, probeScript, strconv.Itoa(port))
	if err != nil {
		return nil, fmt.Errorf("inspect WSL distro %q: %w", distro, err)
	}
	facts := probe{}
	for _, line := range strings.Split(string(output), "\n") {
		if key, value, ok := strings.Cut(strings.TrimSpace(line), "="); ok {
			facts[key] = value
		}
	}
	return facts, nil
}

func (s *setup) prepareWSLEngine(ctx context.Context, distro string) error {
	facts, err := s.probe(ctx, distro)
	if err != nil {
		return err
	}
	if facts["systemd"] != "yes" {
		if err := s.require(fmt.Sprintf("Enable systemd in %q (edits /etc/wsl.conf and restarts that distro)?", distro),
			"systemd is required in the WSL distro; enable it with `[boot] systemd=true` in /etc/wsl.conf"); err != nil {
			return err
		}
		enable := `grep -qs '^systemd *= *true' /etc/wsl.conf || printf '\n[boot]\nsystemd=true\n' >> /etc/wsl.conf`
		if _, err := s.wsl(ctx, distro, enable); err != nil {
			return fmt.Errorf("enable systemd: %w", err)
		}
		if _, err := s.Runner.Run(ctx, "", "wsl.exe", "--terminate", distro); err != nil {
			return fmt.Errorf("restart WSL distro: %w", err)
		}
		if facts, err = s.probe(ctx, distro); err != nil {
			return err
		}
		if facts["systemd"] != "yes" {
			return fmt.Errorf("systemd is still not running in %q after restart; check /etc/wsl.conf", distro)
		}
	}
	if facts["desktop_integration"] == "yes" {
		return fmt.Errorf("Docker Desktop WSL integration is enabled for %q and provides its own docker command there; "+
			"turn it off under Docker Desktop > Settings > Resources > WSL integration, or choose another distro with --distro", distro)
	}
	if facts["daemon_hosts"] == "yes" {
		return fmt.Errorf("/etc/docker/daemon.json in %q sets \"hosts\", which conflicts with the listener setup adds; remove that key, then retry", distro)
	}
	if facts["docker"] == "none" {
		if err := s.require(fmt.Sprintf("Docker Engine is not installed in %q. Download and run %s as root there?", distro, dockerInstallerSource),
			"Docker Engine is required in the WSL distro"); err != nil {
			return err
		}
		s.say("Installing Docker Engine in %q (this can take a few minutes)...", distro)
		install := fmt.Sprintf("set -eu\ncurl -fsSL %s | sh >&2\n", dockerInstallerSource)
		if _, err := s.wsl(ctx, distro, install); err != nil {
			return fmt.Errorf("install Docker Engine: %w", err)
		}
	}
	s.say("Configuring Docker Engine to listen on 127.0.0.1:%d...", s.Port)
	if _, err := s.wsl(ctx, distro, "export DISTRO="+distro+"\n"+configureScript, strconv.Itoa(s.Port)); err != nil {
		return fmt.Errorf("configure Docker Engine in WSL: %w", err)
	}
	return nil
}

func (s *setup) docker(ctx context.Context, args ...string) ([]byte, error) {
	return s.Runner.Run(ctx, "", s.Docker, args...)
}

// engineOS asks an engine which container OS it serves. An empty name means the
// current Docker context.
func (s *setup) engineOS(ctx context.Context, name string) (string, error) {
	args := []string{"info", "--format", "{{.OSType}}"}
	if name != "" {
		args = append([]string{"--context", name}, args...)
	}
	output, err := s.docker(ctx, args...)
	return strings.TrimSpace(string(output)), err
}

// upsertContext creates a Docker context for host, or repoints it if it exists.
func (s *setup) upsertContext(ctx context.Context, name, host string) error {
	endpoint := "host=" + host
	if _, err := s.docker(ctx, "context", "inspect", name); err == nil {
		if _, err := s.docker(ctx, "context", "update", name, "--docker", endpoint); err != nil {
			return fmt.Errorf("update Docker context %q: %w", name, err)
		}
	} else if _, err := s.docker(ctx, "context", "create", name, "--docker", endpoint); err != nil {
		return fmt.Errorf("create Docker context %q: %w", name, err)
	}
	return nil
}

func (s *setup) configureLinuxContext(ctx context.Context) error {
	if err := s.upsertContext(ctx, s.ContextName, fmt.Sprintf("tcp://127.0.0.1:%d", s.Port)); err != nil {
		return err
	}
	// WSL localhost forwarding is the part most likely to be disabled, so prove the
	// engine is reachable from Windows rather than assuming it.
	osType, err := s.waitForOS(ctx, s.ContextName, "linux", linuxReadyTimeout)
	if err != nil {
		return fmt.Errorf("Linux engine is not reachable from Windows at 127.0.0.1:%d (last result %q): %w\n"+
			"Check that WSL localhost forwarding is not disabled (`localhostForwarding=false` in .wslconfig)", s.Port, osType, err)
	}
	s.say("Docker context %q reaches the WSL Linux engine.", s.ContextName)
	return nil
}

func (s *setup) waitForOS(ctx context.Context, name, want string, timeout time.Duration) (string, error) {
	deadline := time.Now().Add(timeout)
	for {
		osType, err := s.engineOS(ctx, name)
		if err == nil && osType == want {
			return osType, nil
		}
		if err == nil {
			err = fmt.Errorf("engine serves %q containers, want %q", osType, want)
		}
		if time.Now().After(deadline) || ctx.Err() != nil {
			return osType, err
		}
		select {
		case <-ctx.Done():
			return osType, ctx.Err()
		case <-time.After(pollInterval):
		}
	}
}

func (s *setup) ensureWindowsEngine(ctx context.Context) error {
	if osType, err := s.engineOS(ctx, WindowsContextName); err == nil && osType == "windows" {
		s.say("Docker Desktop is already serving Windows containers.")
		return nil
	}
	if err := s.require("Switch Docker Desktop to Windows containers? (Linux builds use the WSL engine, so this does not affect them.)",
		"Docker Desktop must serve Windows containers for Windows stages; switch it from its tray menu"); err != nil {
		return err
	}
	cli := dockerDesktopCLI()
	if cli == "" {
		return errors.New("DockerCli.exe was not found; install Docker Desktop or switch it to Windows containers from its tray menu")
	}
	s.say("Switching Docker Desktop to Windows containers...")
	if _, err := s.Runner.Run(ctx, "", cli, "-SwitchWindowsEngine"); err != nil {
		return fmt.Errorf("switch Docker Desktop to Windows containers: %w", err)
	}
	if osType, err := s.waitForOS(ctx, WindowsContextName, "windows", windowsEngineTimeout); err != nil {
		return fmt.Errorf("Docker Desktop did not start serving Windows containers (last result %q): %w\n"+
			"Windows containers need the Windows 'Containers' feature; enable it and reboot if Docker Desktop reports it missing", osType, err)
	}
	return nil
}

func dockerDesktopCLI() string {
	// DockerCli.exe sits beside Docker Desktop.exe, whether Desktop was installed
	// for all users or just this one.
	if exe := execution.DockerDesktopExecutable(); exe != "" {
		cli := filepath.Join(filepath.Dir(exe), "DockerCli.exe")
		if _, err := os.Stat(cli); err == nil {
			return cli
		}
	}
	for _, root := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramW6432")} {
		if root == "" {
			continue
		}
		path := filepath.Join(root, "Docker", "Docker", "DockerCli.exe")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}
