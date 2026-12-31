package execution

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/product"
)

func TestDockerCLIReadinessReportsMissingExecutable(t *testing.T) {
	docker := DockerCLI{Executable: filepath.Join(t.TempDir(), "missing-docker")}

	err := docker.CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Docker CLI is unavailable") ||
		!strings.Contains(err.Error(), "Install Docker") {
		t.Fatalf("readiness error = %v; want missing Docker CLI and installation guidance", err)
	}
}

func TestDockerStartInstructionsArePlatformSpecific(t *testing.T) {
	for _, testCase := range []struct {
		name   string
		docker *DockerCLI
		target string
		want   []string
		unwant []string
	}{
		{name: "windows", docker: &DockerCLI{goos: "windows"}, want: []string{"setup docker", "Docker Desktop from the Start menu"}},
		{name: "windows native engine", docker: &DockerCLI{goos: "windows", Engine: config.EngineNative}, target: "windows",
			want: []string{"sc.exe start " + product.DockerService, "Administrator"}},
		{name: "windows native, Linux engine is the one down", docker: &DockerCLI{goos: "windows", Engine: config.EngineNative, WSLDistro: "Ubuntu"}, target: "linux",
			want: []string{"wsl -d Ubuntu -u root -- systemctl start docker"}, unwant: []string{"sc.exe"}},
		{name: "darwin", docker: &DockerCLI{goos: "darwin"}, want: []string{"open -a Docker"}},
		{name: "linux", docker: &DockerCLI{goos: "linux"}, want: []string{"sudo systemctl start docker", "scripts/setup-docker.sh"}},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			instructions := testCase.docker.startInstructions(testCase.target)
			for _, want := range testCase.want {
				if !strings.Contains(instructions, want) {
					t.Errorf("instructions = %q; want %q", instructions, want)
				}
			}
			for _, unwant := range testCase.unwant {
				if strings.Contains(instructions, unwant) {
					t.Errorf("instructions = %q; must not mention %q", instructions, unwant)
				}
			}
		})
	}
}

func TestNativeWindowsEngineIsStartedAsAService(t *testing.T) {
	ready := false
	var started []string
	docker := &DockerCLI{
		goos:     "windows",
		Engine:   config.EngineNative,
		Contexts: map[string]string{"windows": "native-windows"},
		startCmd: func(_ context.Context, name string, args ...string) error {
			started = append(started, name+" "+strings.Join(args, " "))
			ready = true
			return nil
		},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "context inspect native-windows":
				return []byte(`[{"Endpoints":{"docker":{"Host":"npipe:////./pipe/docker_engine"}}}]`), nil
			case "--context native-windows info --format {{.OSType}}":
				if ready {
					return []byte("windows"), nil
				}
				return nil, errors.New("pipe not found")
			}
			t.Fatalf("unexpected Docker command: %v (Docker Desktop must not be launched for a native engine)", args)
			return nil, nil
		},
	}
	if err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 || started[0] != "sc.exe start "+product.DockerService {
		t.Fatalf("start commands = %q; want one `sc.exe start %s`", product.DockerService, started)
	}
}

func TestNativeWindowsEngineStartFailureNamesAdministrator(t *testing.T) {
	docker := &DockerCLI{
		goos:     "windows",
		Engine:   config.EngineNative,
		Contexts: map[string]string{"windows": "native-windows"},
		startCmd: func(context.Context, string, ...string) error { return errors.New("Access is denied") },
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "context" {
				return []byte(`[{"Endpoints":{"docker":{"Host":"npipe:////./pipe/docker_engine"}}}]`), nil
			}
			return nil, errors.New("pipe not found")
		},
	}
	err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Administrator") || !strings.Contains(err.Error(), "setup docker") {
		t.Fatalf("err = %v; want Administrator and setup guidance", err)
	}
}

func TestLinuxHostExplainsItCannotRunWindowsStages(t *testing.T) {
	docker := &DockerCLI{
		goos: "linux",
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "context ls --format {{.Name}}":
				return []byte("default\n"), nil
			case "context show":
				return []byte("default\n"), nil
			case "context inspect default":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case "--context default info --format {{.OSType}}":
				return []byte("linux"), nil
			}
			t.Fatalf("unexpected Docker command: %v", args)
			return nil, nil
		},
	}
	err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "can only run Linux containers") || !strings.Contains(err.Error(), "Kubernetes") {
		t.Fatalf("err = %v; want the Linux-host limitation, not a generic daemon message", err)
	}
	if kind, subject := build.ClassifyBlocked(err); kind != build.BlockedPlatform || subject != "windows/amd64" {
		t.Fatalf("blocked by %q %q, want the platform", kind, subject)
	}
	if docker.Supports("windows") || !docker.Supports("linux") {
		t.Fatal("a Linux host supports Linux containers only")
	}
	configured := &DockerCLI{goos: "linux", Contexts: map[string]string{"windows": "win"},
		runCommand: func(context.Context, string, ...string) ([]byte, error) { return nil, errors.New("down") }}
	err = configured.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background())
	if kind, _ := build.ClassifyBlocked(err); err == nil || kind != build.BlockedInfrastructure {
		t.Fatalf("a configured engine that is down is blocked by %q (%v), want infrastructure", kind, err)
	}
	if err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatalf("Linux stage on a Linux host = %v; want success", err)
	}
}

