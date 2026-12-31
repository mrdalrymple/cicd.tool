package execution

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"
)

const wslList = "  NAME              STATE           VERSION\r\n" +
	"  docker-desktop    Stopped         2\r\n" +
	"  Old               Stopped         1\r\n" +
	"  Work              Stopped         2\r\n" +
	"* Main              Stopped         2\r\n" +
	"  Spare             Stopped         2\r\n"

// stoppedWSL is a Windows machine whose Linux engine is in a distro that is off.
type stoppedWSL struct {
	*DockerCLI
	contexts map[string]*fakeContext
	looked   []string // distros looked into, which boots them
	started  []string
	told     []string
	now      time.Time
}

// newStoppedWSL puts the engine of context "mine" in the distro host.
func newStoppedWSL(host, desktopOS string) *stoppedWSL {
	m := &stoppedWSL{now: time.Now(), contexts: map[string]*fakeContext{
		"desktop": {host: "npipe:////./pipe/w", os: desktopOS},
		"mine":    {host: "tcp://127.0.0.1:2375"},
	}}
	docker := fakeContexts("desktop", m.contexts)
	m.DockerCLI = &DockerCLI{goos: "windows", startInterval: time.Millisecond, StartTimeout: 50 * time.Millisecond,
		now: func() time.Time { return m.now },
		runCommand: func(ctx context.Context, name string, args ...string) ([]byte, error) {
			if args[0] == "desktop" {
				m.started = append(m.started, "Docker Desktop")
				return nil, nil
			}
			return docker(ctx, name, args...)
		},
		wslCommand: func(_ context.Context, args ...string) (string, error) {
			if args[0] == "--list" {
				return wslList, nil
			}
			m.looked = append(m.looked, args[1])
			if args[1] == host && strings.Contains(strings.Join(args, " "), ":2375(") {
				return "", nil
			}
			return "", errors.New("exit status 1")
		},
		startCmd: func(_ context.Context, _ string, args ...string) error {
			m.started = append(m.started, args[1])
			m.contexts["mine"].os = "linux"
			return nil
		},
		holdDistro:    func(string) (<-chan struct{}, error) { return make(chan struct{}), nil },
		OnDistroFound: func(contextName, distro string) { m.told = append(m.told, contextName+" in "+distro) },
	}
	return m
}

func (m *stoppedWSL) build() error {
	return m.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
}

func (m *stoppedWSL) expect(t *testing.T, what string, got []string, want ...string) {
	t.Helper()
	if !slices.Equal(got, want) {
		t.Errorf("%s %q, want %q", what, got, want)
	}
}

func TestABuildStartsTheEngineOfAStoppedDistro(t *testing.T) {
	// With desktopOS "" everything is off, as after a reboot.
	for _, desktopOS := range []string{"windows", ""} {
		m := newStoppedWSL("Work", desktopOS)
		for range 2 {
			if err := m.build(); err != nil {
				t.Fatal(err)
			}
		}
		m.expect(t, "looked in", m.looked, "Main", "Work")
		m.expect(t, "started", m.started, "Work")
		m.expect(t, "told of", m.told, "mine in Work")
		if engine, err := m.contextForPlatform(context.Background(), "linux"); err != nil || engine.name != "mine" {
			t.Errorf("builds use %q, %v; want the engine that was started", engine.name, err)
		}
	}
}

func TestAWorkerWithoutAnyEngineStartsTheOneInWSLForAWaitingBuild(t *testing.T) {
	m := newStoppedWSL("Main", "")
	waiting := false
	m.BuildWaiting = func(context.Context) (bool, error) { return waiting, nil }
	if err := m.CheckBuildReadiness(context.Background()); err == nil || len(m.looked) != 0 {
		t.Fatalf("idle worker: %v, looked in %q; want no distro started for nothing", err, m.looked)
	}
	waiting = true
	if err := m.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.expect(t, "told of", m.told, "mine in Main")
	if m.started[len(m.started)-1] != "Main" {
		t.Errorf("started %q; want the distro last, and nothing after it", m.started)
	}
}

func TestASearchThatFindsNothingSaysSoAndIsNotRepeatedAtOnce(t *testing.T) {
	m := newStoppedWSL("nowhere", "windows")
	for range 2 {
		if err := m.build(); err == nil || !strings.Contains(err.Error(), `looked in WSL distro "Main", "Work", "Spare"`) || !strings.Contains(err.Error(), `"mine" (port 2375)`) {
			t.Fatalf("error = %v; it should say where it looked and for what", err)
		}
	}
	m.expect(t, "looked in", m.looked, "Main", "Work", "Spare")
	m.now = m.now.Add(dockerStartRetryAfter)
	_ = m.build()
	if len(m.looked) != 6 {
		t.Errorf("looked %d times; want a second search after a minute", len(m.looked))
	}
	m.expect(t, "started", m.started)
	m.expect(t, "told of", m.told)
}

func TestLookingAtEnginesNeverStartsADistro(t *testing.T) {
	m := newStoppedWSL("Main", "windows")
	if found := m.ResolveEngine(context.Background(), "linux"); !strings.Contains(found.Err, "a build would look in your WSL distros") {
		t.Errorf("resolution = %+v; want what a build would do", found)
	}
	if err := m.EngineRunning(context.Background(), "linux/amd64"); err == nil {
		t.Error("the engine is off")
	}
	if err := m.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	m.expect(t, "looked in", m.looked)
	m.expect(t, "started", m.started)
}

func TestAConfiguredLinuxContextIsNotLookedFor(t *testing.T) {
	m := newStoppedWSL("Main", "windows")
	m.Contexts = map[string]string{"linux": "mine"}
	_ = m.build()
	m.expect(t, "looked in", m.looked)
	m.expect(t, "told of", m.told)
}
