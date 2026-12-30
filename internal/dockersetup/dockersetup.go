// Package dockersetup checks that a host can run container stages, creates the
// Docker contexts that reach its engines, and diagnoses what is installed.
//
// Setup uses what already works: first the contexts in the settings, then any
// context that answers. Only for a container OS that has neither does it arrange
// an engine. A Windows host can run Linux and Windows containers at the same
// time, but Docker Desktop serves only one container OS at a time. So setup then
// puts Linux containers on a Docker Engine inside WSL 2 that listens on a
// loopback TCP port, and Windows containers on a second engine: Docker Desktop's
// when it is installed, otherwise a Docker Engine for Windows installed as a
// service. A Linux host runs Linux containers only, on its own Docker Engine.
//
// Installing and configuring engines is not done here. The scripts in the
// scripts directory do that, and setup prints the exact command when something
// is missing, so this program never installs software or elevates itself. What
// setup itself changes is limited to Docker contexts, the saved settings, and
// switching Docker Desktop to Windows containers (behind a prompt). Setup is
// idempotent: every step detects its current state and only acts when needed.
package dockersetup

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"time"

	"app/internal/config"
	"app/internal/execution"
	"app/internal/product"
)

const (
	// The contexts setup creates are named after what they run. The names are
	// general, so setup never changes a context that already has one of them.
	linuxContextName     = "linux"
	windowsContextName   = "windows"
	DefaultPort          = 2375
	desktopContextName   = "desktop-windows" // Docker Desktop's Windows engine context.
	nativePipe           = "npipe:////./pipe/" + product.Name + "_engine"
	windowsScript        = `scripts\setup-docker.ps1`
	linuxScript          = "scripts/setup-docker.sh"
	wslScript            = `scripts\setup-docker-wsl.ps1`
	pollInterval         = 2 * time.Second
	linuxReadyTimeout    = 30 * time.Second
	windowsEngineTimeout = 3 * time.Minute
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
	// Naming any of these three asks for a Linux engine in WSL, also when
	// another one already works.
	Distro      string // WSL distro to use; empty selects the default WSL 2 distro.
	ContextName string // Docker context for the Linux engine; empty reuses or creates one.
	Port        int    // Loopback TCP port the WSL engine listens on; 0 is DefaultPort.
	// Current is the Docker part of the saved settings.
	Current config.DockerConfig
	// Engines finds the engines that a build would use with those settings.
	// Without it, setup looks for none and arranges its own.
	Engines Engines
	Yes     bool // Skip confirmation prompts.
	// Engine picks the Windows engine: "" or "auto" uses one that works, then the installed native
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

	// How long, and how often, to re-check a distro whose engine is installed but
	// not yet listening: probing a stopped distro boots it, and Docker can still be
	// starting. Zero means linuxReadyTimeout and pollInterval.
	ReadyWait time.Duration
	PollEvery time.Duration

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
	// These say that a context came from the settings, which stay as they are.
	KeptLinux, KeptWindows bool
	// Pending is a step setup could not do itself (it needs Administrator
	// rights). The rest of the result is still valid and should be saved.
	Pending string
}

type setup struct {
	Options
	input    *bufio.Reader
	forceWSL bool // the caller described the Linux engine to use
}

// Setup arranges the engines this host needs and returns the context names to
// save in the workspace config.
func Setup(ctx context.Context, options Options) (Result, error) {
	s := setup{Options: options}
	if s.GOOS == "" {
		s.GOOS = goos()
	}
	s.forceWSL = s.Distro != "" || s.ContextName != "" || s.Port != 0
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
		cli, err := s.findDockerCLI()
		if err != nil {
			return Result{}, err
		}
		s.Docker = cli
	}
	var result Result
	desktopRunsLinux, err := s.arrangeLinux(ctx, &result)
	if err != nil {
		return Result{}, err
	}
	if s.LinuxOnly {
		// No Windows engine was arranged, so there is no engine mode to record.
		s.say("Done. Linux stages use context %q. Windows stages were skipped (--linux-only).", result.LinuxContext)
		return result, nil
	}
	if err := s.arrangeWindows(ctx, &result, engine, desktopRunsLinux); err != nil {
		return Result{}, err
	}
	if result.Pending != "" {
		s.say("Done for Linux stages (context %q). Windows stages are not ready.", result.LinuxContext)
		return result, nil
	}
	s.say("Done. Linux stages use context %q and Windows stages use %q.", result.LinuxContext, result.WindowsContext)
	return result, nil
}

