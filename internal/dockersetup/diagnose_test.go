package dockersetup

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/config"
	"app/internal/execution"
	"app/internal/product"
)

type fakeEngines struct {
	version  string
	contexts []execution.EngineInfo
	resolve  map[string]execution.Resolution
}

func (f fakeEngines) ClientVersion(context.Context) (string, error) {
	if f.version == "" {
		return "", errors.New("docker not found")
	}
	return f.version, nil
}
func (f fakeEngines) InspectContexts(context.Context) ([]execution.EngineInfo, error) {
	return f.contexts, nil
}
func (f fakeEngines) ResolveEngine(_ context.Context, targetOS string) execution.Resolution {
	if resolution, ok := f.resolve[targetOS]; ok {
		return resolution
	}
	return execution.Resolution{TargetOS: targetOS, Err: "no reachable Docker context serves " + targetOS + " containers"}
}

func serving(name, host, osType string, configured bool) execution.Resolution {
	return execution.Resolution{TargetOS: osType, Configured: configured,
		Engine: execution.EngineInfo{Name: name, Host: host, Local: true, Reachable: true, ServerOS: osType}}
}

var (
	scRunning = "SERVICE_NAME: " + product.DockerService + "\n        TYPE               : 10  WIN32_OWN_PROCESS\n        STATE              : 4  RUNNING\n"
	scStopped = "SERVICE_NAME: " + product.DockerService + "\n        STATE              : 1  STOPPED\n"
)

const scMissing = "[SC] EnumQueryServicesStatus:OpenService FAILED 1060:\nThe specified service does not exist as an installed service."

const wslStopped = "  NAME              STATE           VERSION\n* Ubuntu-24.04      Stopped         2\n  docker-desktop    Stopped         2\n"
const wslRunning = "  NAME              STATE           VERSION\n* Ubuntu-24.04      Running         2\n  docker-desktop    Stopped         2\n"

// readOnly fails the test if a diagnostic asked the runner to do anything that
// could change the machine.
func readOnly(t *testing.T, runner *fakeRunner) {
	t.Helper()
	for _, c := range runner.calls {
		allowed := false
		switch c.name {
		case "sc.exe":
			allowed = strings.HasPrefix(c.args, "query ")
		case "id", "systemctl":
			allowed = c.name == "id" || strings.HasPrefix(c.args, "is-active ")
		case "wsl.exe":
			// Listing, or the same read-only probe setup uses; never the configure script.
			allowed = strings.HasPrefix(c.args, "--list") ||
				(strings.Contains(c.stdin, "systemd=") && !strings.Contains(c.stdin, "systemctl restart") && !strings.Contains(c.stdin, "get.docker.com"))
		}
		if !allowed {
			t.Errorf("diagnostics ran a command that could change the machine: %s %s", c.name, c.args)
		}
	}
}

func diagnoseWindows(t *testing.T, sc, wsl string, engines fakeEngines, desktop string) (Report, *fakeRunner) {
	t.Helper()
	runner := &fakeRunner{responses: func(c call) (string, error) {
		switch {
		case c.name == "sc.exe":
			if strings.Contains(sc, "1060") {
				return "", errors.New(sc)
			}
			return sc, nil
		case c.name == "wsl.exe" && strings.HasPrefix(c.args, "--list"):
			return wsl, nil
		case c.name == "wsl.exe":
			return "systemd=yes\ndocker=/usr/bin/docker\ndesktop_integration=no\ndaemon_hosts=no\nlistening=yes\n", nil
		}
		return "", errors.New("unexpected call " + c.name + " " + c.args)
	}}
	return Diagnose(context.Background(), DiagnoseOptions{
		GOOS: "windows", GOARCH: "amd64", Runner: runner, Engines: engines,
		LookPath:          func(string) (string, error) { return `C:\bin\docker.exe`, nil },
		Stat:              func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		Getenv:            func(string) string { return "" },
		DesktopExecutable: func() string { return desktop },
	}), runner
}

func text(r Report) string {
	var out bytes.Buffer
	r.Write(&out)
	return out.String()
}