func TestMissingDockerCLIPointsToSetup(t *testing.T) {
	for goos, want := range map[string]string{
		"windows": "setup docker",
		"linux":   "scripts/setup-docker.sh",
	} {
		docker := DockerCLI{goos: goos, Executable: filepath.Join(t.TempDir(), "missing-docker")}
		err := docker.CheckBuildReadiness(context.Background())
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: err = %v; want it to mention %q", goos, err, want)
		}
	}
}

func TestDockerReadinessAttemptsStartupOnceAndWaitsForDaemon(t *testing.T) {
	daemonReady := false
	startCalls := 0
	startMessages := 0
	docker := &DockerCLI{
		Contexts: map[string]string{"linux": "linux-engine"},
		OnStart:  func() { startMessages++ },
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "context inspect linux-engine":
				host := "unix:///home/test/.docker/desktop/docker.sock"
				if runtime.GOOS == "windows" {
					host = "npipe:////./pipe/docker_engine"
				} else if runtime.GOOS == "darwin" {
					host = "unix:///Users/test/.docker/desktop/docker.sock"
				}
				return []byte(`[{"Endpoints":{"docker":{"Host":"` + host + `"}}}]`), nil
			case "--context linux-engine info --format {{.OSType}}":
				if daemonReady {
					return []byte("linux"), nil
				}
				return nil, errors.New("daemon unavailable")
			case "desktop start --detach":
				startCalls++
				daemonReady = true
				return nil, nil
			default:
				t.Fatalf("unexpected Docker command: %v", args)
				return nil, nil
			}
		},
	}

	linuxDocker := docker.ForPlatform("linux/amd64")
	if err := linuxDocker.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatalf("readiness after automatic start = %v; want success", err)
	}
	if startCalls != 1 || startMessages != 1 {
		t.Fatalf("start calls/messages = %d/%d; want 1/1", startCalls, startMessages)
	}

	daemonReady = false
	err := linuxDocker.CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Automatic startup was already attempted") {
		t.Fatalf("readiness after daemon stopped again = %v; want actionable failure", err)
	}
	if startCalls != 1 {
		t.Fatalf("start calls after retry = %d; want only one attempt", startCalls)
	}

	docker.now = func() time.Time { return time.Now().Add(dockerStartRetryAfter) }
	if err := linuxDocker.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatalf("readiness after the retry interval = %v; want a new start attempt", err)
	}
	if startCalls != 2 {
		t.Fatalf("start calls after the retry interval = %d; want 2", startCalls)
	}
}

// bootingWSLEngine is a stopped WSL engine whose start command works from the
// given try on, and which answers from the given check on after that.
func bootingWSLEngine(t *testing.T, startsAtTry, answersAtCheck int) (docker *DockerCLI, tries *int) {
	tries = new(int)
	checks, up := 0, false
	var mu sync.Mutex
	answer := engineDownThenUp(t, "wsl-engine", "tcp://127.0.0.1:2375", "linux", &up)
	return &DockerCLI{
		goos: "windows", Contexts: map[string]string{"linux": "wsl-engine"}, WSLDistro: "Ubuntu",
		StartTimeout: 10 * time.Second, startInterval: time.Millisecond,
		startCmd: func(context.Context, string, ...string) error {
			mu.Lock()
			defer mu.Unlock()
			if *tries++; *tries < startsAtTry {
				return errors.New("System has not been booted with systemd")
			}
			return nil
		},
		runCommand: func(ctx context.Context, exe string, args ...string) ([]byte, error) {
			mu.Lock()
			defer mu.Unlock()
			if slices.Contains(args, "info") && *tries >= startsAtTry {
				checks++
				up = checks >= answersAtCheck
			}
			return answer(ctx, exe, args...)
		},
		holdDistro: func(string) (<-chan struct{}, error) { return make(chan struct{}), nil },
	}, tries
}

func TestStartupWaitsForWSLToBootAndForTheEngineToAnswer(t *testing.T) {
	for name, check := range map[string]func(*DockerCLI) error{
		"worker": func(d *DockerCLI) error { return d.CheckBuildReadiness(context.Background()) },
		"build": func(d *DockerCLI) error {
			return d.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
		},
	} {
		docker, tries := bootingWSLEngine(t, 3, 4)
		if err := check(docker); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if *tries != 3 {
			t.Errorf("%s: start commands = %d, want 3: again while WSL boots, and not after one worked", name, *tries)
		}
	}
}

func TestStartupReportsWhyAnEngineNeverCameUp(t *testing.T) {
	for want, startsAtTry := range map[string]int{"not been booted with systemd": 1 << 30, "daemon unavailable": 1} {
		docker, _ := bootingWSLEngine(t, startsAtTry, 1<<30)
		docker.StartTimeout = 50 * time.Millisecond
		err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
		if err == nil || !strings.Contains(err.Error(), "did not answer within 50ms") || !strings.Contains(err.Error(), want) {
			t.Errorf("err = %v, want the wait and %q", err, want)
		}
	}
}