// arrangeLinux fills in the Linux engine: the one in the settings, one that
// works, or the engine in WSL. It reports whether that is Docker Desktop's, which
// then cannot run Windows containers.
func (s *setup) arrangeLinux(ctx context.Context, result *Result) (desktop bool, err error) {
	name := s.ContextName
	if s.Engines != nil && !s.forceWSL {
		found := s.Engines.ResolveEngine(ctx, "linux")
		if found.Err == "" {
			result.LinuxContext, result.Distro, result.KeptLinux = found.Engine.Name, found.Distro, found.Configured
			s.say("Linux engine: Docker context %q (%s) works; it is used as it is.", found.Engine.Name, found.Why)
			return found.Desktop, nil
		}
		if found.Configured {
			configured := s.Current.Contexts["linux"]
			host, exists := s.contextHost(ctx, configured)
			port, loopback := loopbackPort(host)
			switch {
			case !exists:
				s.say("Docker context %q in docker.contexts.linux does not exist; it is replaced.", configured)
			case loopback:
				// WSL stops an idle distro with its engine; checking it starts both.
				name, s.Port, result.KeptLinux = configured, port, true
				if s.Distro == "" {
					s.Distro = s.Current.WSLDistro
				}
			default:
				return false, configuredProblem("linux", configured, found.Err)
			}
		}
	}
	if result.Distro, err = s.selectDistro(ctx); err != nil {
		return false, err
	}
	s.say("Linux engine: WSL distro %q", result.Distro)
	if err := s.checkWSLEngine(ctx, result.Distro); err != nil {
		return false, err
	}
	host := fmt.Sprintf("tcp://127.0.0.1:%d", s.Port)
	if result.LinuxContext, err = s.ensureContext(ctx, name, linuxContextName, host); err != nil {
		return false, err
	}
	return false, s.checkLinuxContext(ctx, result.LinuxContext)
}