func TestDiagnoseWindowsWithNothingInstalledSaysHowToProceedAndStartsNothing(t *testing.T) {
	report, runner := diagnoseWindows(t, scMissing, wslStopped, fakeEngines{version: "Docker version 29"}, "")
	out := text(report)
	if report.Ready() {
		t.Fatal("a host with no engine reported ready")
	}
	for _, want := range []string{
		"not installed", // native service
		"neither the native engine nor Docker Desktop is installed",
		"looking inside would start it", // stopped WSL distro is not probed
		`scripts\setup-docker.ps1`,
		"linux    NOT READY",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
	if runner.ran("bash -s") {
		t.Error("a stopped WSL distro was probed, which would have started it")
	}
	readOnly(t, runner)
}

func TestDiagnoseWindowsReadyWithNativeEngineBeatingDockerDesktop(t *testing.T) {
	engines := fakeEngines{version: "Docker version 29", resolve: map[string]execution.Resolution{
		"linux":   serving(linuxContextName, "tcp://127.0.0.1:2375", "linux", true),
		"windows": serving(windowsContextName, nativePipe, "windows", true),
	}}
	report, runner := diagnoseWindows(t, scRunning, wslRunning, engines, `C:\Program Files\Docker\Docker\Docker Desktop.exe`)
	out := text(report)
	if !report.Ready() {
		t.Fatalf("report not ready:\n%s", out)
	}
	for _, want := range []string{"the native engine (installed, so it wins over Docker Desktop)", "listening on 127.0.0.1:2375: yes", "linux    ready", "windows  ready"} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
	readOnly(t, runner)
}

func TestDiagnoseCallsDaemonHostsAConflictOnlyWithoutTheListener(t *testing.T) {
	for listening, conflict := range map[string]bool{"yes": false, "no": true} {
		runner := &fakeRunner{responses: func(c call) (string, error) {
			switch {
			case c.name == "sc.exe":
				return "", errors.New(scMissing)
			case strings.HasPrefix(c.args, "--list"):
				return wslRunning, nil
			}
			return probeFacts(map[string]string{"daemon_hosts": "yes", "listening": listening})(c)
		}}
		out := text(Diagnose(context.Background(), DiagnoseOptions{
			GOOS: "windows", Runner: runner, Engines: fakeEngines{},
			LookPath:          func(string) (string, error) { return "", errNotFound() },
			Stat:              func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			Getenv:            func(string) string { return "" },
			DesktopExecutable: func() string { return "" },
		}))
		if !strings.Contains(out, `daemon.json sets "hosts": yes`) || strings.Contains(out, "conflict") != conflict {
			t.Errorf("listening=%s: want conflict %v in:\n%s", listening, conflict, out)
		}
	}
}

func TestDiagnoseWindowsFallsBackToDockerDesktop(t *testing.T) {
	report, _ := diagnoseWindows(t, scMissing, wslStopped, fakeEngines{}, `C:\Program Files\Docker\Docker\Docker Desktop.exe`)
	if out := text(report); !strings.Contains(out, "Docker Desktop (installed; the native engine is not)") {
		t.Errorf("report does not say Docker Desktop would be used:\n%s", out)
	}
}

func TestDiagnoseWindowsStoppedNativeEngineSaysHowToStartIt(t *testing.T) {
	notRunning := "nothing answers at " + nativePipe + " (the engine is not running)"
	engines := fakeEngines{resolve: map[string]execution.Resolution{
		"linux": serving(linuxContextName, "tcp://127.0.0.1:2375", "linux", true),
		"windows": {TargetOS: "windows", Configured: true,
			Engine: execution.EngineInfo{Name: windowsContextName, Host: nativePipe, Local: true, Err: notRunning},
			Err:    notRunning},
	}}
	report, _ := diagnoseWindows(t, scStopped, wslRunning, engines, "")
	out := text(report)
	if report.Ready() {
		t.Fatalf("a stopped native engine reported ready:\n%s", out)
	}
	if !strings.Contains(out, "sc.exe start "+product.DockerService) || !strings.Contains(out, "stopped") {
		t.Errorf("report does not say how to start the stopped engine:\n%s", out)
	}
}

func TestDiagnoseShowsDesktopInstallScopeAndConfigError(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if c.name == "wsl.exe" {
			return "", errors.New("wsl not installed")
		}
		return "", errors.New(scMissing)
	}}
	exe := `C:\Users\me\AppData\Local\Programs\DockerDesktop\Docker Desktop.exe`
	report := Diagnose(context.Background(), DiagnoseOptions{
		GOOS: "windows", Runner: runner, Engines: fakeEngines{},
		Workspace: `C:\ws`, ConfigError: "parse config file: bad yaml",
		LookPath:          func(string) (string, error) { return "", errNotFound() },
		Stat:              func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		Getenv:            func(k string) string { return map[string]string{"LOCALAPPDATA": `C:\Users\me\AppData\Local`}[k] },
		DesktopExecutable: func() string { return exe },
	})
	out := text(report)
	for _, want := range []string{"this user only", "DockerCli.exe not found", "config error: parse config file: bad yaml", "docker on PATH: not found", "wsl --install"} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
}

