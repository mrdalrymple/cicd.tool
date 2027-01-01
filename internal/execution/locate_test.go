package execution

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"app/internal/build"
)

const podOnNode = `{"spec":{"nodeName":"node-7"},"status":{"phase":"Running","containerStatuses":[{"ready":true,"state":{"running":{}}}]}}`

func TestAPodIsLocatedByClusterNodeAndName(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.podState = func(int) string { return podOnNode }
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	ctx := context.Background()
	before, err := runner.(build.StageLocator).Locate(ctx, "")
	if err != nil || before != (build.StageHost{Cluster: "prod-east", Namespace: "builds"}) {
		t.Fatalf("before the start: %+v, %v", before, err)
	}
	pod, err := runner.Start(ctx, "alpine", hostDirectory(t, nil), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	host, err := runner.(build.StageLocator).Locate(ctx, pod)
	if want := (build.StageHost{Machine: "node-7", Cluster: "prod-east", Namespace: "builds", Pod: pod}); err != nil || host != want {
		t.Fatalf("host = %+v, %v; want %+v", host, err, want)
	}
	asked := 0
	for _, call := range cluster.calls {
		if slices.Contains(call, "config") {
			asked++
		}
	}
	if asked != 1 {
		t.Errorf("the cluster's name was read %d times", asked)
	}
}

func TestAPodThatDidNotStartSaysWhereItWas(t *testing.T) {
	for name, test := range map[string]struct{ state, machine string }{
		"image pull": {`{"spec":{"nodeName":"node-7"},"status":{"phase":"Pending","containerStatuses":[{"state":{"waiting":{"reason":"ImagePullBackOff"}}}]}}`, "node-7"},
		"no node":    {`{"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable"}]}}`, ""},
	} {
		for _, unreadable := range []bool{false, true} {
			cluster := newFakeCluster(t)
			cluster.noCluster = unreadable
			cluster.podState = func(int) string { return test.state }
			_, err := cluster.kubernetes().ForPlatform("linux/amd64").Start(context.Background(), "alpine", hostDirectory(t, nil), hostDirectory(t, nil))
			var failed *build.StartError
			if !errors.As(err, &failed) {
				t.Fatalf("%s: err = %v", name, err)
			}
			if failed.Host.Machine != test.machine || failed.Host.Pod == "" || failed.Host.Pod != cluster.deleted[0] || (failed.Host.Cluster == "") != unreadable {
				t.Errorf("%s: host = %+v", name, failed.Host)
			}
		}
	}
}

func TestADockerStageIsLocatedByTheEnginesMachine(t *testing.T) {
	for name, test := range map[string]struct {
		answer, machine string
		fails           bool
	}{
		"engine":         {answer: "build-box\n", machine: "build-box"},
		"Docker Desktop": {answer: "docker-desktop\n", machine: "my-laptop"},
		"no answer":      {answer: "error during connect: refused", fails: true},
	} {
		docker := &DockerCLI{
			goos: "linux", Contexts: map[string]string{"linux": "linux-engine"},
			hostname: func() (string, error) { return "my-laptop", nil },
			runCommand: func(_ context.Context, _ string, args ...string) ([]byte, error) {
				if args[0] == "context" {
					return []byte(`[{"Endpoints":{"docker":{"Host":"unix:///var/run/docker.sock"}}}]`), nil
				}
				return []byte(test.answer), nil
			},
		}
		host, err := docker.ForPlatform("linux/amd64").(build.StageLocator).Locate(context.Background(), strings.Repeat("a", 64))
		want := build.StageHost{Machine: test.machine, DockerContext: "linux-engine", Container: strings.Repeat("a", 12)}
		if (err != nil) != test.fails || host != want {
			t.Errorf("%s: host = %+v, %v; want %+v", name, host, err, want)
		}
	}
}