func TestBuildsShareOneStartup(t *testing.T) {
	docker, tries := bootingWSLEngine(t, 1, 100)
	inBackground := func(ctx context.Context) <-chan error {
		result := make(chan error, 1)
		go func() { result <- docker.ForPlatform("linux/amd64").CheckBuildReadiness(ctx) }()
		return result
	}
	var results []<-chan error
	for range 4 {
		results = append(results, inBackground(context.Background()))
	}
	for _, result := range results {
		if err := <-result; err != nil {
			t.Errorf("a build did not wait for the engine that was starting: %v", err)
		}
	}
	if *tries != 1 {
		t.Errorf("start commands = %d, want 1", *tries)
	}
}

func TestCanceledBuildDoesNotFailTheOneWaitingWithIt(t *testing.T) {
	docker, _ := bootingWSLEngine(t, 1, 1)
	ctx, cancel := context.WithCancel(context.Background())
	inStart := make(chan struct{})
	start, first := docker.startCmd, true
	docker.startCmd = func(startup context.Context, name string, args ...string) error {
		if first {
			first = false
			close(inStart)
			<-startup.Done()
			return startup.Err()
		}
		return start(startup, name, args...)
	}
	canceled, waiting := make(chan error, 1), make(chan error, 1)
	engine := dockerEngineContext{name: "wsl-engine", host: "tcp://127.0.0.1:2375", os: "linux"}
	go func() { _, _, err := docker.startEngine(ctx, engine, 0); canceled <- err }()
	<-inStart
	go func() { _, _, err := docker.startEngine(context.Background(), engine, 0); waiting <- err }()
	cancel()
	if err := <-canceled; !errors.Is(err, context.Canceled) {
		t.Errorf("canceled build: %v", err)
	}
	if err := <-waiting; err != nil {
		t.Errorf("waiting build: %v", err)
	}
}

func TestWSLDistroIsHeldWhileLinuxEngineIsInUse(t *testing.T) {
	var holds []chan struct{}
	docker := &DockerCLI{
		Contexts:  map[string]string{"linux": "wsl-engine"},
		WSLDistro: "Ubuntu",
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "context" {
				return []byte(`[{"Endpoints":{"docker":{"Host":"tcp://127.0.0.1:2375"}}}]`), nil
			}
			return []byte("linux"), nil
		},
		holdDistro: func(string) (<-chan struct{}, error) {
			held := make(chan struct{})
			holds = append(holds, held)
			return held, nil
		},
	}
	check := func(want int) {
		t.Helper()
		if err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
			t.Fatal(err)
		}
		if len(holds) != want {
			t.Fatalf("WSL holders started = %d, want %d", len(holds), want)
		}
	}
	check(1)
	check(1)
	close(holds[0])
	check(2)
}

// A worker checks its engine before it claims a build. WSL stopping the engine
// between those checks once left builds waiting until the server restarted.
func TestIdleWorkerKeepsTheWSLEngineAndRestartsItForAWaitingBuild(t *testing.T) {
	up, waiting := true, false
	var waitingErr error
	starts := 0
	var holds []chan struct{}
	now := time.Now()
	docker := &DockerCLI{
		goos:       "windows",
		Contexts:   map[string]string{"linux": "wsl-engine"},
		WSLDistro:  "Ubuntu",
		runCommand: engineDownThenUp(t, "wsl-engine", "tcp://127.0.0.1:2375", "linux", &up),
		startCmd: func(context.Context, string, ...string) error {
			starts++
			up = true
			return nil
		},
		holdDistro: func(string) (<-chan struct{}, error) {
			held := make(chan struct{})
			holds = append(holds, held)
			return held, nil
		},
		now:          func() time.Time { return now },
		BuildWaiting: func(context.Context) (bool, error) { return waiting, waitingErr },
	}
	check := func(when string, ready bool, wantStarts, wantHolds int) {
		t.Helper()
		if err := docker.CheckBuildReadiness(context.Background()); (err == nil) != ready {
			t.Fatalf("%s: readiness = %v; want ready=%v", when, err, ready)
		}
		if starts != wantStarts || len(holds) != wantHolds {
			t.Fatalf("%s: starts=%d holds=%d; want %d and %d", when, starts, len(holds), wantStarts, wantHolds)
		}
	}
	stop := func() {
		up = false
		close(holds[len(holds)-1])
	}
	check("engine already up", true, 0, 1)
	check("still up", true, 0, 1)
	stop()
	check("first stop", true, 1, 2)
	stop()
	now = now.Add(2 * dockerStartRetryAfter)
	check("stopped again with nothing waiting", false, 1, 2)
	waitingErr = errors.New("database is closed")
	if err := docker.CheckBuildReadiness(context.Background()); err == nil || !strings.Contains(err.Error(), "database is closed") {
		t.Fatalf("readiness = %v; want the queue's error in it", err)
	}
	waiting, waitingErr = true, nil
	check("a build waits", true, 2, 3)
	stop()
	check("a build waits, but a start was just tried", false, 2, 3)
	now = now.Add(dockerStartRetryAfter)
	check("a build still waits a minute later", true, 3, 4)
}

