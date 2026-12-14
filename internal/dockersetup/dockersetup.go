// Package dockersetup prepares a Windows host to run Linux and Windows
// container stages at the same time.
//
// Docker Desktop serves one container OS at a time, so Windows containers stay
// on Docker Desktop and Linux containers move to a Docker Engine inside WSL 2
// that listens on a loopback TCP port. Setup is idempotent: every step detects
// its current state and only acts when something is missing.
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

	"cicd/internal/product"
)

const (
	DefaultContextName    = product.DockerContext
	DefaultPort           = 2375
	WindowsContextName    = "desktop-windows"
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
	In          io.Reader
	Out         io.Writer
	Runner      Runner
	Docker      string // Docker CLI executable; defaults to "docker".
	GOOS        string // Defaults to runtime GOOS; set by tests.
}

func goos() string { return runtime.GOOS }

type Result struct {
	Distro         string
	LinuxContext   string
	WindowsContext string
}

type setup struct {
	Options
	input *bufio.Reader
}

// Setup makes a Linux engine (WSL) and a Windows engine (Docker Desktop) reachable
// side by side and returns the context names to save in the workspace config.
func Setup(ctx context.Context, options Options) (Result, error) {
	s := setup{Options: options}
	if s.GOOS == "" {
		s.GOOS = goos()
	}
	if s.GOOS != "windows" {
		return Result{}, errors.New("setup docker is only needed on Windows hosts; on other hosts run a Docker daemon for the container OS you build")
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
	s.input = bufio.NewReader(s.In)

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
	if err := s.ensureWindowsEngine(ctx); err != nil {
		return Result{}, err
	}
	s.say("Done. Linux stages use context %q (WSL) and Windows stages use %q (Docker Desktop).", s.ContextName, WindowsContextName)
	return Result{Distro: distro, LinuxContext: s.ContextName, WindowsContext: WindowsContextName}, nil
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
		distros = append(distros, distroInfo{name: fields[0], version: fields[2], isDflt: isDefault})
	}
	return distros
}

func (s *setup) selectDistro(ctx context.Context) (string, error) {
	output, err := s.Runner.Run(ctx, "", "wsl.exe", "--list", "--verbose")
	if err != nil {
		return "", fmt.Errorf("WSL is unavailable: %w\nInstall it from an administrator prompt with `wsl --install`, then retry", err)
	}
	var candidates []distroInfo
	for _, distro := range parseDistros(string(output)) {
		if strings.HasPrefix(distro.name, "docker-desktop") || distro.version != "2" {
			continue
		}
		if s.Distro != "" {
			if strings.EqualFold(distro.name, s.Distro) {
				return distro.name, nil
			}
			continue
		}
		candidates = append(candidates, distro)
	}
	if s.Distro != "" {
		return "", fmt.Errorf("WSL 2 distro %q was not found; run `wsl --list --verbose` to see installed distros", s.Distro)
	}
	for _, distro := range candidates {
		if distro.isDflt {
			return distro.name, nil
		}
	}
	if len(candidates) > 0 {
		return candidates[0].name, nil
	}
	return "", errors.New("no WSL 2 Linux distro is installed; run `wsl --install -d Ubuntu`, then retry")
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
dropin=/etc/systemd/system/docker.service.d/cicd-tcp.conf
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

func (s *setup) wsl(ctx context.Context, distro, script string, args ...string) ([]byte, error) {
	command := append([]string{"-d", distro, "-u", "root", "--", "bash", "-s", "--"}, args...)
	return s.Runner.Run(ctx, strings.ReplaceAll(script, "\r", ""), "wsl.exe", command...)
}

func (s *setup) probe(ctx context.Context, distro string) (probe, error) {
	output, err := s.wsl(ctx, distro, probeScript, strconv.Itoa(s.Port))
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

func (s *setup) engineOS(ctx context.Context, name string) (string, error) {
	output, err := s.docker(ctx, "--context", name, "info", "--format", "{{.OSType}}")
	return strings.TrimSpace(string(output)), err
}

func (s *setup) configureLinuxContext(ctx context.Context) error {
	host := fmt.Sprintf("host=tcp://127.0.0.1:%d", s.Port)
	if _, err := s.docker(ctx, "context", "inspect", s.ContextName); err == nil {
		if _, err := s.docker(ctx, "context", "update", s.ContextName, "--docker", host); err != nil {
			return fmt.Errorf("update Docker context %q: %w", s.ContextName, err)
		}
	} else if _, err := s.docker(ctx, "context", "create", s.ContextName, "--docker", host); err != nil {
		return fmt.Errorf("create Docker context %q: %w", s.ContextName, err)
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