func errNotFound() error { return errors.New("not found") }

func TestDiagnoseLinuxHost(t *testing.T) {
	socket := filepath.Join(t.TempDir(), "docker.sock")
	if err := os.WriteFile(socket, nil, 0o660); err != nil {
		t.Fatal(err)
	}
	runner := &fakeRunner{responses: func(c call) (string, error) {
		switch c.name {
		case "id":
			return "matt sudo docker\n", nil
		case "systemctl":
			return "active\n", nil
		}
		return "", errors.New("unexpected call " + c.name)
	}}
	engines := fakeEngines{version: "Docker version 29", resolve: map[string]execution.Resolution{
		"linux": serving("default", "unix:///var/run/docker.sock", "linux", false)}}
	report := Diagnose(context.Background(), DiagnoseOptions{
		GOOS: "linux", GOARCH: "amd64", Runner: runner, Engines: engines,
		LookPath: func(string) (string, error) { return "/usr/bin/docker", nil },
		Stat: func(path string) (os.FileInfo, error) {
			if path == "/var/run/docker.sock" {
				return os.Stat(socket)
			}
			return nil, os.ErrNotExist
		},
		Getenv: func(string) string { return "" },
	})
	out := text(report)
	if !report.Ready() {
		t.Fatalf("a working Linux host reported not ready:\n%s", out)
	}
	for _, want := range []string{"Linux containers only", "in the docker group: yes", `systemd unit "docker": active`, "windows  not available", "cannot run Windows containers"} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
	readOnly(t, runner)
}

func TestDiagnoseLinuxHostWithoutDockerPointsToTheScript(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) { return "", errors.New("nope") }}
	report := Diagnose(context.Background(), DiagnoseOptions{
		GOOS: "linux", Runner: runner, Engines: fakeEngines{},
		LookPath: func(string) (string, error) { return "", errors.New("not found") },
		Stat:     func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		Getenv:   func(string) string { return "" },
	})
	if report.Ready() || !strings.Contains(text(report), "scripts/setup-docker.sh") {
		t.Fatalf("report = %s; want not ready, pointing at the script", text(report))
	}
}

func TestDiagnoseShowsConfiguredSettingsAndServices(t *testing.T) {
	cfg := config.Config{ExecutionBackend: config.ExecutionDocker, Docker: config.DockerConfig{
		Engine: config.EngineNative, WSLDistro: "Ubuntu",
		Contexts: map[string]string{"linux": "a", "windows": "b"},
		Services: map[string]string{"windows": "my-engine"},
	}}
	runner := &fakeRunner{responses: func(c call) (string, error) {
		switch {
		case c.name == "sc.exe" && strings.Contains(c.args, "my-engine"):
			return "STATE              : 4  RUNNING\n", nil
		case c.name == "sc.exe":
			return "", errors.New(scMissing)
		}
		return "", errors.New("wsl unavailable")
	}}
	report := Diagnose(context.Background(), DiagnoseOptions{
		GOOS: "windows", Runner: runner, Engines: fakeEngines{}, Workspace: `C:\ws`, Config: cfg,
		LookPath:          func(string) (string, error) { return "", errors.New("x") },
		Stat:              func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
		Getenv:            func(string) string { return "" },
		DesktopExecutable: func() string { return "" },
	})
	out := text(report)
	for _, want := range []string{"docker.engine: native", "linux=a, windows=b", "docker.wsl_distro: Ubuntu", "windows=my-engine", `configured service "my-engine": running`} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
}

