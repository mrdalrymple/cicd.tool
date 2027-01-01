package build

import (
	"errors"
	"strings"
	"testing"
)

func TestEveryStageRecordsWhereItRan(t *testing.T) {
	service, docker, _, store := signingService(t)
	docker.machine = "build-box"
	if _, err := signRun(service, "a"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"build", "signed"} {
		if host := store.stages[name].Host; host == nil || host.Machine != "build-box" || host.Container == "" {
			t.Errorf("stage %s ran on %+v", name, host)
		}
	}
}

func TestNotKnowingWhereAStageRunsDoesNotFailIt(t *testing.T) {
	service, docker, _, store := signingService(t)
	docker.locateErr = errors.New("no host name")
	if _, err := signRun(service, "a"); err != nil {
		t.Fatal(err)
	}
	stage := store.stages["build"]
	if stage.Host != nil || strings.Count(stage.Logs["container_setup"], "no host name") != 1 {
		t.Errorf("host = %+v, log = %q; want the reason once", stage.Host, stage.Logs["container_setup"])
	}
}

func TestAStageThatDidNotStartRecordsWhereItWas(t *testing.T) {
	for name, test := range map[string]struct {
		prepare func(*signDocker)
		want    StageHost
	}{
		"image build failed": {func(d *signDocker) { d.failBuild = true }, StageHost{Machine: "build-box"}},
		"pod failed": {func(d *signDocker) {
			d.startErr = &StartError{Host: StageHost{Machine: "node-7", Pod: "pod-1"}, Err: errors.New("no image")}
		}, StageHost{Machine: "node-7", Pod: "pod-1"}},
	} {
		service, docker, _, store := signingService(t)
		docker.machine = "build-box"
		test.prepare(docker)
		if _, err := signRun(service, "a"); err == nil {
			t.Fatalf("%s: the build succeeded", name)
		}
		if host := store.stages["build"].Host; host == nil || *host != test.want {
			t.Errorf("%s: host = %+v, want %+v", name, host, test.want)
		}
	}
}
