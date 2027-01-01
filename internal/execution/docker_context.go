package execution

import (
	"context"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/product"
)

const (
	dockerStartupInterval = time.Second
	dockerContextTimeout  = 5 * time.Second
	// A build that finds its engine down may try to start it again after this
	// long, so a later retry works without restarting the service.
	dockerStartRetryAfter = time.Minute
)

type dockerEngineContext struct {
	name string
	host string
	os   string // container OS this engine was chosen for; "" when it was only discovered
	why  string // how it was chosen; "" when it is only a guess, because none works
}

type dockerStartAttempt struct {
	at        time.Time
	done      chan struct{} // closed when the engine answers or the attempt ends
	err       error         // set before done is closed
	abandoned bool          // the caller that made it was canceled; set before done is closed
}

type dockerPlatform struct {
	cli      *DockerCLI
	platform string
	// workspace is where the container has the stage's files; empty means the
	// platform's usual directory.
	workspace string
}

var (
	_ build.Docker          = dockerPlatform{}
	_ build.WorkspacePlacer = dockerPlatform{}
)

// WithWorkspace returns this engine with stages' files at another directory.
func (d dockerPlatform) WithWorkspace(directory string) (build.Docker, error) {
	d.workspace = directory
	return d, nil
}

func (d dockerPlatform) workspacePath() string {
	if d.workspace != "" {
		return d.workspace
	}
	return dockerWorkspacePath(d.platform)
}

func (d *DockerCLI) ForPlatform(platform string) build.Docker {
	return dockerPlatform{cli: d, platform: platform}
}

func (d dockerPlatform) CheckBuildReadiness(ctx context.Context) error {
	return d.cli.checkPlatformReady(ctx, d.platform)
}

func (d dockerPlatform) ImageExists(ctx context.Context, image string) (bool, error) {
	// "image ls" prints nothing for a missing image, so an error is a real one.
	output, err := d.cli.runForPlatform(ctx, d.platform, "image", "ls", "--quiet", image)
	if err != nil {
		return false, fmt.Errorf("check local Docker images for %s: %w", image, err)
	}
	return strings.TrimSpace(string(output)) != "", nil
}

func (d dockerPlatform) Build(ctx context.Context, contextDir, dockerfile, image string, labels, args map[string]string, live io.Writer) (string, error) {
	if err := d.CheckBuildReadiness(ctx); err != nil {
		return "", err
	}
	command := []string{"build"}
	if d.platform != "" {
		command = append(command, "--platform", d.platform)
	}
	command = append(command, "--tag", image)
	keys := make([]string, 0, len(labels))
	for key := range labels {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		command = append(command, "--label", key+"="+labels[key])
	}
	for _, name := range slices.Sorted(maps.Keys(args)) {
		command = append(command, "--build-arg", name+"="+args[name])
	}
	command = append(command, "--file", dockerfile, contextDir)
	output, err := d.cli.runForPlatformWith(ctx, d.platform, runOptions{env: builderEnv(d.platform), live: live}, command...)
	if err != nil {
		return string(output), fmt.Errorf("docker build: %w", err)
	}
	return string(output), nil
}

// builderEnv keeps Windows images on Docker's legacy builder, whatever the
// environment says. BuildKit is only experimental for Windows containers, and
// has been seen to crash a Windows engine. Linux needs nothing: Docker uses
// BuildKit there by itself, and warns in the build's output if Buildx is missing.
func builderEnv(platform string) []string {
	if strings.HasPrefix(platform, "windows/") {
		return []string{"DOCKER_BUILDKIT=0"}
	}
	return nil
}

func (d dockerPlatform) Tag(ctx context.Context, image, reference string) error {
	if _, err := d.cli.runForPlatform(ctx, d.platform, "image", "tag", image, reference); err != nil {
		return fmt.Errorf("docker image tag: %w", err)
	}
	return nil
}

// Push sends an image to the registry its reference names. Without a login it
// uses the host's own Docker configuration. With one, the login lives only in a
// private temporary Docker config directory for this push, so it never reaches
// the user's ~/.docker/config.json, a command line or a credential helper; the
// engine is then addressed by its host, because contexts live in the config
// directory that was replaced.
func (d dockerPlatform) Push(ctx context.Context, image string, login *build.RegistryLogin) (_ string, err error) {
	if login == nil {
		output, err := d.cli.runForPlatform(ctx, d.platform, "push", image)
		if err != nil {
			return string(output), fmt.Errorf("docker push: %w", err)
		}
		return string(output), nil
	}
	if login.Server == "" || login.Username == "" || login.Password == "" {
		return "", fmt.Errorf("a registry login needs a server, a username and a password")
	}
	targetOS, err := dockerPlatformOS(d.platform)
	if err != nil {
		return "", err
	}
	engine, err := d.cli.contextForPlatform(ctx, targetOS)
	if err != nil {
		return "", err
	}
	config, err := os.MkdirTemp("", product.Name+"-docker-")
	if err != nil {
		return "", fmt.Errorf("create a private Docker config directory: %w", err)
	}
	defer func() {
		if removeErr := os.RemoveAll(config); removeErr != nil && err == nil {
			err = fmt.Errorf("remove the temporary Docker config directory %s, which holds a registry login: %w", config, removeErr)
		}
	}()
	// This is the file `docker login` writes when no credential helper is set.
	document, err := json.Marshal(map[string]any{"auths": map[string]any{
		registryAuthKey(login.Server): map[string]string{"auth": base64.StdEncoding.EncodeToString([]byte(login.Username + ":" + login.Password))},
	}})
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(filepath.Join(config, "config.json"), document, 0o600); err != nil {
		return "", fmt.Errorf("write the temporary Docker config: %w", err)
	}
	output, runErr := d.cli.runWith(ctx, runOptions{}, "--config", config, "--host", engine.host, "push", image)
	if runErr != nil {
		return string(output), fmt.Errorf("docker push: %w", runErr)
	}
	return string(output), nil
}

