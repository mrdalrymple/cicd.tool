package build

import (
	"context"
	"testing"
	"time"
)

// twoStages builds app.bin, then an installer from it, and publishes that.
const twoStages = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
  installer:
    container: {dockerfile: build/Dockerfile}
    inbox: {binaries: build}
    steps: [installer]
    outbox: [installer.bin]
packages:
  acme/tool:
    files: [{from: installer/installer.bin, to: /}]
`

func newInterruptFixture(t *testing.T) *reuseFixture {
	f := newReuseFixture(t, "")
	f.git.spec = twoStages
	return f
}

// interrupt triggers a build that is cancelled while command runs, the way a
// shutdown cancels it. The step then fails with the given exit status.
func (f *reuseFixture) interrupt(t *testing.T, command string, status int) Run {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.docker.failStage, f.docker.failStatus = command, status
	f.docker.onRun = func(running string) {
		if running == command {
			cancel()
		}
	}
	run, err := f.service.Trigger(ctx, f.repo.URL, f.commit, "manual")
	if err == nil {
		t.Fatal("the interrupted build succeeded")
	}
	f.docker.failStage, f.docker.failStatus, f.docker.onRun = "", 0, nil
	return run
}

func TestAnInterruptedBuildRecordsHowItsStagesEnded(t *testing.T) {
	// Whatever the step reports while it is being stopped, the build was killed.
	for name, status := range map[string]int{"engine call cancelled": -1, "step exits 1": 1, "step terminated": 143} {
		t.Run(name, func(t *testing.T) {
			f := newInterruptFixture(t)
			run := f.interrupt(t, "build", status)
			recorded := f.store.runs[run.ID]
			if recorded.Status != "failed" || recorded.Failure == nil || recorded.Failure.Kind != FailureKilled ||
				recorded.Failure.Stage != "build" || recorded.Failure.Phase != "stage_run" {
				t.Fatalf("run = %+v failure = %+v, want killed in build's steps", recorded, recorded.Failure)
			}
			stopped, skipped := f.store.history[run.ID]["build"], f.store.history[run.ID]["installer"]
			if stopped.Status != "failed" || stopped.FinishedAt.IsZero() || stopped.Phases[2].Status != "failed" {
				t.Fatalf("interrupted stage = %+v, want it failed", stopped)
			}
			if skipped.Status != "skipped" {
				t.Fatalf("later stage = %+v, want it skipped", skipped)
			}
		})
	}
}

func TestTriggerClosesARunLeftByACrash(t *testing.T) {
	f := newInterruptFixture(t)
	recorder := &recordedSummaries{enabled: true}
	f.service.Summary = recorder
	ctx := context.Background()
	crashed := Run{ID: "crashed", Repository: f.repo.ID, Commit: f.commit, Status: "running", StartedAt: time.Unix(1, 0)}
	other := Run{ID: "other", Repository: f.repo.ID, Commit: "another commit", Status: "running", StartedAt: time.Unix(1, 0)}
	for _, run := range []Run{crashed, other} {
		if err := f.store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if err := f.store.SaveStage(ctx, StageRun{RunID: "crashed", Name: "build", Status: "running", Position: 1}); err != nil {
		t.Fatal(err)
	}
	next := f.trigger(t)
	closed := f.store.runs["crashed"]
	if closed.Status != "failed" || closed.Failure.Kind != FailureKilled || f.store.history["crashed"]["build"].Status != "failed" {
		t.Fatalf("crashed run = %+v, want it closed as killed", closed)
	}
	if f.store.runs["other"].Status != "running" || next.Status != "succeeded" {
		t.Fatalf("other = %+v next = %+v", f.store.runs["other"], next)
	}
	if len(recorder.runs) != 2 || recorder.runs[0].RunID != "crashed" {
		t.Fatalf("summaries = %+v, want the crashed run counted too", recorder.runs)
	}
}
