package dockersetup

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/config"
	"app/internal/execution"
	"app/internal/product"
)

type call struct{ stdin, name, args string }

type fakeRunner struct {
	calls     []call
	responses func(c call) (string, error)
}

func (f *fakeRunner) Run(_ context.Context, stdin, name string, args ...string) ([]byte, error) {
	c := call{stdin, name, strings.Join(args, " ")}
	f.calls = append(f.calls, c)
	out, err := f.responses(c)
	return []byte(out), err
}

func (f *fakeRunner) ran(substr string) bool {
	for _, c := range f.calls {
		if strings.Contains(c.name+" "+c.args, substr) {
			return true
		}
	}
	return false
}

const distroList = "  NAME              STATE           VERSION\n* Ubuntu-24.04      Running         2\n  docker-desktop    Running         2\n  Old               Stopped         1\n"

func healthy(c call) (string, error) {
	switch {
	case c.name == "wsl.exe" && strings.HasPrefix(c.args, "--list"):
		return distroList, nil
	case c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd="):
		return "systemd=yes\ndocker=/usr/bin/docker\ndesktop_integration=no\ndaemon_hosts=no\nlistening=yes\n", nil
	case c.name == "wsl.exe":
		return "", nil
	case strings.Contains(c.args, "context inspect"):
		return "", errors.New("no such context")
	case strings.Contains(c.args, "context ls"):
		return "default\n", nil
	case strings.Contains(c.args, "context create"):
		return "", nil
	case strings.Contains(c.args, "--context "+linuxContextName+" "):
		return "linux\n", nil
	case strings.Contains(c.args, "--context desktop-windows"):
		return "windows\n", nil
	}
	return "", errors.New("unexpected call " + c.name + " " + c.args)
}

func options(runner *fakeRunner) Options {
	return Options{Runner: runner, GOOS: "windows", Yes: true, DesktopInstalled: func() bool { return true },
		ReadyWait: 20 * time.Millisecond, PollEvery: time.Millisecond}
}