// arrangeWindows fills in the Windows engine. What setup cannot do is left in
// result.Pending, because the Linux engine is ready by then.
func (s *setup) arrangeWindows(ctx context.Context, result *Result, engine string, desktopRunsLinux bool) error {
	name := ""
	if s.Engines != nil && (s.Engine == "" || s.Engine == "auto") {
		found := s.Engines.ResolveEngine(ctx, "windows")
		if found.Err == "" {
			result.WindowsContext, result.KeptWindows = found.Engine.Name, found.Configured
			if result.Engine = s.engineBehind(found.Engine.Host); found.Configured {
				result.Engine = s.Current.Engine
			}
			s.say("Windows engine: Docker context %q (%s) works; it is used as it is.", found.Engine.Name, found.Why)
			return nil
		}
		if found.Configured {
			configured := s.Current.Contexts["windows"]
			host, exists := s.contextHost(ctx, configured)
			switch {
			case !exists:
				s.say("Docker context %q in docker.contexts.windows does not exist; it is replaced.", configured)
			case host == nativePipe:
				engine, name = config.EngineNative, configured
			case configured == desktopContextName && s.DesktopInstalled():
				engine, name = config.EngineDesktop, configured
			default:
				result.WindowsContext, result.KeptWindows, result.Engine = configured, true, s.Current.Engine
				result.Pending = configuredProblem("windows", configured, found.Err).Error()
				return nil
			}
		}
	}
	if engine == config.EngineDesktop {
		if desktopRunsLinux {
			if name != "" {
				result.WindowsContext, result.KeptWindows, result.Engine = name, true, s.Current.Engine
			}
			result.Pending = fmt.Sprintf("Docker Desktop runs your Linux containers (context %q) and cannot run Windows containers at the same time, so setup leaves it as it is. "+
				"Windows stages need a second engine. Either:\n\n"+
				"  - install the Windows engine, in an Administrator PowerShell from the source checkout:\n\n"+
				"        powershell -ExecutionPolicy Bypass -File %s\n\n"+
				"    then run `%s setup docker` again; or\n"+
				"  - run `%s setup docker --distro <name>`, which moves Linux stages to an engine in that WSL distro and then switches Docker Desktop to Windows containers.\n\n"+
				"If you only build Linux stages, run `%s setup docker --linux-only` instead", result.LinuxContext, windowsScript, product.Name, product.Name, product.Name)
			return nil
		}
		s.say("Windows engine: Docker Desktop (installed).")
		if err := s.ensureWindowsEngine(ctx); err != nil {
			return err
		}
		result.Engine, result.WindowsContext = config.EngineDesktop, desktopContextName
		return nil
	}

	s.say("Windows engine: a Docker Engine for Windows, without Docker Desktop.")
	name, err := s.ensureContext(ctx, name, windowsContextName, nativePipe)
	if err != nil {
		return err
	}
	result.Engine, result.WindowsContext = config.EngineNative, name
	if osType, err := s.engineOS(ctx, name); err != nil || osType != "windows" {
		result.Pending = fmt.Sprintf("The Windows engine is not running yet. In an Administrator PowerShell, from the source checkout, run:\n\n"+
			"    powershell -ExecutionPolicy Bypass -File %s\n\n"+
			"It enables the Windows container features (a reboot may be needed), installs the engine as a service and lets your user reach it. "+
			"After it finishes, sign out and back in, then run `%s setup docker` again to confirm. "+
			"If you only build Linux stages, run `%s setup docker --linux-only` instead", windowsScript, product.Name, product.Name)
	}
	return nil
}

// engineBehind says which kind of Windows engine an endpoint is, so that the
// runner starts the right one; "" is one that setup does not know.
func (s *setup) engineBehind(host string) string {
	switch {
	case host == nativePipe:
		return config.EngineNative
	case s.DesktopInstalled() && (strings.Contains(host, "dockerDesktop") || strings.HasSuffix(host, "/docker_engine")):
		return config.EngineDesktop
	}
	return ""
}