// fakeContexts serves Docker contexts, by name, and records which engines were asked.
type fakeContext struct{ host, os, id, system string }

func fakeContexts(current string, contexts map[string]*fakeContext) func(context.Context, string, ...string) ([]byte, error) {
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch joined := strings.Join(args, " "); {
		case joined == "context show":
			return []byte(current), nil
		case joined == "context ls --format {{.Name}}":
			var names []string
			for name := range contexts {
				names = append(names, name)
			}
			return []byte(strings.Join(names, "\n")), nil
		case args[0] == "context":
			return []byte(`[{"Endpoints":{"docker":{"Host":"` + contexts[args[2]].host + `"}}}]`), nil
		case args[0] == "--context" && args[2] == "info":
			engine := contexts[args[1]]
			if engine.os == "" {
				return nil, errors.New("connection refused")
			}
			if strings.Contains(joined, "{{.ID}}") {
				return []byte(engine.id + "|" + engine.system), nil
			}
			return []byte(engine.os), nil
		case args[0] == "--context":
			return []byte("container"), nil
		}
		return nil, fmt.Errorf("unexpected Docker command: %v", args)
	}
}

func TestAnEngineIsChosenWhenSeveralWork(t *testing.T) {
	contexts := map[string]*fakeContext{
		"a": {host: "npipe:////./pipe/a"},
		"b": {host: "npipe:////./pipe/b", os: "linux"},
		"c": {host: "npipe:////./pipe/c", os: "linux"},
		"w": {host: "npipe:////./pipe/w", os: "windows"},
	}
	for current, want := range map[string]string{"c": "c", "a": "b", "w": "b"} {
		var notices []string
		docker := &DockerCLI{goos: "windows", runCommand: fakeContexts(current, contexts), OnNotice: func(text string) { notices = append(notices, text) }}
		for range 2 {
			if err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
				t.Fatal(err)
			}
		}
		if engine, _ := docker.contextForPlatform(context.Background(), "linux"); engine.name != want {
			t.Errorf("current %q: chose %q, want %q", current, engine.name, want)
		}
		if len(notices) != 1 || !strings.Contains(notices[0], `"`+want+`"`) {
			t.Errorf("current %q: notices = %q, want the choice once", current, notices)
		}
	}
}

func TestContextsThatDoNotAnswerAreNamed(t *testing.T) {
	contexts := map[string]*fakeContext{
		"desktop": {host: "npipe:////./pipe/w", os: "windows"},
		"mine":    {host: "tcp://127.0.0.1:2375"},
	}
	docker := &DockerCLI{goos: "windows", runCommand: fakeContexts("desktop", contexts),
		wslCommand: func(context.Context, ...string) (string, error) { return "", errors.New("WSL is not installed") }}
	err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), `"mine"`) || !strings.Contains(err.Error(), "docker.wsl_distro") {
		t.Fatalf("error = %v; it should name the stopped context and the settings that help", err)
	}
}

func TestADiscoveredEngineThatStopsIsReplacedByOneThatWorks(t *testing.T) {
	contexts := map[string]*fakeContext{
		"a": {host: "npipe:////./pipe/a", os: "linux"},
		"b": {host: "npipe:////./pipe/b", os: "linux"},
	}
	docker := &DockerCLI{goos: "windows", runCommand: fakeContexts("a", contexts)}
	for _, want := range []string{"a", "b"} {
		if err := docker.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
			t.Fatal(err)
		}
		if engine, _ := docker.contextForPlatform(context.Background(), "linux"); engine.name != want {
			t.Fatalf("chose %q, want %q", engine.name, want)
		}
		contexts["a"].os = ""
	}
}