// registryAuthKey is the name Docker files a login under: the host, except for
// Docker Hub, which it files under its index URL.
func registryAuthKey(server string) string {
	switch strings.ToLower(server) {
	case "docker.io", "index.docker.io", "registry-1.docker.io":
		return "https://index.docker.io/v1/"
	}
	return server
}

// Start mounts the host directories into the container, which is why only
// engines on this machine are supported.
func (d dockerPlatform) Start(ctx context.Context, image, source, inbox string) (string, error) {
	workspace := d.workspacePath()
	inboxTarget := build.InboxRoot(d.platform)
	entrypoint, keepAlive := "sh", []string{"-c", "while :; do sleep 3600; done"}
	if strings.HasPrefix(d.platform, "windows/") {
		entrypoint, keepAlive = "cmd.exe", []string{"/S", "/C", "ping -t 127.0.0.1 >NUL"}
	}
	if strings.Contains(image, "@sha256:") {
		if err := d.pullMissing(ctx, image); err != nil {
			return "", err
		}
	}
	workspaceMount, err := d.bindMount(ctx, source, workspace)
	if err != nil {
		return "", err
	}
	inboxMount, err := d.bindMount(ctx, inbox, inboxTarget)
	if err != nil {
		return "", err
	}
	args := []string{"run", "--detach", "--rm",
		"--mount", workspaceMount, "--mount", inboxMount + ",readonly",
		// Mounted files belong to the host user, which Git otherwise rejects
		// as "dubious ownership". The container only holds this build.
		"--env", "GIT_CONFIG_COUNT=1", "--env", "GIT_CONFIG_KEY_0=safe.directory", "--env", "GIT_CONFIG_VALUE_0=*",
		"--workdir", workspace, "--entrypoint", entrypoint, image}
	output, err := d.cli.runForPlatform(ctx, d.platform, append(args, keepAlive...)...)
	if err != nil {
		hint := ""
		if targetOS, osErr := dockerPlatformOS(d.platform); osErr == nil {
			if engine, engineErr := d.cli.contextForPlatform(ctx, targetOS); engineErr == nil {
				hint = d.cli.unknownDistroHint(engine)
			}
		}
		return "", fmt.Errorf("start stage container: %w%s", err, hint)
	}
	containerID := strings.TrimSpace(string(output))
	if containerID == "" {
		return "", fmt.Errorf("start stage container: Docker returned no container ID")
	}
	return containerID, nil
}

var _ build.StageLocator = dockerPlatform{}

// Locate implements build.StageLocator.
func (d dockerPlatform) Locate(ctx context.Context, container string) (build.StageHost, error) {
	targetOS, err := dockerPlatformOS(d.platform)
	if err != nil {
		return build.StageHost{}, err
	}
	engine, err := d.cli.contextForPlatform(ctx, targetOS)
	if err != nil {
		return build.StageHost{}, err
	}
	// As short as `docker ps` shows it.
	host := build.StageHost{DockerContext: engine.name, Container: container[:min(len(container), 12)]}
	host.Machine, err = d.cli.machineOf(ctx, engine)
	return host, err
}

// dockerDesktopMachine is what Docker Desktop calls the virtual machine of its
// Linux engine, on every computer.
const dockerDesktopMachine = "docker-desktop"

// machineOf returns the host name of the machine an engine runs on. The engine
// says it, because this program may be in a container with a name of its own.
func (d *DockerCLI) machineOf(ctx context.Context, engine dockerEngineContext) (string, error) {
	d.machinesMu.Lock()
	known := d.machines[engine.name]
	d.machinesMu.Unlock()
	if known != "" {
		return known, nil
	}
	output, err := d.runInContext(ctx, engine.name, "info", "--format", "{{.Name}}")
	if err != nil {
		return "", fmt.Errorf("read the Docker engine's host name: %w", err)
	}
	machine := strings.TrimSpace(string(output))
	if machine == dockerDesktopMachine {
		hostname := d.hostname
		if hostname == nil {
			hostname = os.Hostname
		}
		if machine, err = hostname(); err != nil {
			return "", fmt.Errorf("read this machine's host name: %w", err)
		}
	}
	// Some Docker versions print why the engine did not answer and still exit
	// with success.
	if machine == "" || strings.ContainsAny(machine, " \r\n") {
		return "", fmt.Errorf("Docker context %q did not say its host name: %q", engine.name, machine)
	}
	d.machinesMu.Lock()
	defer d.machinesMu.Unlock()
	if d.machines == nil {
		d.machines = make(map[string]string)
	}
	d.machines[engine.name] = machine
	return machine, nil
}

