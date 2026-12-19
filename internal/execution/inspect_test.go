package execution

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestShortReasonKeepsTheCauseNotTheCommandLine(t *testing.T) {
	long := "docker --context x info --format {{.OSType}}: exit status 1: failed to connect to the docker API at npipe:////./pipe/p; "
	for name, testCase := range map[string]struct{ text, want string }{
		"refused":    {long + "dial tcp 127.0.0.1:2375: connectex: No connection could be made because the target machine actively refused it.", "nothing is listening"},
		"no pipe":    {long + "open //./pipe/p: The system cannot find the file specified.", "the engine is not running"},
		"no socket":  {"dial unix /var/run/docker.sock: connect: no such file or directory", "the engine is not running"},
		"permission": {"permission denied while trying to connect to the Docker daemon socket", "lack access"},
		"timeout":    {"Get http://x: dial tcp: i/o timeout", "in time"},
		"other":      {"docker info: exit status 1: something unusual", "something unusual"},
	} {
		got := shortReason(testCase.text, "HOST")
		if !strings.Contains(got, testCase.want) || strings.Contains(got, "--format") {
			t.Errorf("%s: shortReason = %q, want it to contain %q and not the command line", name, got, testCase.want)
		}
	}
}

func TestResolveEngineNeverStartsAnything(t *testing.T) {
	started := false
	docker := &DockerCLI{
		goos:     "windows",
		Engine:   "native",
		Contexts: map[string]string{"windows": "native-windows"},
		startCmd: func(context.Context, string, ...string) error { started = true; return nil },
		runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
			switch strings.Join(args, " ") {
			case "context inspect native-windows":
				return []byte(`[{"Endpoints":{"docker":{"Host":"npipe:////./pipe/p"}}}]`), nil
			}
			if args[len(args)-1] == "{{.OSType}}" {
				return nil, errors.New("open //./pipe/p: The system cannot find the file specified.")
			}
			t.Fatalf("unexpected Docker command: %v", args)
			return nil, nil
		},
	}
	resolution := docker.ResolveEngine(context.Background(), "windows")
	if started {
		t.Fatal("inspecting a stopped engine started it")
	}
	if !resolution.Configured || resolution.Err == "" || !strings.Contains(resolution.Err, "not running") {
		t.Fatalf("resolution = %+v, want a configured engine reported as not running", resolution)
	}
}