// Nothing in a context says that its engine is in a WSL distro, but the runner
// has to translate paths for it and keep the distro running.
func TestTheDistroOfADiscoveredEngineIsFound(t *testing.T) {
	contexts := map[string]*fakeContext{
		// A Windows engine makes the worker ready; the Linux one must be held all the same.
		"desktop": {host: "npipe:////./pipe/w", os: "windows"},
		"mine":    {host: "tcp://127.0.0.1:2375", os: "linux", id: "id-2", system: "Ubuntu"},
	}
	var held, asked, told []string
	docker := &DockerCLI{goos: "windows", runCommand: fakeContexts("desktop", contexts),
		OnDistroFound: func(contextName, distro string) { told = append(told, contextName+" in "+distro) },
		wslCommand: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "--list" {
				return "docker-desktop\r\nOther\r\nWork\r\n", nil
			}
			asked = append(asked, args[1])
			return map[string]string{"Other": "id-1\n", "Work": "id-2\n"}[args[1]], nil
		},
		holdDistro: func(distro string) (<-chan struct{}, error) {
			held = append(held, distro)
			return make(chan struct{}), nil
		},
		wslPath: func(_ context.Context, distro, path string) (string, error) { return "/mnt/" + distro, nil },
	}
	for range 3 {
		if err := docker.CheckBuildReadiness(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if strings.Join(held, ",") != "Work" || strings.Join(asked, ",") != "Other,Work" {
		t.Fatalf("held %q after asking %q; want Work held once, each distro asked once, and never Docker Desktop's", held, asked)
	}
	if strings.Join(told, ",") != "mine in Work" {
		t.Errorf("told of %q, want the engine once", told)
	}
	linux := docker.ForPlatform("linux/amd64").(dockerPlatform)
	if mount, err := linux.bindMount(context.Background(), t.TempDir(), "/workspace"); err != nil || !strings.Contains(mount, "source=/mnt/Work") {
		t.Fatalf("mount = %q, %v; want a path of the distro", mount, err)
	}
	if found := docker.ResolveEngine(context.Background(), "linux"); found.Distro != "Work" || found.Desktop {
		t.Fatalf("resolution = %+v; want the distro", found)
	}

	contexts["mine"].id = "elsewhere"
	unknown := &DockerCLI{goos: "windows", runCommand: docker.runCommand, wslCommand: docker.wslCommand}
	if err := unknown.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if hint := unknown.unknownDistroHint(dockerEngineContext{name: "mine", host: "tcp://127.0.0.1:2375"}); !strings.Contains(hint, "docker.wsl_distro") {
		t.Fatalf("hint = %q; want the setting that helps", hint)
	}
	contexts["mine"].system = "Docker Desktop"
	desktop := &DockerCLI{goos: "windows", runCommand: docker.runCommand, wslCommand: docker.wslCommand}
	if found := desktop.ResolveEngine(context.Background(), "linux"); found.Distro != "" || !found.Desktop {
		t.Fatalf("resolution = %+v; want Docker Desktop, which needs no distro", found)
	}
}

func TestOnlyWindowsImagesAreKeptOffBuildKit(t *testing.T) {
	if env := builderEnv("windows/amd64"); len(env) != 1 || env[0] != "DOCKER_BUILDKIT=0" {
		t.Errorf("windows: %q", env)
	}
	for _, platform := range []string{"", "linux/amd64", "linux/arm64"} {
		if env := builderEnv(platform); len(env) != 0 {
			t.Errorf("%q: %q", platform, env)
		}
	}
}

func TestDockerPlatformRoutesBuildAndWindowsCommandsToConfiguredContext(t *testing.T) {
	var commands []string
	docker := &DockerCLI{
		Contexts: map[string]string{"windows": "windows-engine"},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			commands = append(commands, strings.Join(args, " "))
			switch {
			case strings.Join(args, " ") == "context inspect windows-engine":
				return []byte(`[{"Endpoints":{"docker":{"Host":"npipe:////./pipe/windows-engine"}}}]`), nil
			case strings.Contains(strings.Join(args, " "), "info --format {{.OSType}}"):
				return []byte("windows"), nil
			case strings.Contains(strings.Join(args, " "), "run --detach"):
				return []byte("windows-container"), nil
			case strings.Contains(strings.Join(args, " "), "build --platform windows/amd64"):
				return nil, nil
			case strings.Contains(strings.Join(args, " "), "powershell.exe"):
				return nil, nil
			default:
				t.Fatalf("unexpected Docker command: %v", args)
				return nil, nil
			}
		},
	}
	windowsDocker := docker.ForPlatform("windows/amd64")
	if err := windowsDocker.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := windowsDocker.Build(context.Background(), "context", "Dockerfile", "image", map[string]string{"b": "2", "a": "1"}, map[string]string{"Y": "2", "X": "r.example/"}, nil); err != nil {
		t.Fatal(err)
	}
	source, inbox := t.TempDir(), t.TempDir()
	container, err := windowsDocker.Start(context.Background(), "image", source, inbox)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := windowsDocker.Exec(context.Background(), container, "Write-Output 'ok'", nil); err != nil {
		t.Fatal(err)
	}

	for _, want := range []string{
		"--context windows-engine build --platform windows/amd64 --tag image --label a=1 --label b=2 --build-arg X=r.example/ --build-arg Y=2 --file",
		"--context windows-engine run --detach --rm --mount type=bind,source=" + source + `,target=C:\workspace` +
			" --mount type=bind,source=" + inbox + `,target=C:\inbox,readonly`,
		"--context windows-engine exec -i --workdir C:\\workspace windows-container powershell.exe -NoProfile -NonInteractive -Command",
	} {
		found := false
		for _, command := range commands {
			if strings.Contains(command, want) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("Docker commands %q do not include %q", commands, want)
		}
	}
}

func TestMountSourcesAreTranslatedForTheWSLEngine(t *testing.T) {
	var run string
	docker := &DockerCLI{
		Contexts:  map[string]string{"linux": "wsl-engine"},
		WSLDistro: "Ubuntu",
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] == "context" {
				return []byte(`[{"Endpoints":{"docker":{"Host":"tcp://127.0.0.1:2375"}}}]`), nil
			}
			run = strings.Join(args, " ")
			return []byte("container"), nil
		},
		wslPath: func(_ context.Context, _, path string) (string, error) {
			return "/mnt/c/" + filepath.Base(path), nil
		},
	}
	if _, err := docker.ForPlatform("linux/amd64").Start(context.Background(), "image", "source", "in,box"); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"--mount type=bind,source=/mnt/c/source,target=/workspace",
		`--mount type=bind,"source=/mnt/c/in,box",target=/inbox,readonly`,
	} {
		if !strings.Contains(run, want) {
			t.Errorf("run command %q does not include %q", run, want)
		}
	}
}