func TestDiagnoseSaysAStoppedEngineStartsItselfDuringABuild(t *testing.T) {
	stopped := func(name, host, osType string) execution.Resolution {
		reason := "nothing answers at " + host + " (the engine is not running)"
		return execution.Resolution{TargetOS: osType, Configured: true, Err: reason,
			Engine: execution.EngineInfo{Name: name, Host: host, Local: true, Err: reason}}
	}
	engines := fakeEngines{resolve: map[string]execution.Resolution{
		"linux":   stopped(linuxContextName, "tcp://127.0.0.1:2375", "linux"),
		"windows": stopped("desktop-windows", "npipe:////./pipe/dockerDesktopWindowsEngine", "windows"),
	}}
	report, _ := diagnoseWindows(t, scMissing, wslStopped, engines, `C:\Program Files\Docker\Docker\Docker Desktop.exe`)
	out := text(report)
	if report.Ready() {
		t.Fatal("stopped engines reported ready; the exit status describes the state right now")
	}
	for _, want := range []string{"A build starts it itself", "wsl -d Ubuntu-24.04 -u root -- systemctl start docker", "docker desktop start"} {
		if !strings.Contains(out, want) {
			t.Errorf("report does not mention %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "fix: run `"+product.Name+" setup docker`") {
		t.Errorf("a stopped but set-up engine was sent back through setup:\n%s", out)
	}
}

func TestDiagnoseSaysHowToStartDockerDesktopsStoppedWindowsService(t *testing.T) {
	reason := `its Windows service "docker" is stopped`
	engines := fakeEngines{resolve: map[string]execution.Resolution{
		"linux": serving(linuxContextName, "tcp://127.0.0.1:2375", "linux", true),
		"windows": {TargetOS: "windows", Configured: true, Err: reason, Engine: execution.EngineInfo{
			Name: "desktop-windows", Host: "npipe:////./pipe/dockerDesktopWindowsEngine", Local: true, Err: reason, StoppedService: "docker"}},
	}}
	report, _ := diagnoseWindows(t, scMissing, wslStopped, engines, `C:\Program Files\Docker\Docker\Docker Desktop.exe`)
	out := text(report)
	if !strings.Contains(out, "Administrator terminal, run `sc.exe start docker`") || strings.Contains(out, "A build starts it itself") {
		t.Errorf("report does not give the one fix that works:\n%s", out)
	}
}

func TestDiagnoseDoesNotExpectWindowsAfterALinuxOnlySetup(t *testing.T) {
	desktop := `C:\Program Files\Docker\Docker\Docker Desktop.exe`
	engines := fakeEngines{resolve: map[string]execution.Resolution{
		"linux": serving(linuxContextName, "tcp://127.0.0.1:2375", "linux", true)}}
	diagnose := func(contexts map[string]string, workspace bool) Report {
		options := DiagnoseOptions{
			GOOS: "windows", Engines: engines, Config: config.Config{Docker: config.DockerConfig{Contexts: contexts}},
			Runner: &fakeRunner{responses: func(c call) (string, error) {
				if c.name == "sc.exe" {
					return "", errors.New(scMissing)
				}
				return "", errors.New("wsl unavailable")
			}},
			LookPath:          func(string) (string, error) { return "", errors.New("x") },
			Stat:              func(string) (os.FileInfo, error) { return nil, os.ErrNotExist },
			Getenv:            func(string) string { return "" },
			DesktopExecutable: func() string { return desktop },
		}
		if workspace {
			options.Workspace = `C:\ws`
		}
		return Diagnose(context.Background(), options)
	}

	// Saved settings with only a Linux engine: Docker Desktop being installed must not make Windows expected.
	linuxOnly := diagnose(map[string]string{"linux": linuxContextName}, true)
	if !linuxOnly.Ready() {
		t.Fatalf("a --linux-only setup with a working Linux engine reported not ready:\n%s", text(linuxOnly))
	}
	// A Windows context in the settings means Windows builds are wanted, so it counts again.
	both := diagnose(map[string]string{"linux": linuxContextName, "windows": "desktop-windows"}, true)
	if both.Ready() {
		t.Fatal("a configured but unreachable Windows engine reported ready")
	}
	// With no workspace there is no choice to honour, so an installed Docker Desktop still implies Windows builds.
	if diagnose(nil, false).Ready() {
		t.Fatal("with no workspace and Docker Desktop installed, an unreachable Windows engine reported ready")
	}
}