// nativeOptions describes a Windows host without Docker Desktop but with a
// docker.exe on PATH.
func nativeOptions(runner *fakeRunner) Options {
	opts := options(runner)
	opts.DesktopInstalled = func() bool { return false }
	opts.LookPath = func(name string) (string, error) { return `C:\tools\` + name + ".exe", nil }
	return opts
}

// nativeHealthy answers like a host whose native Windows engine is running.
func nativeHealthy(c call) (string, error) {
	if c.name == "sc.exe" && c.args == "query "+product.DockerService {
		return "SERVICE_NAME: " + product.DockerService + "\n", nil
	}
	if strings.Contains(c.args, "--context "+windowsContextName+" ") {
		return "windows\n", nil
	}
	return healthy(c)
}

func TestSetupSelectsDefaultWSL2DistroAndCreatesContext(t *testing.T) {
	runner := &fakeRunner{responses: healthy}
	result, err := Setup(context.Background(), options(runner))
	if err != nil {
		t.Fatal(err)
	}
	if result.Engine != config.EngineDesktop || result.Distro != "Ubuntu-24.04" || result.LinuxContext != linuxContextName || result.WindowsContext != "desktop-windows" {
		t.Fatalf("result = %+v", result)
	}
	if !runner.ran("-d Ubuntu-24.04 -u root -- bash -s -- 2375") {
		t.Error("configure script was not run in the selected distro with the port")
	}
	if !runner.ran("context create " + linuxContextName + " --docker host=tcp://127.0.0.1:2375") {
		t.Error("Linux context was not created")
	}
	if runner.ran("-SwitchWindowsEngine") {
		t.Error("Docker Desktop was switched although it already serves Windows")
	}
}

func TestSetupRejectsUnsupportedHost(t *testing.T) {
	opts := options(&fakeRunner{responses: healthy})
	opts.GOOS = "darwin"
	if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "Windows and Linux") {
		t.Fatalf("err = %v, want a supported-hosts error", err)
	}
}

func TestSetupWithoutDockerDesktopUsesTheNativeEngine(t *testing.T) {
	runner := &fakeRunner{responses: nativeHealthy}
	result, err := Setup(context.Background(), nativeOptions(runner))
	if err != nil {
		t.Fatal(err)
	}
	if result.Engine != config.EngineNative || result.WindowsContext != windowsContextName || result.Pending != "" {
		t.Fatalf("result = %+v, want a ready native engine", result)
	}
	if !runner.ran("context create " + windowsContextName + " --docker host=" + nativePipe) {
		t.Error("the native Windows context was not created on its own pipe")
	}
	if runner.ran("-SwitchWindowsEngine") || runner.ran("desktop") {
		t.Error("Docker Desktop was used although it is not installed")
	}
}

func TestSetupAutoUsesDockerDesktopWhenNativeIsNotInstalled(t *testing.T) {
	runner := &fakeRunner{responses: healthy} // healthy has no native service
	opts := options(runner)
	opts.Engine = "auto"
	result, err := Setup(context.Background(), opts)
	if err != nil || result.Engine != config.EngineDesktop {
		t.Fatalf("result = %+v, err = %v; want the Docker Desktop flow", result, err)
	}
}

func TestSetupAutoPrefersTheNativeEngineOverDockerDesktop(t *testing.T) {
	runner := &fakeRunner{responses: nativeHealthy}
	opts := nativeOptions(runner)
	opts.DesktopInstalled = func() bool { return true } // both are installed
	result, err := Setup(context.Background(), opts)
	if err != nil || result.Engine != config.EngineNative {
		t.Fatalf("result = %+v, err = %v; want the native engine to win", result, err)
	}
	if runner.ran("-SwitchWindowsEngine") {
		t.Error("Docker Desktop was switched although the native engine was chosen")
	}
}

func TestSetupAutoWithNeitherInstalledGuidesToTheNativeScript(t *testing.T) {
	runner := &fakeRunner{responses: healthy} // no native service, and Desktop is absent below
	opts := nativeOptions(runner)
	opts.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	opts.ProgramFiles = t.TempDir()
	_, err := Setup(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), `scripts\setup-docker.ps1`) {
		t.Fatalf("err = %v, want the script command", err)
	}
}

func TestSetupExplicitNativeFailsWhenNotInstalled(t *testing.T) {
	runner := &fakeRunner{responses: healthy} // no native service, though Desktop is installed
	opts := options(runner)
	opts.Engine = config.EngineNative
	_, err := Setup(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), product.DockerService) || !strings.Contains(err.Error(), `scripts\setup-docker.ps1`) {
		t.Fatalf("err = %v, want a not-installed error naming the service and script", err)
	}
	if runner.ran("wsl.exe") || runner.ran("context create") {
		t.Errorf("setup changed things before failing: %v", runner.calls)
	}
}

func TestSetupForcedDesktopFailsWhenNotInstalled(t *testing.T) {
	opts := nativeOptions(&fakeRunner{responses: nativeHealthy})
	opts.Engine = config.EngineDesktop
	if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "--engine native") {
		t.Fatalf("err = %v, want guidance to use the native engine", err)
	}
}

func TestSetupForcedNativeIgnoresInstalledDockerDesktop(t *testing.T) {
	runner := &fakeRunner{responses: nativeHealthy}
	opts := nativeOptions(runner)
	opts.DesktopInstalled = func() bool { return true }
	opts.Engine = config.EngineNative
	result, err := Setup(context.Background(), opts)
	if err != nil || result.Engine != config.EngineNative {
		t.Fatalf("result = %+v, err = %v; want the native flow", result, err)
	}
}

func TestSetupNativeWithoutDockerCLIPointsToTheScript(t *testing.T) {
	runner := &fakeRunner{responses: nativeHealthy}
	opts := nativeOptions(runner)
	opts.LookPath = func(string) (string, error) { return "", exec.ErrNotFound }
	opts.ProgramFiles = t.TempDir()
	_, err := Setup(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), `scripts\setup-docker.ps1`) || !strings.Contains(err.Error(), "Administrator") {
		t.Fatalf("err = %v, want the Administrator script command", err)
	}
	if runner.ran("wsl.exe") || runner.ran("context create") {
		t.Errorf("setup changed things before the CLI existed: %v", runner.calls)
	}
}

func TestSetupNativeFindsDockerWhereTheScriptInstallsIt(t *testing.T) {
	programFiles := t.TempDir()
	if err := os.MkdirAll(filepath.Join(programFiles, "Docker"), 0o755); err != nil {
		t.Fatal(err)
	}
	installed := filepath.Join(programFiles, "Docker", "docker.exe")
	if err := os.WriteFile(installed, nil, 0o755); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{responses: nativeHealthy}
	opts := nativeOptions(runner)
	opts.LookPath = func(string) (string, error) { return "", exec.ErrNotFound } // PATH predates the install
	opts.ProgramFiles = programFiles
	if _, err := Setup(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if !runner.ran(installed + " context create") {
		t.Errorf("docker was not run from %s: %v", installed, runner.calls)
	}
}

func TestSetupNativeKeepsLinuxWorkingWhenWindowsEngineIsNotReady(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if strings.Contains(c.args, "--context "+windowsContextName+" ") {
			return "", errors.New("pipe not found")
		}
		return healthy(c)
	}}
	result, err := Setup(context.Background(), nativeOptions(runner))
	if err != nil {
		t.Fatalf("err = %v; a missing Windows engine must not undo the Linux setup", err)
	}
	if result.LinuxContext == "" || result.WindowsContext != windowsContextName {
		t.Fatalf("result = %+v, want both contexts saved so the script is the only step left", result)
	}
	for _, want := range []string{`scripts\setup-docker.ps1`, "Administrator", "--linux-only"} {
		if !strings.Contains(result.Pending, want) {
			t.Errorf("Pending %q does not mention %q", result.Pending, want)
		}
	}
}

func TestSetupLinuxOnlySkipsTheWindowsEngine(t *testing.T) {
	for name, opts := range map[string]Options{
		"native":  nativeOptions(&fakeRunner{responses: healthy}),
		"desktop": options(&fakeRunner{responses: healthy}),
	} {
		t.Run(name, func(t *testing.T) {
			opts.LinuxOnly = true
			result, err := Setup(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if result.WindowsContext != "" || result.Pending != "" || result.LinuxContext == "" {
				t.Fatalf("result = %+v, want only the Linux engine", result)
			}
			if result.Engine != "" {
				t.Fatalf("Engine = %q; a setup that arranged no Windows engine must not record one, or the runner would print Windows-engine recovery steps for a Linux failure", result.Engine)
			}
		})
	}
}

func linuxOptions(responses func(call) (string, error)) Options {
	return Options{Runner: &fakeRunner{responses: responses}, GOOS: "linux", Yes: true}
}

func TestSetupOnLinuxHostChecksTheEngine(t *testing.T) {
	var out strings.Builder
	opts := linuxOptions(func(c call) (string, error) { return "linux\n", nil })
	opts.Out = &out
	result, err := Setup(context.Background(), opts)
	if err != nil || result != (Result{}) {
		t.Fatalf("result = %+v, err = %v; want nothing to save", result, err)
	}
	if !strings.Contains(out.String(), "Linux containers only") {
		t.Errorf("output %q does not state the Linux-only limit", out.String())
	}
}

func TestSetupOnLinuxHostExplainsEachFailure(t *testing.T) {
	for name, testCase := range map[string]struct {
		err  error
		want string
	}{
		"not installed": {fmt.Errorf("docker: %w", exec.ErrNotFound), "scripts/setup-docker.sh"},
		"no permission": {errors.New("permission denied while trying to connect to the Docker daemon socket"), "usermod -aG docker"},
		"daemon down":   {errors.New("Cannot connect to the Docker daemon"), "systemctl enable --now docker"},
	} {
		t.Run(name, func(t *testing.T) {
			opts := linuxOptions(func(call) (string, error) { return "", testCase.err })
			if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), testCase.want) {
				t.Fatalf("err = %v, want it to mention %q", err, testCase.want)
			}
		})
	}
}

func TestSetupOnLinuxHostRejectsWindowsContainers(t *testing.T) {
	opts := linuxOptions(func(call) (string, error) { return "windows\n", nil })
	if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "only build Linux stages") {
		t.Fatalf("err = %v, want the Linux-host limit", err)
	}
	opts = linuxOptions(func(call) (string, error) { return "linux\n", nil })
	opts.Engine = config.EngineNative
	if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "only applies to Windows") {
		t.Fatalf("err = %v, want --engine rejected on Linux", err)
	}
}

func TestSetupRefusesDockerDesktopIntegratedDistro(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			return "systemd=yes\ndocker=/usr/bin/docker\ndesktop_integration=yes\ndaemon_hosts=no\n", nil
		}
		return healthy(c)
	}}
	_, err := Setup(context.Background(), options(runner))
	if err == nil || !strings.Contains(err.Error(), "WSL integration") {
		t.Fatalf("err = %v, want Docker Desktop integration error", err)
	}
	if runner.ran("context create") {
		t.Error("context was created despite the integration conflict")
	}
}

// probeFacts answers the distro probe with the given facts, filling in a ready distro for the rest.
func probeFacts(overrides map[string]string) func(call) (string, error) {
	return func(c call) (string, error) {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			facts := map[string]string{"systemd": "yes", "docker": "/usr/bin/docker", "desktop_integration": "no", "daemon_hosts": "no", "listening": "yes"}
			for key, value := range overrides {
				facts[key] = value
			}
			var out strings.Builder
			for key, value := range facts {
				out.WriteString(key + "=" + value + "\n")
			}
			return out.String(), nil
		}
		return healthy(c)
	}
}

// Setup no longer installs or configures anything in WSL. A distro that is not
// ready is reported with the script that makes it ready, and nothing changes.
func TestSetupReportsWhatIsMissingInWSLAndChangesNothing(t *testing.T) {
	for name, testCase := range map[string]struct {
		facts map[string]string
		want  string
	}{
		"docker not installed": {map[string]string{"docker": "none", "listening": "no"}, "Docker Engine is not installed"},
		"systemd off":          {map[string]string{"systemd": "no", "listening": "no"}, "systemd is not running"},
		"not listening":        {map[string]string{"listening": "no"}, "not listening on 127.0.0.1:2375"},
	} {
		t.Run(name, func(t *testing.T) {
			runner := &fakeRunner{responses: probeFacts(testCase.facts)}
			_, err := Setup(context.Background(), options(runner))
			if err == nil || !strings.Contains(err.Error(), testCase.want) ||
				!strings.Contains(err.Error(), `scripts\setup-docker-wsl.ps1 -Distro "Ubuntu-24.04" -Port 2375`) {
				t.Fatalf("err = %v, want %q and the exact script command", err, testCase.want)
			}
			for _, c := range runner.calls {
				changed := strings.Contains(c.stdin, "get.docker.com") || strings.Contains(c.stdin, "systemctl") ||
					strings.Contains(c.stdin, "wsl.conf") || strings.Contains(c.args, "context create") ||
					strings.Contains(c.args, "--terminate")
				if changed {
					t.Errorf("setup changed something instead of only checking: %s %s", c.name, c.args)
				}
			}
		})
	}
}

func TestSetupNeverInstallsOrConfiguresAnything(t *testing.T) {
	runner := &fakeRunner{responses: healthy}
	if _, err := Setup(context.Background(), options(runner)); err != nil {
		t.Fatal(err)
	}
	for _, c := range runner.calls {
		for _, forbidden := range []string{"get.docker.com", "systemctl restart", "systemctl daemon-reload", "wsl.conf", "docker.service.d"} {
			if strings.Contains(c.stdin, forbidden) {
				t.Errorf("setup ran an install or configure step (%q): %s %s", forbidden, c.name, c.args)
			}
		}
	}
}

func TestSetupIgnoresADockerCommandThatIsOnlyTheWindowsOne(t *testing.T) {
	// The probe script itself must not count a docker under /mnt (the Windows
	// docker that WSL puts on PATH) as an installed engine.
	if !strings.Contains(probeScript, `/mnt/*) docker_path=""`) {
		t.Fatal("probe script does not ignore a docker command under /mnt")
	}
}

func TestSetupReportsUnreachableLinuxEngine(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if strings.Contains(c.args, "--context "+linuxContextName+" ") {
			return "", errors.New("connection refused")
		}
		return healthy(c)
	}}
	opts := options(runner)
	opts.Port = 2375
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := Setup(ctx, opts)
	if err == nil || !strings.Contains(err.Error(), "localhostForwarding") {
		t.Fatalf("err = %v, want reachability guidance", err)
	}
}

func TestParseDistros(t *testing.T) {
	distros := execution.ParseWSLDistros(distroList)
	if len(distros) != 3 || !distros[0].Default || distros[0].Name != "Ubuntu-24.04" || distros[2].Version != "1" {
		t.Fatalf("distros = %+v", distros)
	}
}

func TestDockerDesktopCLIIsFoundBesideAPerUserInstall(t *testing.T) {
	local := t.TempDir()
	t.Setenv("LOCALAPPDATA", local)
	t.Setenv("ProgramFiles", t.TempDir())
	t.Setenv("ProgramW6432", t.TempDir())
	t.Setenv("ProgramFiles(x86)", t.TempDir())
	dir := filepath.Join(local, "Programs", "DockerDesktop")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"Docker Desktop.exe", "DockerCli.exe"} {
		if err := os.WriteFile(filepath.Join(dir, name), nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if got, want := dockerDesktopCLI(), filepath.Join(dir, "DockerCli.exe"); got != want {
		t.Fatalf("dockerDesktopCLI() = %q, want %q", got, want)
	}
}

// Right after a distro boots, Docker can still be starting. Probing it once and
// reporting "not listening" would send a user back to the install script after
// every reboot, so the check waits a little for the listener.
func TestSetupWaitsForTheEngineToStartListeningAfterABoot(t *testing.T) {
	probes := 0
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			probes++
			listening := "no"
			if probes >= 3 {
				listening = "yes"
			}
			return "systemd=yes\ndocker=/usr/bin/docker\ndesktop_integration=no\ndaemon_hosts=no\nlistening=" + listening + "\n", nil
		}
		return healthy(c)
	}}
	if _, err := Setup(context.Background(), options(runner)); err != nil {
		t.Fatalf("err = %v; a listener that comes up a moment after boot must not fail setup", err)
	}
	if probes < 3 {
		t.Fatalf("probes = %d, want it to re-check until the listener appeared", probes)
	}
}

// A "hosts" key in daemon.json is one way to make the listener by hand. It is
// only a conflict when the engine does not end up listening.
func TestSetupAcceptsAHandmadeListenerThatWorks(t *testing.T) {
	for name, listensAtProbe := range map[string]int{"already listening": 1, "listening shortly after a boot": 3} {
		t.Run(name, func(t *testing.T) {
			probes := 0
			runner := &fakeRunner{responses: func(c call) (string, error) {
				listening := "no"
				if strings.Contains(c.stdin, "systemd=") {
					if probes++; probes >= listensAtProbe {
						listening = "yes"
					}
				}
				return probeFacts(map[string]string{"daemon_hosts": "yes", "listening": listening})(c)
			}}
			opts := options(runner)
			opts.ReadyWait = 5 * time.Second // ends as soon as the listener appears
			result, err := Setup(context.Background(), opts)
			if err != nil {
				t.Fatal(err)
			}
			if result.LinuxContext != linuxContextName {
				t.Fatalf("result = %+v", result)
			}
		})
	}
}

func TestSetupExplainsDaemonHostsWithoutTheListener(t *testing.T) {
	runner := &fakeRunner{responses: probeFacts(map[string]string{"daemon_hosts": "yes", "listening": "no"})}
	_, err := Setup(context.Background(), options(runner))
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{"daemon.json", `"tcp://127.0.0.1:2375"`, `remove "hosts"`} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want it to mention %s", err, want)
		}
	}
	if runner.ran("context create") {
		t.Error("context was created although nothing listens")
	}
}

func TestSetupDoesNotWaitWhenDockerIsNotInstalled(t *testing.T) {
	runner := &fakeRunner{responses: probeFacts(map[string]string{"docker": "none", "listening": "no"})}
	if _, err := Setup(context.Background(), options(runner)); err == nil {
		t.Fatal("expected a not-ready error")
	}
	probes := 0
	for _, c := range runner.calls {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			probes++
		}
	}
	if probes != 1 {
		t.Fatalf("probes = %d; there is nothing to wait for when Docker is not installed", probes)
	}
}

// foundEngines answers like the runner's own engine selection.
type foundEngines map[string]execution.Resolution

func (foundEngines) ClientVersion(context.Context) (string, error) { return "", nil }
func (foundEngines) InspectContexts(context.Context) ([]execution.EngineInfo, error) {
	return nil, nil
}
func (f foundEngines) ResolveEngine(_ context.Context, targetOS string) execution.Resolution {
	if found, ok := f[targetOS]; ok {
		return found
	}
	return execution.Resolution{Err: "no reachable Docker context"}
}

func works(name, host string) execution.Resolution {
	return execution.Resolution{Engine: execution.EngineInfo{Name: name, Host: host}, Why: "your current context"}
}

// withContexts answers like a Docker CLI that has these contexts, by endpoint.
func withContexts(contexts map[string]string, next func(call) (string, error)) func(call) (string, error) {
	return func(c call) (string, error) {
		if c.args == "context ls --format {{.Name}}" {
			var names []string
			for name := range contexts {
				names = append(names, name)
			}
			return strings.Join(names, "\n"), nil
		}
		if rest, ok := strings.CutPrefix(c.args, "context inspect "); ok {
			if host, ok := contexts[strings.Fields(rest)[0]]; ok {
				return host + "\n", nil
			}
		}
		if rest, ok := strings.CutPrefix(c.args, "--context "); ok && contexts[strings.Fields(rest)[0]] != "" {
			return "linux\n", nil
		}
		return next(c)
	}
}

func TestSetupUsesEnginesThatWorkAndCreatesNothing(t *testing.T) {
	linux := works("my-linux", "tcp://127.0.0.1:2375")
	linux.Distro = "Work"
	runner := &fakeRunner{responses: healthy}
	opts := options(runner)
	opts.Engines = foundEngines{"linux": linux, "windows": works("my-windows", "npipe:////./pipe/mine")}
	result, err := Setup(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Distro: "Work", LinuxContext: "my-linux", WindowsContext: "my-windows"}); result != want {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if runner.ran("context create") || runner.ran("wsl.exe") || runner.ran("-SwitchWindowsEngine") {
		t.Errorf("setup arranged engines although both work: %v", runner.calls)
	}
}

func TestSetupDoesNotSwitchADockerDesktopThatRunsLinux(t *testing.T) {
	linux := works("desktop-linux", "npipe:////./pipe/dockerDesktopLinuxEngine")
	linux.Desktop = true
	runner := &fakeRunner{responses: healthy}
	opts := options(runner)
	opts.Engines = foundEngines{"linux": linux}
	result, err := Setup(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if result.LinuxContext != "desktop-linux" || result.WindowsContext != "" || !strings.Contains(result.Pending, "second engine") {
		t.Fatalf("result = %+v, want Linux ready and Windows explained", result)
	}
	if runner.ran("-SwitchWindowsEngine") {
		t.Error("Docker Desktop was switched away from Linux")
	}
	opts.LinuxOnly = true
	if result, err := Setup(context.Background(), opts); err != nil || result.Pending != "" {
		t.Fatalf("--linux-only: result = %+v, err = %v; want nothing left to do", result, err)
	}
}

func TestSetupUsesWSLWhenAskedAlthoughAnotherEngineWorks(t *testing.T) {
	linux := works("desktop-linux", "npipe:////./pipe/dockerDesktopLinuxEngine")
	linux.Desktop = true
	opts := options(&fakeRunner{responses: healthy})
	opts.Engines = foundEngines{"linux": linux}
	opts.Distro = "Ubuntu-24.04"
	result, err := Setup(context.Background(), opts)
	if err != nil || result.Distro != "Ubuntu-24.04" || result.LinuxContext != linuxContextName || result.WindowsContext != desktopContextName {
		t.Fatalf("result = %+v, err = %v; want the engine in WSL and Docker Desktop for Windows", result, err)
	}
}

func TestSetupKeepsAConfiguredWSLEngineThatIsStopped(t *testing.T) {
	runner := &fakeRunner{responses: withContexts(map[string]string{"mine": "tcp://localhost:2400"}, healthy)}
	opts := options(runner)
	opts.LinuxOnly = true
	opts.Current = config.DockerConfig{Contexts: map[string]string{"linux": "mine"}, WSLDistro: "Ubuntu-24.04"}
	opts.Engines = foundEngines{"linux": {Configured: true, Err: "not running"}}
	result, err := Setup(context.Background(), opts)
	if err != nil {
		t.Fatal(err)
	}
	if want := (Result{Distro: "Ubuntu-24.04", LinuxContext: "mine", KeptLinux: true}); result != want {
		t.Fatalf("result = %+v, want %+v", result, want)
	}
	if !runner.ran("-- bash -s -- 2400") || runner.ran("context create") {
		t.Errorf("the distro was not checked on the context's own port, or a context was created: %v", runner.calls)
	}
}

func TestSetupDoesNotReplaceAConfiguredEngineThatFails(t *testing.T) {
	runner := &fakeRunner{responses: withContexts(map[string]string{"mine": "npipe:////./pipe/mine"}, healthy)}
	opts := options(runner)
	opts.Current = config.DockerConfig{Contexts: map[string]string{"linux": "mine"}}
	opts.Engines = foundEngines{"linux": {Configured: true, Err: "not running"}}
	if _, err := Setup(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "docker.contexts.linux") {
		t.Fatalf("err = %v, want the setting named", err)
	}
	// A setting that names no context at all has nothing to keep.
	opts.Current.Contexts["linux"] = "gone"
	if result, err := Setup(context.Background(), opts); err != nil || result.LinuxContext != linuxContextName || result.KeptLinux {
		t.Fatalf("result = %+v, err = %v; want a new context", result, err)
	}

	opts.Current.Contexts = map[string]string{"windows": "mine"}
	opts.Engines = foundEngines{"linux": works("a", "tcp://127.0.0.1:2375"), "windows": {Configured: true, Err: "not running"}}
	result, err := Setup(context.Background(), opts)
	if err != nil || result.LinuxContext != "a" || result.WindowsContext != "mine" || !result.KeptWindows ||
		!strings.Contains(result.Pending, "docker.contexts.windows") {
		t.Fatalf("result = %+v, err = %v; want Linux ready and the Windows setting kept and named", result, err)
	}
}

func TestSetupReusesAContextForTheSameEngine(t *testing.T) {
	runner := &fakeRunner{responses: withContexts(map[string]string{"older-name": "tcp://localhost:2375"}, healthy)}
	opts := options(runner)
	opts.LinuxOnly = true
	result, err := Setup(context.Background(), opts)
	if err != nil || result.LinuxContext != "older-name" || runner.ran("context create") {
		t.Fatalf("result = %+v, err = %v; want the existing context", result, err)
	}
}

func TestSetupNeverRepointsAContext(t *testing.T) {
	runner := &fakeRunner{responses: withContexts(map[string]string{"linux": "ssh://build@example.com"}, healthy)}
	opts := options(runner)
	opts.LinuxOnly = true
	_, err := Setup(context.Background(), opts)
	if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "ssh://build@example.com") {
		t.Fatalf("err = %v, want the clash explained", err)
	}
	if runner.ran("context create") || runner.ran("context update") {
		t.Errorf("a context was changed: %v", runner.calls)
	}
}

func TestSetupOnLinuxHostUsesAnyContextThatWorks(t *testing.T) {
	opts := linuxOptions(func(call) (string, error) { return "", errors.New("Cannot connect to the Docker daemon") })
	opts.Engines = foundEngines{"linux": works("rootless", "unix:///run/user/1000/docker.sock")}
	if result, err := Setup(context.Background(), opts); err != nil || result != (Result{}) {
		t.Fatalf("result = %+v, err = %v; want nothing to do", result, err)
	}
}