func TestRemoteDockerEnginesAreRejected(t *testing.T) {
	docker := &DockerCLI{
		Contexts: map[string]string{"linux": "elsewhere"},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			if args[0] != "context" {
				t.Fatalf("remote engine was used: %v", args)
			}
			return []byte(`[{"Endpoints":{"docker":{"Host":"ssh://build@example.com"}}}]`), nil
		},
	}
	for name, check := range map[string]func(context.Context) error{
		"stage":  docker.ForPlatform("linux/amd64").CheckBuildReadiness,
		"worker": docker.CheckBuildReadiness,
	} {
		if err := check(context.Background()); err == nil || !strings.Contains(err.Error(), "only Docker engines on this machine") {
			t.Errorf("%s readiness = %v; want remote engine rejection", name, err)
		}
	}
}

func TestDockerPlatformAutoDiscoversContextByServerOS(t *testing.T) {
	var commands []string
	docker := &DockerCLI{
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			commands = append(commands, joined)
			switch joined {
			case "context ls --format {{.Name}}":
				return []byte("linux-engine\nwindows-engine\n"), nil
			case "context show":
				return []byte("linux-engine\n"), nil
			case "context inspect linux-engine":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case "context inspect windows-engine":
				return []byte(`[{"Endpoints":{"docker":{"Host":"npipe:////./pipe/windows-engine"}}}]`), nil
			case "--context linux-engine info --format {{.OSType}}":
				return []byte("linux"), nil
			case "--context windows-engine info --format {{.OSType}}":
				return []byte("windows"), nil
			default:
				t.Fatalf("unexpected Docker command: %v", args)
				return nil, nil
			}
		},
	}

	if err := docker.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !containsCommand(commands, "--context windows-engine info --format {{.OSType}}") {
		t.Fatalf("Docker context discovery commands = %q; want Windows engine probe", commands)
	}
}

func containsCommand(commands []string, want string) bool {
	for _, command := range commands {
		if command == want {
			return true
		}
	}
	return false
}

func TestDockerCLIHoldsStdinOpenUntilCommandExits(t *testing.T) {
	if os.Getenv("STDIN_HELPER") == "1" {
		done := make(chan struct{})
		go func() {
			_, _ = io.Copy(io.Discard, os.Stdin)
			close(done)
		}()
		select {
		case <-done:
			fmt.Print("stdin closed early")
			os.Exit(3)
		case <-time.After(300 * time.Millisecond):
			fmt.Print("stdin held open")
			os.Exit(0)
		}
	}
	t.Setenv("STDIN_HELPER", "1")
	docker := DockerCLI{Executable: os.Args[0]}
	output, err := docker.run(context.Background(), "-test.run=TestDockerCLIHoldsStdinOpenUntilCommandExits")
	if err != nil {
		t.Fatalf("stdin was not held open: %v", err)
	}
	if !strings.Contains(string(output), "stdin held open") {
		t.Fatalf("unexpected output %q", output)
	}
}

// engineDownThenUp serves a context at host, reports it down until start runs, then up as osType.
func engineDownThenUp(t *testing.T, name, host, osType string, up *bool) func(context.Context, string, ...string) ([]byte, error) {
	t.Helper()
	return func(_ context.Context, _ string, args ...string) ([]byte, error) {
		switch strings.Join(args, " ") {
		case "context inspect " + name:
			return []byte(`[{"Endpoints":{"docker":{"Host":"` + host + `"}}}]`), nil
		case "--context " + name + " info --format {{.OSType}}":
			if *up {
				return []byte(osType), nil
			}
			return nil, errors.New("daemon unavailable")
		}
		t.Fatalf("unexpected Docker command: %v", args)
		return nil, nil
	}
}

