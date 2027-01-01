package build

import (
	"context"
	"os"
	"path/filepath"
	"slices"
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
	// Whatever the step reports while it is being stopped, it did not fail.
	for name, status := range map[string]int{"engine call cancelled": -1, "step exits 1": 1, "step terminated": 143} {
		t.Run(name, func(t *testing.T) {
			f := newInterruptFixture(t)
			run := f.interrupt(t, "build", status)
			recorded := f.store.runs[run.ID]
			if recorded.Status != StatusInterrupted || recorded.Failure == nil || recorded.Failure.Kind != FailureInterrupted || recorded.Error != InterruptedMessage ||
				recorded.Failure.Stage != "build" || recorded.Failure.Phase != "stage_run" {
				t.Fatalf("run = %+v failure = %+v, want interrupted in build's steps", recorded, recorded.Failure)
			}
			stopped, skipped := f.store.history[run.ID]["build"], f.store.history[run.ID]["installer"]
			if stopped.Status != StatusInterrupted || stopped.FinishedAt.IsZero() || stopped.Phases[2].Status != StatusInterrupted {
				t.Fatalf("interrupted stage = %+v, want it interrupted", stopped)
			}
			if skipped.Status != "skipped" {
				t.Fatalf("later stage = %+v, want it skipped", skipped)
			}
		})
	}
}