func configuredProblem(targetOS, name, problem string) error {
	return fmt.Errorf("docker.contexts.%s in the settings names Docker context %q, which does not work: %s\n"+
		"Start or fix that engine, or remove docker.contexts.%s to let setup find another, then run `%s setup docker` again",
		targetOS, name, problem, targetOS, product.Name)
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
	s.say("Linux host: this machine runs Linux containers only. Windows stages need a Windows host.")
	if s.Engine != "" && s.Engine != "auto" {
		return Result{}, fmt.Errorf("--engine %s only applies to Windows hosts", s.Engine)
	}
	if s.Engines != nil {
		found := s.Engines.ResolveEngine(ctx, "linux")
		if found.Err == "" {
			s.say("Linux stages use Docker context %q (%s), which works. Nothing to change.", found.Engine.Name, found.Why)
			return Result{}, nil
		}
		if found.Configured {
			return Result{}, configuredProblem("linux", s.Current.Contexts["linux"], found.Err)
		}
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
case "$docker_path" in /mnt/*) docker_path="" ;; esac
printf 'docker=%s\n' "${docker_path:-none}"
resolved=$([ -n "$docker_path" ] && readlink -f "$docker_path" || true)
case "$resolved" in *docker-desktop*) echo desktop_integration=yes ;; *) echo desktop_integration=no ;; esac
printf 'daemon_hosts=%s\n' "$(grep -qs '"hosts"' /etc/docker/daemon.json && echo yes || echo no)"
printf 'listening=%s\n' "$(ss -ltn 2>/dev/null | grep -q "127.0.0.1:$1 " && echo yes || echo no)"
`

type probe map[string]string

// hostsConflict says that daemon.json sets "hosts" without giving the engine the
// listener it needs. The setup script cannot add one beside that key. A listener
// that is already there, however it was made, is no conflict.
func (p probe) hostsConflict() bool {
	return p["daemon_hosts"] == "yes" && p["listening"] != "yes"
}

// inDistro runs a script as root in a WSL distro, starting the distro if it is stopped.
func inDistro(ctx context.Context, runner Runner, distro, script string, args ...string) ([]byte, error) {
	command := append([]string{"-d", distro, "-u", "root", "--", "bash", "-s", "--"}, args...)
	return runner.Run(ctx, strings.ReplaceAll(script, "\r", ""), "wsl.exe", command...)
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

// checkWSLEngine reads the distro's Docker state and does nothing else. Making
// it ready (installing Docker, turning on systemd, opening the loopback port) is
// done by scripts\setup-docker-wsl.ps1, which this prints the command for.
func (s *setup) checkWSLEngine(ctx context.Context, distro string) error {
	facts, err := s.probe(ctx, distro)
	if err != nil {
		return err
	}
	// These are conflicts to resolve by choice, not steps the script can finish.
	if facts["desktop_integration"] == "yes" {
		return fmt.Errorf("Docker Desktop WSL integration is enabled for %q and provides its own docker command there; "+
			"turn it off under Docker Desktop > Settings > Resources > WSL integration, or choose another distro with --distro", distro)
	}
	if facts["listening"] != "yes" && facts["systemd"] == "yes" && facts["docker"] != "none" {
		facts = s.waitForListener(ctx, distro, facts)
	}
	// Only after the wait: the listener may be the one that "hosts" itself makes.
	if facts.hostsConflict() {
		return fmt.Errorf("/etc/docker/daemon.json in WSL distro %q sets \"hosts\", but Docker Engine is not listening on 127.0.0.1:%d. Either:\n\n"+
			"  - make your own configuration work: \"hosts\" must include \"tcp://127.0.0.1:%d\", and Docker must be running "+
			"(it does not start when its systemd unit also passes -H); or\n"+
			"  - remove \"hosts\" and let the script add the listener, from the source checkout:\n\n"+
			"        powershell -ExecutionPolicy Bypass -File %s -Distro %q -Port %d\n\n"+
			"then run `%s setup docker` again",
			distro, s.Port, s.Port, wslScript, distro, s.Port, product.Name)
	}
	var missing []string
	if facts["systemd"] != "yes" {
		missing = append(missing, "systemd is not running in the distro")
	}
	if facts["docker"] == "none" {
		missing = append(missing, "Docker Engine is not installed in the distro")
	}
	if facts["listening"] != "yes" {
		missing = append(missing, fmt.Sprintf("Docker Engine is not listening on 127.0.0.1:%d", s.Port))
	}
	if len(missing) > 0 {
		return fmt.Errorf("the Linux engine in WSL distro %q is not ready:\n  - %s\n\n"+
			"Set it up from the source checkout (no Administrator rights needed):\n\n"+
			"    powershell -ExecutionPolicy Bypass -File %s -Distro %q -Port %d\n\n"+
			"then run `%s setup docker` again",
			distro, strings.Join(missing, "\n  - "), wslScript, distro, s.Port, product.Name)
	}
	s.say("Linux engine in %q is installed and listening on 127.0.0.1:%d.", distro, s.Port)
	return nil
}

// waitForListener re-reads a distro whose Docker is installed but not listening
// yet, which is normal in the first seconds after the distro boots. It returns
// the first reading that shows the listener, or the last reading when time runs out.
func (s *setup) waitForListener(ctx context.Context, distro string, facts probe) probe {
	wait, every := s.ReadyWait, s.PollEvery
	if wait == 0 {
		wait = linuxReadyTimeout
	}
	if every == 0 {
		every = pollInterval
	}
	deadline := time.Now().Add(wait)
	for time.Now().Before(deadline) && ctx.Err() == nil {
		select {
		case <-ctx.Done():
			return facts
		case <-time.After(every):
		}
		next, err := s.probe(ctx, distro)
		if err != nil {
			return facts
		}
		facts = next
		if facts["listening"] == "yes" {
			break
		}
	}
	return facts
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

// contextHost returns the endpoint of a Docker context, if there is such a context.
func (s *setup) contextHost(ctx context.Context, name string) (host string, exists bool) {
	output, err := s.docker(ctx, "context", "inspect", name, "--format", "{{.Endpoints.docker.Host}}")
	return strings.TrimSpace(string(output)), err == nil
}

// loopbackPort returns the port of an engine that this machine serves over TCP.
func loopbackPort(host string) (int, bool) {
	endpoint, err := url.Parse(host)
	if err != nil || endpoint.Scheme != "tcp" {
		return 0, false
	}
	ip := net.ParseIP(endpoint.Hostname())
	port, err := strconv.Atoi(endpoint.Port())
	return port, err == nil && (endpoint.Hostname() == "localhost" || (ip != nil && ip.IsLoopback()))
}

func sameEndpoint(a, b string) bool {
	portA, loopbackA := loopbackPort(a)
	portB, loopbackB := loopbackPort(b)
	return a == b || (loopbackA && loopbackB && portA == portB)
}

// ensureContext returns a Docker context for host: the one named, or else any
// that exists, or else a new one. It never changes an existing context, because
// it may be someone's own.
func (s *setup) ensureContext(ctx context.Context, name, newName, host string) (string, error) {
	if name == "" {
		if output, err := s.docker(ctx, "context", "ls", "--format", "{{.Name}}"); err == nil {
			names := strings.Fields(string(output))
			sort.Strings(names)
			for _, existing := range names {
				if existingHost, ok := s.contextHost(ctx, existing); ok && sameEndpoint(existingHost, host) {
					return existing, nil
				}
			}
		}
		name = newName
	}
	if existingHost, ok := s.contextHost(ctx, name); ok {
		if sameEndpoint(existingHost, host) {
			return name, nil
		}
		return "", fmt.Errorf("a Docker context named %q already exists and points to %s, not %s; setup does not change it.\n"+
			"If you do not need it, remove it with `docker context rm %s`. Otherwise create one with another name, "+
			"`docker context create <name> --docker host=%s`, and run `%s setup docker` again", name, existingHost, host, name, host, product.Name)
	}
	if _, err := s.docker(ctx, "context", "create", name, "--docker", "host="+host); err != nil {
		return "", fmt.Errorf("create Docker context %q: %w", name, err)
	}
	s.say("Created Docker context %q for %s.", name, host)
	return name, nil
}

func (s *setup) checkLinuxContext(ctx context.Context, name string) error {
	// WSL localhost forwarding is the part most likely to be disabled, so prove the
	// engine is reachable from Windows rather than assuming it.
	osType, err := s.waitForOS(ctx, name, "linux", linuxReadyTimeout)
	if err != nil {
		return fmt.Errorf("Linux engine is not reachable from Windows at 127.0.0.1:%d (last result %q): %w\n"+
			"Check that WSL localhost forwarding is not disabled (`localhostForwarding=false` in .wslconfig)", s.Port, osType, err)
	}
	s.say("Docker context %q reaches the WSL Linux engine.", name)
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
	if osType, err := s.engineOS(ctx, desktopContextName); err == nil && osType == "windows" {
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
	if osType, err := s.waitForOS(ctx, desktopContextName, "windows", windowsEngineTimeout); err != nil {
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