func TestConfiguredServiceIsStartedByName(t *testing.T) {
	for name, testCase := range map[string]struct {
		docker  *DockerCLI
		target  string
		host    string
		osType  string
		wantCmd string
	}{
		"windows engine under a custom service": {
			docker: &DockerCLI{goos: "windows", Services: map[string]string{"windows": "my-engine"}},
			target: "windows/amd64", host: "npipe:////./pipe/mine", osType: "windows",
			wantCmd: "sc.exe start my-engine",
		},
		"linux engine on a custom socket": {
			docker: &DockerCLI{goos: "linux", Services: map[string]string{"linux": "my-docker"}},
			target: "linux/amd64", host: "unix:///var/run/mine.sock", osType: "linux",
			wantCmd: "systemctl start my-docker",
		},
		"rootless linux engine is a user unit": {
			docker: &DockerCLI{goos: "linux", Services: map[string]string{"linux": "docker"}},
			target: "linux/amd64", host: "unix:///run/user/1000/docker.sock", osType: "linux",
			wantCmd: "systemctl --user start docker",
		},
		"linux engine in WSL under a custom unit": {
			docker: &DockerCLI{goos: "windows", WSLDistro: "Ubuntu", Services: map[string]string{"linux": "moby"}},
			target: "linux/amd64", host: "tcp://127.0.0.1:2375", osType: "linux",
			wantCmd: "wsl.exe -d Ubuntu -u root -- systemctl start moby",
		},
	} {
		t.Run(name, func(t *testing.T) {
			up := false
			var started []string
			docker := testCase.docker
			docker.Contexts = map[string]string{strings.SplitN(testCase.target, "/", 2)[0]: "mine"}
			docker.runCommand = engineDownThenUp(t, "mine", testCase.host, testCase.osType, &up)
			docker.startCmd = func(_ context.Context, name string, args ...string) error {
				started = append(started, name+" "+strings.Join(args, " "))
				up = true
				return nil
			}
			docker.holdDistro = func(string) (<-chan struct{}, error) { return make(chan struct{}), nil }
			if err := docker.ForPlatform(testCase.target).CheckBuildReadiness(context.Background()); err != nil {
				t.Fatal(err)
			}
			if len(started) != 1 || started[0] != testCase.wantCmd {
				t.Fatalf("start commands = %q; want one %q", started, testCase.wantCmd)
			}
		})
	}
}

// A Windows host has two engines. A service name configured for one must never
// be used to start the other: systemctl in a WSL distro cannot start a Windows
// service, and sc.exe cannot start a systemd unit.
func TestServiceNamesAreNotUsedAcrossOperatingSystems(t *testing.T) {
	wsl := &DockerCLI{goos: "windows", WSLDistro: "Ubuntu", Services: map[string]string{"windows": "my-windows-engine"}}
	var started []string
	up := false
	wsl.Contexts = map[string]string{"linux": "wsl-engine"}
	wsl.runCommand = engineDownThenUp(t, "wsl-engine", "tcp://127.0.0.1:2375", "linux", &up)
	wsl.startCmd = func(_ context.Context, name string, args ...string) error {
		started = append(started, name+" "+strings.Join(args, " "))
		up = true
		return nil
	}
	wsl.holdDistro = func(string) (<-chan struct{}, error) { return make(chan struct{}), nil }
	if err := wsl.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(started) != 1 || strings.Contains(started[0], "my-windows-engine") || !strings.HasSuffix(started[0], "systemctl start docker") {
		t.Fatalf("WSL engine was started with %q; the Windows engine's service name must not reach it", started)
	}

	// And the reverse: a unit name for the Linux engine must not stop Docker Desktop being used for Windows.
	desktop := &DockerCLI{goos: "windows", Services: map[string]string{"linux": "moby"}, Contexts: map[string]string{"windows": "desktop-windows"}}
	up = false
	started = nil
	var ranDesktopStart bool
	desktop.runCommand = func(ctx context.Context, exe string, args ...string) ([]byte, error) {
		if strings.Join(args, " ") == "desktop start --detach" {
			ranDesktopStart = true
			up = true
			return nil, nil
		}
		return engineDownThenUp(t, "desktop-windows", "npipe:////./pipe/dockerDesktopWindowsEngine", "windows", &up)(ctx, exe, args...)
	}
	desktop.startCmd = func(_ context.Context, name string, args ...string) error {
		started = append(started, name)
		return nil
	}
	if err := desktop.ForPlatform("windows/amd64").CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !ranDesktopStart || len(started) != 0 {
		t.Fatalf("Docker Desktop was not used for the Windows engine (desktop start ran: %v, other starts: %q)", ranDesktopStart, started)
	}
}

func TestStartInstructionsNameTheConfiguredService(t *testing.T) {
	for name, testCase := range map[string]struct {
		docker *DockerCLI
		target string
		want   string
	}{
		"windows": {&DockerCLI{goos: "windows", Services: map[string]string{"windows": "my-engine"}}, "windows", "sc.exe start my-engine"},
		"linux":   {&DockerCLI{goos: "linux", Services: map[string]string{"linux": "my-docker"}}, "linux", "systemctl start my-docker"},
		"wsl":     {&DockerCLI{goos: "windows", WSLDistro: "Ubuntu", Services: map[string]string{"linux": "moby"}}, "linux", "systemctl start moby"},
	} {
		if got := testCase.docker.startInstructions(testCase.target); !strings.Contains(got, testCase.want) {
			t.Errorf("%s: instructions = %q; want %q", name, got, testCase.want)
		}
	}
}