func TestACancelledBuildFailsAndIsNotCalledInterrupted(t *testing.T) {
	f := newInterruptFixture(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	f.docker.failStage, f.docker.failStatus = "build", 143
	f.docker.onRun = func(string) { cancel(ErrCancelled) }
	run, err := f.service.Trigger(ctx, f.repo.URL, f.commit, "manual")
	if err == nil || run.Status != "failed" || run.Failure == nil || run.Failure.Kind != FailureKilled ||
		f.store.history[run.ID]["build"].Status != "failed" {
		t.Fatalf("run = %+v failure = %+v, %v; want failed and killed", run, run.Failure, err)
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
	if closed.Status != StatusInterrupted || closed.Failure.Kind != FailureInterrupted || f.store.history["crashed"]["build"].Status != StatusInterrupted {
		t.Fatalf("crashed run = %+v, want it closed as interrupted", closed)
	}
	if f.store.runs["other"].Status != "running" || next.Status != "succeeded" {
		t.Fatalf("other = %+v next = %+v", f.store.runs["other"], next)
	}
	if len(recorder.runs) != 2 || recorder.runs[0].RunID != "crashed" {
		t.Fatalf("summaries = %+v, want the crashed run counted too", recorder.runs)
	}
}

// ran returns the commands run since the last call.
func (f *reuseFixture) ran() []string {
	commands := f.docker.runs
	f.docker.runs = nil
	return commands
}

func (f *reuseFixture) wantRan(t *testing.T, want ...string) {
	t.Helper()
	if got := f.ran(); !slices.Equal(got, want) {
		t.Fatalf("ran %v, want %v", got, want)
	}
}

func (f *reuseFixture) storedStage(runID, stage string) string {
	return filepath.Join(f.service.Workspace, "artifacts", runID, "stages", stage)
}

func TestARetryKeepsTheFinishedStagesOfAnInterruptedBuild(t *testing.T) {
	f := newInterruptFixture(t)
	recorder := &recordedSummaries{enabled: true}
	f.service.Summary = recorder
	f.docker.machine = "first-box"
	first := f.interrupt(t, "installer", -1)
	f.wantRan(t, "build", "installer")
	f.docker.machine = "second-box"
	second := f.interrupt(t, "installer", -1)
	f.wantRan(t, "installer")
	// The retry must not need the runs before it, which cleanup may remove.
	if err := os.RemoveAll(filepath.Join(f.service.Workspace, "artifacts", first.ID)); err != nil {
		t.Fatal(err)
	}
	third := f.trigger(t)
	f.wantRan(t, "installer")

	kept, built := f.store.history[third.ID]["build"], f.store.history[third.ID]["installer"]
	if kept.KeptFrom != first.ID || kept.Status != "succeeded" || kept.OutputHash != f.store.history[first.ID]["build"].OutputHash ||
		kept.Position != 1 || built.KeptFrom != "" || built.Position != 2 {
		t.Fatalf("kept = %+v built = %+v, want build kept from %s", kept, built, first.ID)
	}
	if kept.Host == nil || kept.Host.Machine != "first-box" || built.Host == nil || built.Host.Machine != "second-box" {
		t.Errorf("kept ran on %+v and built on %+v, want each where it really ran", kept.Host, built.Host)
	}
	if third.ReusedRun != "" || len(f.published(third.ID)) != 1 || second.ID == third.ID {
		t.Fatalf("run = %+v, want a build that published", third)
	}
	// The stage is counted once, in the run it ran in.
	counted := 0
	for _, summary := range recorder.runs {
		for _, count := range summary.Counts {
			if count.Key.Stage == "build" && count.Key.StepKey == "" && count.Runs > 0 {
				counted++
			}
		}
	}
	// A restart says nothing about how reliable the build is.
	for _, summary := range recorder.runs {
		if summary.Failure != nil {
			t.Fatalf("an interruption was counted as a failure: %+v", summary)
		}
	}
	if counted != 1 {
		t.Fatalf("build was counted %d times, want once", counted)
	}
}

func TestARetryAfterACrashKeepsFinishedStages(t *testing.T) {
	f := newInterruptFixture(t)
	first := f.interrupt(t, "installer", -1)
	f.ran()
	// Put the run back as a crash would have left it.
	run := f.store.runs[first.ID]
	run.Status, run.FinishedAt, run.Error, run.Failure = "running", time.Time{}, "", nil
	f.store.runs[first.ID] = run
	stage := f.store.history[first.ID]["installer"]
	stage.Status, stage.FinishedAt = "running", time.Time{}
	f.store.history[first.ID]["installer"] = stage

	f.trigger(t)
	f.wantRan(t, "installer")
}

func TestAChangedOutputRunsTheStageAndAllAfterItAgain(t *testing.T) {
	for name, damage := range map[string]func(string) error{
		"changed": func(path string) error { return os.WriteFile(filepath.Join(path, "stale.bin"), nil, 0o600) },
		"missing": os.RemoveAll,
	} {
		t.Run(name, func(t *testing.T) {
			f := newInterruptFixture(t)
			first := f.interrupt(t, "installer", -1)
			f.ran()
			if err := damage(f.storedStage(first.ID, "build")); err != nil {
				t.Fatal(err)
			}
			next := f.trigger(t)
			f.wantRan(t, "build", "installer")
			if _, err := os.Stat(filepath.Join(f.storedStage(next.ID, "build"), "stale.bin")); !os.IsNotExist(err) {
				t.Fatalf("damaged output reached the new run: %v", err)
			}
			if stage := f.store.history[next.ID]["build"]; stage.KeptFrom != "" || stage.Logs["container_setup"] == "" {
				t.Fatalf("stage = %+v, want it run again and the reason logged", stage)
			}
		})
	}
}

func TestABuildKilledWhilePublishingKeepsEveryStageAndPublishes(t *testing.T) {
	f := newInterruptFixture(t)
	first := f.trigger(t)
	f.ran()
	run := f.store.runs[first.ID]
	run.Status, run.FinishedAt = "running", time.Time{}
	f.store.runs[first.ID] = run
	f.store.used = nil

	next := f.trigger(t)
	f.wantRan(t)
	if next.Status != "succeeded" || len(f.published(next.ID)) != 1 {
		t.Fatalf("run = %+v published %+v, want the package published", next, f.published(next.ID))
	}
}

func TestARebuildKeepsNothing(t *testing.T) {
	f := newInterruptFixture(t)
	f.interrupt(t, "installer", -1)
	f.ran()
	if _, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "base image patched"}); err != nil {
		t.Fatal(err)
	}
	f.wantRan(t, "build", "installer")
}
