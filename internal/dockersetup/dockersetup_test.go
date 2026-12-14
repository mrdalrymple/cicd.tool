package dockersetup

import (
	"context"
	"errors"
	"strings"
	"testing"

	"cicd/internal/product"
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
		return "systemd=yes\ndocker=/usr/bin/docker\ndesktop_integration=no\ndaemon_hosts=no\nlistening=no\n", nil
	case c.name == "wsl.exe":
		return "", nil
	case strings.Contains(c.args, "context inspect"):
		return "", errors.New("no such context")
	case strings.Contains(c.args, "context create"):
		return "", nil
	case strings.Contains(c.args, "--context "+product.DockerContext):
		return "linux\n", nil
	case strings.Contains(c.args, "--context desktop-windows"):
		return "windows\n", nil
	}
	return "", errors.New("unexpected call " + c.name + " " + c.args)
}

func options(runner *fakeRunner) Options {
	return Options{Runner: runner, GOOS: "windows", Yes: true}
}

func TestSetupSelectsDefaultWSL2DistroAndCreatesContext(t *testing.T) {
	runner := &fakeRunner{responses: healthy}
	result, err := Setup(context.Background(), options(runner))
	if err != nil {
		t.Fatal(err)
	}
	if result.Distro != "Ubuntu-24.04" || result.LinuxContext != product.DockerContext || result.WindowsContext != "desktop-windows" {
		t.Fatalf("result = %+v", result)
	}
	if !runner.ran("-d Ubuntu-24.04 -u root -- bash -s -- 2375") {
		t.Error("configure script was not run in the selected distro with the port")
	}
	if !runner.ran("context create " + product.DockerContext + " --docker host=tcp://127.0.0.1:2375") {
		t.Error("Linux context was not created")
	}
	if runner.ran("-SwitchWindowsEngine") {
		t.Error("Docker Desktop was switched although it already serves Windows")
	}
}

func TestSetupRejectsNonWindowsHost(t *testing.T) {
	opts := options(&fakeRunner{responses: healthy})
	opts.GOOS = "linux"
	if _, err := Setup(context.Background(), opts); err == nil {
		t.Fatal("expected an error on a non-Windows host")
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

func TestSetupDeclinedInstallChangesNothing(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			return "systemd=yes\ndocker=none\ndesktop_integration=no\ndaemon_hosts=no\n", nil
		}
		return healthy(c)
	}}
	opts := options(runner)
	opts.Yes = false
	opts.In = strings.NewReader("n\n")
	if _, err := Setup(context.Background(), opts); err == nil {
		t.Fatal("expected an error when the install is declined")
	}
	if runner.ran("get.docker.com") {
		t.Error("installer ran without confirmation")
	}
}

func TestSetupInstallsDockerWhenMissingAndConfirmed(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if c.name == "wsl.exe" && strings.Contains(c.stdin, "systemd=") {
			return "systemd=yes\ndocker=none\ndesktop_integration=no\ndaemon_hosts=no\n", nil
		}
		return healthy(c)
	}}
	if _, err := Setup(context.Background(), options(runner)); err != nil {
		t.Fatal(err)
	}
	installed := false
	for _, c := range runner.calls {
		installed = installed || strings.Contains(c.stdin, "get.docker.com")
	}
	if !installed {
		t.Error("Docker Engine was not installed")
	}
}

func TestSetupReportsUnreachableLinuxEngine(t *testing.T) {
	runner := &fakeRunner{responses: func(c call) (string, error) {
		if strings.Contains(c.args, "--context "+product.DockerContext) {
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
	distros := parseDistros(distroList)
	if len(distros) != 3 || !distros[0].isDflt || distros[0].name != "Ubuntu-24.04" || distros[2].version != "1" {
		t.Fatalf("distros = %+v", distros)
	}
}