// pullMissing pulls an image pinned by digest unless the engine has it. Left to
// "docker run", the pull's progress would be mixed with the container ID.
func (d dockerPlatform) pullMissing(ctx context.Context, image string) error {
	exists, err := d.ImageExists(ctx, image)
	if err != nil || exists {
		return err
	}
	if _, err := d.cli.runForPlatform(ctx, d.platform, "pull", "--platform", d.platform, image); err != nil {
		return fmt.Errorf("pull image %s: %w", image, err)
	}
	return nil
}

// bindMount builds a --mount value. The source is resolved on the machine that
// runs the daemon, so it is translated for an engine inside WSL.
func (d dockerPlatform) bindMount(ctx context.Context, source, target string) (string, error) {
	source, err := filepath.Abs(source)
	if err != nil {
		return "", fmt.Errorf("resolve mount source: %w", err)
	}
	targetOS, err := dockerPlatformOS(d.platform)
	if err != nil {
		return "", err
	}
	engine, err := d.cli.contextForPlatform(ctx, targetOS)
	if err != nil {
		return "", err
	}
	if distro := d.cli.findDistro(ctx, engine, targetOS); distro != "" {
		translate := d.cli.wslPath
		if translate == nil {
			translate = wslPath
		}
		if source, err = translate(ctx, distro, source); err != nil {
			return "", fmt.Errorf("translate mount source for WSL distro %q: %w", distro, err)
		}
	}
	// --mount takes one CSV record, so paths containing commas need quoting.
	var value strings.Builder
	writer := csv.NewWriter(&value)
	if err := writer.Write([]string{"type=bind", "source=" + source, "target=" + target}); err != nil {
		return "", err
	}
	writer.Flush()
	return strings.TrimSuffix(value.String(), "\n"), writer.Error()
}

func wslPath(ctx context.Context, distro, path string) (string, error) {
	command := exec.CommandContext(ctx, "wsl.exe", "-d", distro, "--exec", "wslpath", "-a", path)
	detachConsole(command)
	output, err := command.Output()
	if err != nil {
		return "", err
	}
	translated := strings.TrimSpace(string(output))
	if translated == "" {
		return "", fmt.Errorf("wslpath returned nothing for %q", path)
	}
	return translated, nil
}

// ReleaseWorkspace gives files written by a Linux container, which usually runs
// as root, the owner of the mounted directory. Windows hosts need no change.
// Using the owner as seen inside the container also suits rootless engines.
func (d dockerPlatform) ReleaseWorkspace(ctx context.Context, container string) error {
	if runtime.GOOS == "windows" || strings.HasPrefix(d.platform, "windows/") {
		return nil
	}
	_, err := d.cli.runForPlatform(ctx, d.platform, "exec", "--user", "0",
		"--workdir", d.workspacePath(), container,
		"sh", "-ec", `chown -R "$(stat -c %u:%g .)" .`)
	return err
}

// CollectOutbox has nothing to copy: the container wrote to the host source
// directory through the bind mount, so the caller reads it from there.
func (d dockerPlatform) CollectOutbox(context.Context, string, []string) (string, error) {
	return "", nil
}

func (d dockerPlatform) Exec(ctx context.Context, container, command string, live io.Writer) (string, error) {
	return d.ExecEnv(ctx, container, command, nil, live)
}