func TestExecEnvPassesOnlyVariableNamesOnTheCommandLine(t *testing.T) {
	var exec []string
	docker := &DockerCLI{
		goos:     "linux",
		Contexts: map[string]string{"linux": "linux-engine"},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			joined := strings.Join(args, " ")
			switch {
			case args[0] == "context":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case strings.Contains(joined, " exec "):
				exec = args
				return []byte("done"), nil
			}
			return []byte("linux"), nil
		},
	}
	env := map[string]string{"TOKEN": "s3cr3t-value", "USER_NAME": "alice"}
	if _, err := docker.ForPlatform("linux/amd64").(interface {
		ExecEnv(context.Context, string, string, map[string]string, io.Writer) (string, error)
	}).ExecEnv(context.Background(), "box", "run it", env, nil); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(exec, " ")
	if !strings.Contains(line, "-e TOKEN") || !strings.Contains(line, "-e USER_NAME") || !strings.HasSuffix(line, "box sh -ec run it") {
		t.Fatalf("docker exec arguments = %q", line)
	}
	if strings.Contains(line, "s3cr3t-value") || strings.Contains(line, "alice") {
		t.Fatalf("a credential value is on the command line: %q", line)
	}
	if _, err := docker.ForPlatform("linux/amd64").(interface {
		ExecEnv(context.Context, string, string, map[string]string, io.Writer) (string, error)
	}).ExecEnv(context.Background(), "box", "x", map[string]string{"A=B": "v"}, nil); err == nil {
		t.Fatal("a variable name containing = was accepted")
	}
}

func TestPushLogsInThroughAPrivateConfigAndNeverTheCommandLine(t *testing.T) {
	var push []string
	var config string
	docker := &DockerCLI{
		goos:     "linux",
		Contexts: map[string]string{"linux": "linux-engine"},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch {
			case args[0] == "context":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case slices.Contains(args, "push"):
				push = args
				data, err := os.ReadFile(filepath.Join(args[1], "config.json"))
				if err != nil {
					return nil, err
				}
				config = string(data)
				return []byte("pushed"), nil
			}
			return []byte("linux"), nil
		},
	}
	login := &build.RegistryLogin{Server: "registry.example.com", Username: "robot", Password: "pw-12345"}
	if _, err := docker.ForPlatform("linux/amd64").Push(context.Background(), "registry.example.com/acme/app:tag", login); err != nil {
		t.Fatal(err)
	}
	line := strings.Join(push, " ")
	if strings.Contains(line, "pw-12345") || strings.Contains(line, "robot") {
		t.Fatalf("a login is on the command line: %q", line)
	}
	if push[0] != "--config" || push[2] != "--host" || push[3] != "unix:///var/run/docker.sock" || !strings.HasSuffix(line, "push registry.example.com/acme/app:tag") {
		t.Fatalf("docker push arguments = %q", line)
	}
	want := base64.StdEncoding.EncodeToString([]byte("robot:pw-12345"))
	if !strings.Contains(config, `"registry.example.com":{"auth":"`+want+`"}`) {
		t.Errorf("config.json = %s", config)
	}
	if _, err := os.Stat(push[1]); !os.IsNotExist(err) {
		t.Errorf("the temporary Docker config %s, which holds the login, was not removed (%v)", push[1], err)
	}
}

func TestPushWithoutALoginUsesTheHostsDockerAndHubIsKeyedByItsIndex(t *testing.T) {
	var push []string
	docker := &DockerCLI{
		goos:     "linux",
		Contexts: map[string]string{"linux": "linux-engine"},
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch {
			case args[0] == "context":
				return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
			case slices.Contains(args, "push"):
				push = args
				return nil, nil
			}
			return []byte("linux"), nil
		},
	}
	if _, err := docker.ForPlatform("linux/amd64").Push(context.Background(), "localhost:5000/app:tag", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(push, " "), "--config") || !strings.Contains(strings.Join(push, " "), "--context linux-engine") {
		t.Errorf("an anonymous push should use the configured context and the host's config: %v", push)
	}
	if registryAuthKey("docker.io") != "https://index.docker.io/v1/" || registryAuthKey("ghcr.io") != "ghcr.io" {
		t.Error("registry auth keys are wrong")
	}
	if _, err := docker.ForPlatform("linux/amd64").Push(context.Background(), "x", &build.RegistryLogin{Server: "r"}); err == nil {
		t.Error("an incomplete login was accepted")
	}
}

func TestWithWorkspacePlacesTheFilesAndPullsPinnedImagesFirst(t *testing.T) {
	var commands []string
	cli := &DockerCLI{Contexts: map[string]string{"linux": "local"}, runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
		command := strings.Join(args, " ")
		commands = append(commands, command)
		if strings.Contains(command, "context inspect") {
			return []byte(`[{"Name":"local","Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
		}
		if strings.Contains(command, " run ") {
			return []byte("id\n"), nil
		}
		return nil, nil
	}}
	image := "example.com/signer@sha256:" + strings.Repeat("a", 64)
	engine, err := dockerPlatform{cli: cli, platform: "linux/amd64"}.WithWorkspace("/files")
	if err != nil {
		t.Fatal(err)
	}
	id, err := engine.Start(context.Background(), image, t.TempDir(), t.TempDir())
	if err != nil || id != "id" {
		t.Fatalf("container = %q, %v", id, err)
	}
	if _, err := engine.Exec(context.Background(), id, "sign", nil); err != nil {
		t.Fatal(err)
	}
	all := strings.Join(commands, "\n")
	pull, run := strings.Index(all, "pull --platform linux/amd64 "+image), strings.Index(all, "target=/files")
	if pull < 0 || run < pull || strings.Count(all, "--workdir /files") != 2 || strings.Contains(all, "/workspace") {
		t.Errorf("commands:\n%s", all)
	}
}