// ExecEnv runs the command with the given environment variables set for it.
// Only the variable names go on the docker command line (`-e NAME`); docker
// reads each value from its own environment, so values are not visible in a
// process listing.
func (d dockerPlatform) ExecEnv(ctx context.Context, container, command string, env map[string]string, live io.Writer) (string, error) {
	args := []string{"exec", "-i", "--workdir", d.workspacePath()}
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	sort.Strings(names)
	var process []string
	for _, name := range names {
		if strings.ContainsAny(name, "=\x00") || name == "" {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		args = append(args, "-e", name)
		process = append(process, name+"="+env[name])
	}
	args = append(args, container)
	if strings.HasPrefix(d.platform, "windows/") {
		args = append(args, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command", command)
	} else {
		args = append(args, "sh", "-ec", command)
	}
	output, err := d.cli.runForPlatformWith(ctx, d.platform, runOptions{env: process, live: live}, args...)
	if err != nil {
		return string(output), fmt.Errorf("execute command in stage container: %w", err)
	}
	return string(output), nil
}

func (d dockerPlatform) Remove(ctx context.Context, container string) error {
	if _, err := d.cli.runForPlatform(ctx, d.platform, "rm", "--force", container); err != nil {
		return fmt.Errorf("remove stage container %q: %w", container, err)
	}
	return nil
}

func (d *DockerCLI) checkPlatformReady(ctx context.Context, platform string) error {
	targetOS, err := dockerPlatformOS(platform)
	if err != nil {
		return err
	}
	err = d.checkOSReady(ctx, targetOS)
	if err != nil && ctx.Err() == nil && !d.Supports(targetOS) {
		return &build.PlatformUnsupportedError{Platform: platform, Err: err}
	}
	return err
}

// Supports reports whether this host could have an engine for a container OS,
// running or not. An engine that someone configured counts as one.
func (d *DockerCLI) Supports(targetOS string) bool {
	return d.hostLimitHint(targetOS) == "" || strings.TrimSpace(d.Contexts[targetOS]) != ""
}

func (d *DockerCLI) checkOSReady(ctx context.Context, targetOS string) error {
	engine, err := d.contextForPlatform(ctx, targetOS)
	inWSL := false
	if err != nil || engine.why == "" {
		// Nothing that runs serves it. An engine that WSL stopped comes before
		// the stopped current context, which may well serve another OS.
		stopped, found, searchErr := d.findInWSL(ctx, targetOS)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if found {
			engine, err, inWSL = stopped, nil, true
		} else if err != nil && searchErr != nil {
			err = fmt.Errorf("%w\n%w", err, searchErr)
		}
	}
	if err != nil {
		return err
	}
	if err := d.holdDistroOf(engine); err != nil {
		return err
	}
	serverOS, err := d.serverOS(ctx, engine)
	if err != nil && ctx.Err() == nil && strings.TrimSpace(d.Contexts[targetOS]) == "" {
		// Nobody asked for this engine, so one that works is better than
		// starting it again.
		if other, findErr := d.discover(ctx, targetOS); findErr == nil && other.why != "" {
			engine, serverOS, err = d.cacheResolvedContext(targetOS, other), targetOS, nil
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		d.forgetUnknownDistro(engine)
		readyOS, started, startErr := d.startEngine(ctx, engine, dockerStartRetryAfter)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if targetOS == "windows" && (startErr != nil || readyOS == "") {
			if service := d.stoppedDesktopService(ctx, engine); service != "" {
				return stoppedDesktopServiceError(service, errors.Join(err, startErr))
			}
		}
		if startErr != nil {
			return fmt.Errorf("Docker daemon for %s is unavailable: %w\n%s",
				targetOS, errors.Join(err, startErr), d.platformInstructions(targetOS, engine.name))
		}
		if !started && readyOS == "" {
			return fmt.Errorf("Docker daemon for %s is unavailable: %w\nAutomatic startup was already attempted; %s",
				targetOS, err, d.platformInstructions(targetOS, engine.name))
		}
		serverOS = readyOS
	}
	if serverOS != targetOS {
		d.forgetResolvedContext(targetOS)
		return fmt.Errorf("Docker context %q serves %s containers, but this stage requires %s; %s",
			engine.name, serverOS, targetOS, d.platformInstructions(targetOS, engine.name))
	}
	if inWSL {
		engine = d.cacheResolvedContext(targetOS, engine)
	}
	return d.keepWSLRunning(ctx, engine, serverOS)
}

// keepWSLRunning keeps the distro of an engine that answers running, and finds
// out which one that is when the settings do not say.
func (d *DockerCLI) keepWSLRunning(ctx context.Context, engine dockerEngineContext, serverOS string) error {
	d.tellDistro(engine, d.findDistro(ctx, engine, serverOS))
	return d.holdDistroOf(engine)
}

// holdDistroOf holds one process open in the distro that hosts the engine, if it
// is known. WSL stops an idle distro even while Docker is serving it over TCP,
// which would take the engine away between, or during, builds.
func (d *DockerCLI) holdDistroOf(engine dockerEngineContext) error {
	distro := d.engineDistro(engine)
	if distro == "" {
		return nil
	}
	d.holdMu.Lock()
	defer d.holdMu.Unlock()
	if held := d.held[distro]; held != nil {
		select {
		case <-held:
		default:
			return nil
		}
	}
	hold := d.holdDistro
	if hold == nil {
		hold = holdWSLDistro
	}
	held, err := hold(distro)
	if err != nil {
		return fmt.Errorf("keep WSL distro %q running: %w", distro, err)
	}
	if d.held == nil {
		d.held = make(map[string]<-chan struct{})
	}
	d.held[distro] = held
	return nil
}

// holdLinuxEngine keeps a discovered Linux engine in WSL up while another engine
// is what makes an idle worker ready. Otherwise WSL would stop it before a build
// needs it, and a stopped engine cannot be discovered. It also makes the choice
// known when the worker starts.
func (d *DockerCLI) holdLinuxEngine(ctx context.Context) error {
	if strings.TrimSpace(d.Contexts["linux"]) != "" {
		return nil
	}
	d.contextsMu.Lock()
	due := d.timeNow().Sub(d.lookedAt) >= dockerStartRetryAfter
	if due {
		d.lookedAt = d.timeNow()
	}
	d.contextsMu.Unlock()
	if !due {
		return nil
	}
	engine, err := d.contextForPlatform(ctx, "linux")
	if err != nil || engine.why == "" {
		return nil // A build that needs it says what is wrong.
	}
	if _, err := d.serverOS(ctx, engine); err != nil {
		return nil
	}
	return d.keepWSLRunning(ctx, engine, "linux")
}

func (d *DockerCLI) timeNow() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

func holdWSLDistro(distro string) (<-chan struct{}, error) {
	command := exec.Command("wsl.exe", "-d", distro, "--exec", "cat")
	detachConsole(command)
	// cat runs until its input closes, which happens however this process ends,
	// so the distro is never held after the service is gone.
	input, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	if err := command.Start(); err != nil {
		input.Close()
		return nil, err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		// The exit status does not matter: the next readiness check probes the
		// engine and starts a new holder.
		_ = command.Wait()
	}()
	return done, nil
}

func dockerPlatformOS(platform string) (string, error) {
	if strings.TrimSpace(platform) == "" {
		return "linux", nil
	}
	parsed, err := ParsePlatform(platform)
	if err != nil {
		return "", fmt.Errorf("unsupported Docker target platform %q", platform)
	}
	if !parsed.Supported() {
		return "", fmt.Errorf("unsupported Docker target platform %q", platform)
	}
	return parsed.OS, nil
}

func dockerWorkspacePath(platform string) string {
	if strings.HasPrefix(platform, "windows/") {
		return `C:\workspace`
	}
	return "/workspace"
}

func (d *DockerCLI) contextForPlatform(ctx context.Context, targetOS string) (dockerEngineContext, error) {
	if name := strings.TrimSpace(d.Contexts[targetOS]); name != "" {
		engine, err := d.inspectContext(ctx, name)
		if err != nil {
			return dockerEngineContext{}, fmt.Errorf("configured Docker context %q for %s: %w", name, targetOS, err)
		}
		if err := requireLocalEngine(engine); err != nil {
			return dockerEngineContext{}, err
		}
		engine.os, engine.why = targetOS, "configured"
		return engine, nil
	}

	d.contextsMu.Lock()
	cached, ok := d.resolved[targetOS]
	d.contextsMu.Unlock()
	if ok {
		return cached, nil
	}
	engine, err := d.discover(ctx, targetOS)
	if err != nil || engine.why == "" {
		return engine, err
	}
	return d.cacheResolvedContext(targetOS, engine), nil
}

// discover finds an engine for a container OS that the settings leave open: the
// current context if it works, otherwise the first one by name that does. When
// none does, it returns the current context if that is stopped, without a reason
// in why, because starting it may help.
func (d *DockerCLI) discover(ctx context.Context, targetOS string) (dockerEngineContext, error) {
	output, err := d.run(ctx, "context", "ls", "--format", "{{.Name}}")
	if err != nil {
		if executableMissing(err) {
			return dockerEngineContext{}, fmt.Errorf("Docker CLI is unavailable: %w\nInstall Docker and ensure the `docker` command is on PATH. %s", err, d.installInstructions())
		}
		return dockerEngineContext{}, fmt.Errorf("list Docker contexts: %w", err)
	}
	current, currentErr := d.currentContext(ctx)
	names := strings.Fields(string(output))
	sort.Strings(names)
	if currentErr == nil {
		ordered := []string{current}
		for _, name := range names {
			if name != current {
				ordered = append(ordered, name)
			}
		}
		names = ordered
	}

	var currentUnavailable *dockerEngineContext
	var currentOS string
	var silent []string
	for _, name := range names {
		engine, inspectErr := d.inspectContext(ctx, name)
		if inspectErr != nil || !isLocalDockerEndpoint(engine.host) {
			continue
		}
		probeContext, cancel := context.WithTimeout(ctx, dockerContextTimeout)
		serverOS, probeErr := d.serverOS(probeContext, engine)
		cancel()
		isCurrent := currentErr == nil && name == current
		if probeErr == nil && serverOS == targetOS {
			engine.why = "the first that works, by name"
			if isCurrent {
				engine.why = "your current context"
			}
			return engine, nil
		}
		if probeErr != nil {
			silent = append(silent, strconv.Quote(name))
		}
		if isCurrent {
			if probeErr != nil {
				currentUnavailable = &engine
			} else {
				currentOS = serverOS
			}
		}
	}
	if currentUnavailable != nil {
		return *currentUnavailable, nil
	}
	hint := d.hintSuffix(targetOS)
	if len(silent) > 0 {
		hint += fmt.Sprintf("\nThese Docker contexts did not answer, and a stopped engine cannot say what it serves: %s. If one of them is your %s engine, start it, or name it in docker.contexts.%s",
			strings.Join(silent, ", "), targetOS, targetOS)
		if targetOS == "linux" && d.hostOS() == "windows" {
			hint += " (and its WSL distro, if it runs in one, in docker.wsl_distro) so that it is started when needed"
		}
	}
	if currentOS != "" {
		return dockerEngineContext{}, fmt.Errorf("no reachable Docker context serves %s containers; current context %q serves %s; configure docker.contexts.%s or start a separate %s daemon%s",
			targetOS, current, currentOS, targetOS, targetOS, hint)
	}
	return dockerEngineContext{}, fmt.Errorf("no reachable Docker context serves %s containers; configure docker.contexts.%s or start a local %s daemon%s",
		targetOS, targetOS, targetOS, hint)
}

func (d *DockerCLI) cacheResolvedContext(targetOS string, engine dockerEngineContext) dockerEngineContext {
	engine.os = targetOS
	d.contextsMu.Lock()
	if d.resolved == nil {
		d.resolved = make(map[string]dockerEngineContext)
		d.noticed = make(map[string]string)
	}
	d.resolved[targetOS] = engine
	changed := d.noticed[targetOS] != engine.name
	d.noticed[targetOS] = engine.name
	d.contextsMu.Unlock()
	if changed {
		d.notice(fmt.Sprintf("%s stages use Docker context %q (%s). Set docker.contexts.%s to use another.",
			hostName(targetOS), engine.name, engine.why, targetOS))
	}
	return engine
}

func (d *DockerCLI) forgetResolvedContext(targetOS string) {
	d.contextsMu.Lock()
	defer d.contextsMu.Unlock()
	delete(d.resolved, targetOS)
}

func (d *DockerCLI) currentContext(ctx context.Context) (string, error) {
	output, err := d.run(ctx, "context", "show")
	if err != nil {
		return "", err
	}
	name := strings.TrimSpace(string(output))
	if name == "" {
		return "", fmt.Errorf("Docker CLI returned an empty current context")
	}
	return name, nil
}

func (d *DockerCLI) inspectContext(ctx context.Context, name string) (dockerEngineContext, error) {
	output, err := d.run(ctx, "context", "inspect", name)
	if err != nil {
		return dockerEngineContext{}, err
	}
	var result []struct {
		Endpoints map[string]struct {
			Host string
		} `json:"Endpoints"`
	}
	if err := json.Unmarshal(output, &result); err != nil {
		return dockerEngineContext{}, fmt.Errorf("parse Docker context inspection: %w", err)
	}
	if len(result) != 1 {
		return dockerEngineContext{}, fmt.Errorf("Docker context inspection returned %d results", len(result))
	}
	host := result[0].Endpoints["docker"].Host
	if host == "" {
		return dockerEngineContext{}, fmt.Errorf("Docker context %q has no Docker endpoint", name)
	}
	return dockerEngineContext{name: name, host: host}, nil
}

func (d *DockerCLI) runForPlatform(ctx context.Context, platform string, args ...string) ([]byte, error) {
	return d.runForPlatformWith(ctx, platform, runOptions{}, args...)
}

func (d *DockerCLI) runForPlatformWith(ctx context.Context, platform string, options runOptions, args ...string) ([]byte, error) {
	targetOS, err := dockerPlatformOS(platform)
	if err != nil {
		return nil, err
	}
	engine, err := d.contextForPlatform(ctx, targetOS)
	if err != nil {
		return nil, err
	}
	return d.runInContextWith(ctx, engine.name, options, args...)
}

func (d *DockerCLI) runInContext(ctx context.Context, name string, args ...string) ([]byte, error) {
	return d.runInContextWith(ctx, name, runOptions{}, args...)
}

func (d *DockerCLI) runInContextWith(ctx context.Context, name string, options runOptions, args ...string) ([]byte, error) {
	if name == "" {
		return d.runWith(ctx, options, args...)
	}
	contextArgs := append([]string{"--context", name}, args...)
	return d.runWith(ctx, options, contextArgs...)
}

func (d *DockerCLI) serverOS(ctx context.Context, engine dockerEngineContext) (string, error) {
	output, err := d.runInContext(ctx, engine.name, "info", "--format", "{{.OSType}}")
	if err != nil {
		return "", err
	}
	serverOS := strings.TrimSpace(string(output))
	if serverOS != "linux" && serverOS != "windows" {
		// Some Docker versions print why the engine did not answer and still
		// exit with success.
		if serverOS == "" {
			serverOS = "it did not say which containers it serves"
		}
		return "", fmt.Errorf("Docker context %q did not answer properly: %s", engine.name, serverOS)
	}
	return serverOS, nil
}

func (d *DockerCLI) checkAnyEngine(ctx context.Context) error {
	engines, err := d.configuredContexts(ctx)
	if err != nil {
		return err
	}
	if len(engines) == 0 {
		current, err := d.currentContext(ctx)
		if err != nil {
			return fmt.Errorf("find a local Docker context: %w", err)
		}
		engine, err := d.inspectContext(ctx, current)
		if err != nil {
			return fmt.Errorf("inspect Docker context %q: %w", current, err)
		}
		if err := requireLocalEngine(engine); err != nil {
			return err
		}
		engines = append(engines, engine)
	}

	var failures []error
	for _, engine := range engines {
		serverOS, err := d.serverOS(ctx, engine)
		if err == nil {
			// Workers get here long before a build does, and WSL would stop
			// an engine that nobody holds while they wait.
			err = d.keepWSLRunning(ctx, engine, serverOS)
		} else {
			d.forgetUnknownDistro(engine)
		}
		if err == nil {
			return d.holdLinuxEngine(ctx)
		}
		failures = append(failures, fmt.Errorf("Docker context %q: %w", engine.name, err))
	}
	// An idle worker tries only once: it must not keep relaunching Docker while
	// someone is repairing it. A waiting build needs the engine, though, and no
	// worker claims it, and so checks its engine, before one is ready.
	var retryAfter time.Duration
	needed := d.BuildWaiting == nil
	if d.BuildWaiting != nil {
		waiting, err := d.BuildWaiting(ctx)
		if err != nil {
			failures = append(failures, err)
		}
		if waiting {
			needed = true
			retryAfter = dockerStartRetryAfter
		}
	}
	if needed {
		// Before anything else is started: the engine that WSL stopped needs no
		// guess, while starting an unknown one means starting Docker Desktop.
		_, found, err := d.findInWSL(ctx, "linux")
		if found {
			if err = d.checkOSReady(ctx, "linux"); err == nil {
				return nil
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failures = append(failures, err)
		}
	}
	for _, engine := range engines {
		serverOS, started, err := d.startEngine(ctx, engine, retryAfter)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err != nil {
			failures = append(failures, fmt.Errorf("Docker context %q: %w", engine.name, err))
			continue
		}
		if !started && serverOS == "" {
			failures = append(failures, fmt.Errorf("Docker context %q: automatic startup was already attempted", engine.name))
			continue
		}
		return d.keepWSLRunning(ctx, engine, serverOS)
	}
	return fmt.Errorf("no Docker daemon is ready; %w\n%s", errors.Join(failures...), d.startInstructions(""))
}

func (d *DockerCLI) configuredContexts(ctx context.Context) ([]dockerEngineContext, error) {
	var contexts []dockerEngineContext
	seen := make(map[string]bool)
	for _, targetOS := range []string{"linux", "windows"} {
		name := strings.TrimSpace(d.Contexts[targetOS])
		if name == "" {
			continue
		}
		engine, err := d.inspectContext(ctx, name)
		if err != nil {
			return nil, fmt.Errorf("inspect configured Docker context %q for %s: %w", name, targetOS, err)
		}
		if err := requireLocalEngine(engine); err != nil {
			return nil, err
		}
		engine.os = targetOS
		if !seen[engine.host] {
			contexts = append(contexts, engine)
			seen[engine.host] = true
		}
	}
	if len(contexts) > 0 {
		return contexts, nil
	}

	output, err := d.run(ctx, "context", "ls", "--format", "{{.Name}}")
	if err != nil {
		if executableMissing(err) {
			return nil, fmt.Errorf("Docker CLI is unavailable: %w\nInstall Docker and ensure the `docker` command is on PATH. %s", err, d.installInstructions())
		}
		return nil, fmt.Errorf("list Docker contexts: %w", err)
	}
	current, currentErr := d.currentContext(ctx)
	names := strings.Fields(string(output))
	sort.Strings(names)
	if currentErr == nil {
		ordered := []string{current}
		for _, name := range names {
			if name != current {
				ordered = append(ordered, name)
			}
		}
		names = ordered
	}
	for _, name := range names {
		engine, err := d.inspectContext(ctx, name)
		if err != nil || !isLocalDockerEndpoint(engine.host) {
			continue
		}
		if !seen[engine.host] {
			contexts = append(contexts, engine)
			seen[engine.host] = true
		}
	}
	return contexts, nil
}

// startEngine starts a local engine and waits until it answers, which returns
// the container OS it serves. It does so once, or again when retryAfter is
// positive and that long has passed since the previous attempt. Callers that
// come while an attempt is under way wait for that one. started is false when
// this call made no attempt, and serverOS is then empty unless it waited for one.
func (d *DockerCLI) startEngine(ctx context.Context, engine dockerEngineContext, retryAfter time.Duration) (serverOS string, started bool, err error) {
	for {
		attempt, mine := d.startAttempt(engine.host, retryAfter)
		if mine {
			serverOS, err := d.startAndWait(ctx, engine)
			if ctx.Err() != nil {
				// This caller gave up, which says nothing about the engine.
				d.abandonStart(engine.host, attempt)
				return "", true, ctx.Err()
			}
			if err != nil {
				attempt.err = fmt.Errorf("automatic startup failed: %w", err)
			}
			close(attempt.done)
			return serverOS, true, attempt.err
		}
		select {
		case <-attempt.done:
			return "", false, attempt.err
		default:
		}
		select {
		case <-ctx.Done():
			return "", false, ctx.Err()
		case <-attempt.done:
		}
		if attempt.abandoned {
			continue
		}
		if attempt.err != nil {
			return "", false, attempt.err
		}
		serverOS, err := d.serverOS(ctx, engine)
		return serverOS, false, err
	}
}

// startAttempt returns the attempt to start the engine at host, and whether the
// caller has to make it.
func (d *DockerCLI) startAttempt(host string, retryAfter time.Duration) (attempt *dockerStartAttempt, mine bool) {
	d.startsMu.Lock()
	defer d.startsMu.Unlock()
	if attempt := d.starts[host]; attempt != nil {
		select {
		case <-attempt.done:
			if retryAfter <= 0 || d.timeNow().Sub(attempt.at) < retryAfter {
				return attempt, false
			}
		default:
			return attempt, false
		}
	}
	if d.starts == nil {
		d.starts = make(map[string]*dockerStartAttempt)
	}
	attempt = &dockerStartAttempt{at: d.timeNow(), done: make(chan struct{})}
	d.starts[host] = attempt
	return attempt, true
}

func (d *DockerCLI) abandonStart(host string, attempt *dockerStartAttempt) {
	d.startsMu.Lock()
	defer d.startsMu.Unlock()
	delete(d.starts, host)
	attempt.abandoned = true
	close(attempt.done)
}

// startAndWait starts an engine and asks it until it answers or the startup
// timeout passes.
func (d *DockerCLI) startAndWait(ctx context.Context, engine dockerEngineContext) (string, error) {
	if d.OnStart != nil {
		d.OnStart()
	}
	timeout := d.StartTimeout
	if timeout <= 0 {
		timeout = config.DefaultDockerStartTimeout
	}
	startup, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	interval := d.startInterval
	if interval <= 0 {
		interval = dockerStartupInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	inWSL := d.hostOS() == "windows" && d.engineDistro(engine) != ""
	started := false
	var last error
	for {
		if !started {
			err := d.startLocalEngine(startup, engine)
			started = err == nil
			// While a distro boots, the command can fail because systemd is not
			// up yet, or take too long. Anywhere else a failure is final.
			if err != nil && !inWSL {
				return "", err
			}
			if err != nil && (last == nil || startup.Err() == nil) {
				last = err
			}
			if started {
				if err := d.holdDistroOf(engine); err != nil {
					return "", err
				}
			}
		}
		serverOS, err := d.serverOS(startup, engine)
		if err == nil {
			return serverOS, nil
		}
		// An error that the timeout itself caused explains nothing.
		if last == nil || (started && startup.Err() == nil) {
			last = err
		}
		select {
		case <-startup.Done():
			return "", fmt.Errorf("the engine did not answer within %s: %w", timeout, last)
		case <-ticker.C:
		}
	}
}

func (d *DockerCLI) startLocalEngine(ctx context.Context, engine dockerEngineContext) error {
	startContext, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	switch d.hostOS() {
	case "windows":
		if distro := d.engineDistro(engine); distro != "" {
			return d.startProcess(startContext, "wsl.exe", "-d", distro, "-u", "root", "--", "systemctl", "start", d.serviceFor("linux", "docker"))
		}
		// A Linux engine outside WSL can only be Docker Desktop's, also when
		// Windows stages use the native engine.
		if (d.Engine == config.EngineNative && engine.os != "linux") || (engine.os == "windows" && d.Services["windows"] != "") {
			// A Windows engine installed as a service is started by name, not launched like an app.
			name := d.serviceFor("windows", product.DockerService)
			if err := d.startProcess(startContext, "sc.exe", "start", name); err != nil {
				return fmt.Errorf("start the Docker engine service (this needs an Administrator terminal): %w", err)
			}
			return nil
		}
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
		} else if launchErr := d.startProcess(startContext, "open", "-a", "Docker"); launchErr != nil {
			return fmt.Errorf("`docker desktop start` failed: %v; opening Docker Desktop failed: %w", err, launchErr)
		}
		return nil
	case "linux":
		if strings.Contains(strings.ToLower(engine.host), "desktop") {
			if _, err := d.run(startContext, "desktop", "start", "--detach"); err == nil {
				return nil
			} else if startContext.Err() != nil {
				return startContext.Err()
			}
		}
		if rootlessLinuxEngine(engine.host) && d.Services["linux"] != "" {
			return d.startProcess(startContext, "systemctl", "--user", "start", d.Services["linux"])
		}
		if d.Services["linux"] != "" || strings.EqualFold(engine.host, "unix:///var/run/docker.sock") {
			return d.startProcess(startContext, "systemctl", "start", d.serviceFor("linux", "docker"))
		}
		return fmt.Errorf("no safe automatic start command is known for endpoint %q", engine.host)
	default:
		return fmt.Errorf("automatic Docker startup is not supported on %s", d.hostOS())
	}
}

func requireLocalEngine(engine dockerEngineContext) error {
	if isLocalDockerEndpoint(engine.host) {
		return nil
	}
	return fmt.Errorf("Docker context %q points to remote endpoint %q; only Docker engines on this machine are supported", engine.name, engine.host)
}

func isLocalDockerEndpoint(host string) bool {
	endpoint, err := url.Parse(host)
	if err != nil {
		return false
	}
	switch endpoint.Scheme {
	case "unix", "npipe":
		return true
	case "tcp":
		address := endpoint.Hostname()
		ip := net.ParseIP(address)
		return strings.EqualFold(address, "localhost") || (ip != nil && ip.IsLoopback())
	default:
		return false
	}
}

// platformInstructions tells the user what to do when the engine for targetOS
// is missing or serves the wrong OS, in terms of this host and engine mode.
func (d *DockerCLI) platformInstructions(targetOS, contextName string) string {
	if hint := d.hostLimitHint(targetOS); hint != "" {
		return hint
	}
	contextSetting := fmt.Sprintf("To use an engine of your own, set `docker.contexts.%s: %s` in the workspace config or `"+product.EnvPrefix+"DOCKER_%s_CONTEXT` to a named Docker context.",
		targetOS, contextName, strings.ToUpper(targetOS))
	return d.startInstructions(targetOS) + ". " + contextSetting
}

// hostLimitHint explains why a Windows stage cannot run on a host that is not
// Windows, or returns "" when the host is not the problem.
func (d *DockerCLI) hostLimitHint(targetOS string) string {
	if targetOS != "windows" || d.hostOS() == "windows" {
		return ""
	}
	return "This is a " + hostName(d.hostOS()) + " host, which can only run Linux containers, so a Windows stage cannot run here. " +
		"Run Windows stages on a Windows host (which can build Linux and Windows stages together). " +
		"Running stages on Kubernetes does not change this, because this host still builds their images"
}

func (d *DockerCLI) hintSuffix(targetOS string) string {
	if hint := d.hostLimitHint(targetOS); hint != "" {
		return "\n" + hint
	}
	return ""
}

func hostName(goos string) string {
	switch goos {
	case "darwin":
		return "macOS"
	case "windows":
		return "Windows"
	default:
		return "Linux"
	}
}
