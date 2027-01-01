package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/credentials"
	"app/internal/packagestore"
)

// fakeCluster is a runner whose containers outlive the service: Launch runs the
// steps at once, and Follow reports them once the test lets them finish.
type fakeCluster struct {
	*fakeDocker
	launched   map[string]*fakePod
	removed    []string
	discarded  []string
	pickUpErr  error
	discardErr error
	// running holds a command that has not finished; onFollow runs while its
	// output is awaited.
	running  string
	onFollow func()
	// onCollect and onPickUp run instead of those calls, which then fail.
	onCollect func()
	onPickUp  func()
	onRemove  func()
	extra     string
}

type fakePod struct {
	command, output string
	err             error
	env             map[string]string
}

func (c *fakeCluster) ForPlatform(string) Docker        { return c }
func (c *fakeCluster) Continues() bool                  { return true }
func (c *fakeCluster) Handle(id string) (string, error) { return "handle of " + id, nil }
func (c *fakeCluster) Exec(context.Context, string, string, io.Writer) (string, error) {
	return "", errors.New("a stage that can be continued must be launched")
}

func (c *fakeCluster) Launch(ctx context.Context, id, script string, env map[string]string) error {
	if c.launched == nil {
		c.launched = make(map[string]*fakePod)
	}
	if c.launched[id] != nil {
		return errors.New("launched twice")
	}
	command := stageCommands(script)
	pod := &fakePod{command: command, env: env}
	pod.output, pod.err = c.result("output of "+command+c.extra, c.exec(id, command))
	c.launched[id] = pod
	return nil
}

func (c *fakeCluster) Follow(ctx context.Context, id string, live io.Writer) (string, error) {
	pod := c.launched[id]
	if pod.command == c.running {
		_, _ = io.WriteString(live, "partial")
		if c.onFollow != nil {
			c.onFollow()
		}
		<-ctx.Done()
		return "partial", ctx.Err()
	}
	return shownLive(live)(pod.output, pod.err)
}

func (c *fakeCluster) PickUp(_ context.Context, handle, source string) (string, map[string]string, error) {
	if c.onPickUp != nil {
		c.onPickUp()
		return "", nil, context.Canceled
	}
	if c.pickUpErr != nil {
		return "", nil, c.pickUpErr
	}
	id := strings.TrimPrefix(handle, "handle of ")
	pod := c.launched[id]
	if pod == nil {
		return "", nil, fmt.Errorf("%w: no pod", ErrStageGone)
	}
	// What the steps wrote is in the pod; only this host's paths change.
	if err := os.CopyFS(source+".pod", os.DirFS(c.kept(id))); err != nil {
		return "", nil, err
	}
	c.containers[id].source = source
	return id, pod.env, nil
}

func (c *fakeCluster) CollectOutbox(ctx context.Context, id string, patterns []string) (string, error) {
	if c.onCollect != nil {
		c.onCollect()
		return "", context.Canceled
	}
	return c.fakeDocker.CollectOutbox(ctx, id, patterns)
}

// kept is where a pod's files are kept while no service runs, because the
// service removes its own workspace when it stops.
func (c *fakeCluster) kept(id string) string { return c.containers[id].inbox + ".kept" }

func (c *fakeCluster) Discard(_ context.Context, handle string) error {
	if c.discardErr != nil {
		return c.discardErr
	}
	id := strings.TrimPrefix(handle, "handle of ")
	c.discarded = append(c.discarded, id)
	delete(c.containers, id)
	return nil
}

func (c *fakeCluster) Remove(ctx context.Context, id string) error {
	if c.onRemove != nil {
		c.onRemove()
	}
	c.removed = append(c.removed, id)
	return c.fakeDocker.Remove(ctx, id)
}

type continueFixture struct {
	*reuseFixture
	cluster *fakeCluster
	pods    string
	summary *recordedSummaries
}

func newContinueFixture(t *testing.T) *continueFixture {
	f := &continueFixture{reuseFixture: newInterruptFixture(t), pods: t.TempDir(), summary: &recordedSummaries{enabled: true}}
	f.docker.remote = true
	f.cluster = &fakeCluster{fakeDocker: f.docker}
	f.service.Docker, f.service.Summary = f.cluster, f.summary
	return f
}

const job = "job-1"

func (f *continueFixture) request() TriggerRequest {
	return TriggerRequest{RepositoryURL: f.repo.URL, Commit: f.commit, Trigger: "poll", EventID: job, Returns: true}
}

// stopDuring runs the job until the command's steps are running, and then stops
// the way end does. The pod's files survive, as they would in a cluster.
func (f *continueFixture) stopDuring(t *testing.T, command string, request TriggerRequest, cause error) (Run, error) {
	t.Helper()
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	f.cluster.running = command
	f.cluster.onFollow = f.stopping(t, command, cancel, cause)
	run, err := f.service.TriggerRequest(ctx, request)
	f.cluster.running, f.cluster.onFollow = "", nil
	return run, err
}

// stopping keeps the files of the command's pod and then cancels the build.
func (f *continueFixture) stopping(t *testing.T, command string, cancel context.CancelCauseFunc, cause error) func() {
	return func() {
		for id := range f.containersRunning(command) {
			kept := filepath.Join(f.pods, id)
			if err := errors.Join(os.RemoveAll(kept+".kept"), os.MkdirAll(kept+".kept", 0o700)); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Stat(f.docker.containers[id].source + ".pod"); err == nil {
				if err := os.CopyFS(kept+".kept", os.DirFS(f.docker.containers[id].source+".pod")); err != nil {
					t.Fatal(err)
				}
			}
			f.docker.containers[id].inbox = kept
		}
		cancel(cause)
	}
}

func (f *continueFixture) containersRunning(command string) map[string]bool {
	ids := make(map[string]bool)
	for id, pod := range f.cluster.launched {
		if pod.command == command && f.docker.containers[id] != nil {
			ids[id] = true
		}
	}
	return ids
}

func (f *continueFixture) leave(t *testing.T, command string) Run {
	t.Helper()
	run, err := f.stopDuring(t, command, f.request(), nil)
	if !errors.Is(err, ErrLeftRunning) {
		t.Fatalf("stopping returned %v, want ErrLeftRunning", err)
	}
	return run
}

func TestAStoppedServerLeavesTheStageAndTheNextOneContinuesTheRun(t *testing.T) {
	for _, command := range []string{"build", "installer"} {
		t.Run(command, func(t *testing.T) {
			f := newContinueFixture(t)
			f.docker.machine = "node-1"
			first := f.leave(t, command)
			recorded, host := f.store.runs[first.ID], f.store.history[first.ID][command].Host
			if recorded.Status != "running" || f.store.history[first.ID][command].Status != "running" || len(f.store.detached) != 1 || len(f.summary.runs) != 0 {
				t.Fatalf("run %+v, records %+v, summaries %v; want everything left as it was", recorded, f.store.detached, f.summary.runs)
			}
			if command == "build" && len(f.cluster.removed) != 0 {
				t.Fatalf("removed %v, want the pod left alone", f.cluster.removed)
			}
			// A dependency label or a branch may move meanwhile: neither is read.
			f.git.operations = nil
			second, err := f.service.TriggerRequest(context.Background(), f.request())
			if err != nil {
				t.Fatal(err)
			}
			if second.ID != first.ID || second.Status != "succeeded" || len(f.store.runs) != 1 {
				t.Fatalf("second = %+v of %d runs, want run %s continued", second, len(f.store.runs), first.ID)
			}
			f.wantRan(t, "build", "installer")
			stage := f.store.history[first.ID][command]
			if host == nil || host.Container == "" || stage.Host == nil || *stage.Host != *host {
				t.Errorf("ran on %+v, want still %+v", stage.Host, host)
			}
			log := stage.Logs["stage_run"]
			if strings.Count(log, "$ "+command) != 1 || strings.Count(log, "output of "+command) != 1 || strings.Contains(log, "partial") ||
				stage.Logs["container_setup"] == "" || !strings.Contains(stage.Phases[2].Detail, "picked it up") {
				t.Fatalf("stage = %+v logs = %q, want the complete output once and the earlier logs kept", stage, stage.Logs)
			}
			// The label has to move although the database forgets the default branch.
			if _, err := f.packages.Resolve(context.Background(), "acme/tool", "1.4.12.7"); err != nil {
				t.Fatalf("the version label of a continued build: %v", err)
			}
			if len(f.store.detached) != 0 || len(f.published(first.ID)) != 1 || len(f.docker.containers) != 0 {
				t.Fatalf("records %v, published %v, containers %v", f.store.detached, f.published(first.ID), f.docker.containers)
			}
			// One build is counted once, however often the server restarted.
			if len(f.summary.runs) != 1 || f.summary.runs[0].Counts[0].Runs != 1 {
				t.Fatalf("summaries = %+v, want the run counted once", f.summary.runs)
			}
		})
	}
}

func TestAStageIsContinuedAfterTwoRestartsAndACrash(t *testing.T) {
	// A crash records nothing at all, which is also what a clean stop records.
	f := newContinueFixture(t)
	first := f.leave(t, "build")
	second := f.leave(t, "build")
	third, err := f.service.TriggerRequest(context.Background(), f.request())
	if err != nil || second.ID != first.ID || third.ID != first.ID {
		t.Fatalf("runs %s %s %s, err %v", first.ID, second.ID, third.ID, err)
	}
	f.wantRan(t, "build", "installer")
}

func TestAStopBeforeTheStageIsReachedAgainLeavesIt(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "installer")
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := f.service.TriggerRequest(ctx, f.request()); err == nil {
		t.Fatal("want an error")
	}
	if f.store.runs[first.ID].Status != "running" || len(f.store.detached) != 1 {
		t.Fatalf("run %+v records %v, want it still left running", f.store.runs[first.ID], f.store.detached)
	}
}

func TestAStopWhileTheOutboxIsCollectedLeavesTheStage(t *testing.T) {
	f := newContinueFixture(t)
	ctx, cancel := context.WithCancelCause(context.Background())
	defer cancel(nil)
	f.cluster.onCollect = f.stopping(t, "build", cancel, nil)
	first, err := f.service.TriggerRequest(ctx, f.request())
	f.cluster.onCollect = nil
	if !errors.Is(err, ErrLeftRunning) || f.store.runs[first.ID].Status != "running" || len(f.store.detached) != 1 || len(f.cluster.removed) != 0 {
		t.Fatalf("%v; run %+v records %v removed %v", err, f.store.runs[first.ID], f.store.detached, f.cluster.removed)
	}
	second, err := f.service.TriggerRequest(context.Background(), f.request())
	if err != nil || second.ID != first.ID {
		t.Fatalf("second = %+v, %v", second, err)
	}
	f.wantRan(t, "build", "installer")
	if log := f.store.history[first.ID]["build"].Logs["stage_run"]; strings.Count(log, "output of build") != 1 {
		t.Fatalf("log = %q, want the output once", log)
	}
}

func TestACancellationDuringPickUpEndsTheStage(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "build")
	ctx, cancel := context.WithCancelCause(context.Background())
	f.cluster.onPickUp = func() { cancel(ErrCancelled) }
	run, err := f.service.TriggerRequest(ctx, f.request())
	stage := f.store.history[first.ID]["build"]
	if err == nil || run.ID != first.ID || run.Status != "failed" || run.Failure.Kind != FailureKilled || stage.Status != "failed" || stage.FinishedAt.IsZero() {
		t.Fatalf("run = %+v stage = %+v, %v; want both ended", run, stage, err)
	}
}

func TestTheOldRunEndsEvenWhenTheNewOneCannotStart(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "build")
	f.cluster.pickUpErr = fmt.Errorf("%w: no pod", ErrStageGone)
	f.service.Git = unreachableGit{f.git}
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); err == nil {
		t.Fatal("want the unreachable remote reported")
	}
	if run := f.store.runs[first.ID]; run.Status != StatusInterrupted || len(f.summary.runs) != 1 {
		t.Fatalf("run = %+v summaries %d, want it closed and counted once", run, len(f.summary.runs))
	}
}

func TestAContinuedStageDoesNotNeedTheRemote(t *testing.T) {
	f := newContinueFixture(t)
	f.git.spec = strings.Split(twoStages, "packages:")[0]
	first := f.leave(t, "build")
	f.service.Git = unreachableGit{f.git}
	if run, err := f.service.TriggerRequest(context.Background(), f.request()); err != nil || run.ID != first.ID {
		t.Fatalf("run = %+v, %v", run, err)
	}
}

func TestTheLabelMovesWhenTheRemoteWasUnreachableOnlyAtPickUp(t *testing.T) {
	f := newContinueFixture(t)
	f.leave(t, "installer")
	f.service.Git = &flakyGit{fakeGit: f.git, failures: 1}
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); err != nil {
		t.Fatal(err)
	}
	if _, err := f.packages.Resolve(context.Background(), "acme/tool", "1.4.12.7"); err != nil {
		t.Fatalf("version label: %v", err)
	}
}

type flakyGit struct {
	*fakeGit
	failures int
}

func (g *flakyGit) Refresh(ctx context.Context, url string) (Repository, error) {
	if g.failures > 0 {
		g.failures--
		return Repository{}, errors.New("could not resolve host")
	}
	return g.fakeGit.Refresh(ctx, url)
}

type unreachableGit struct{ *fakeGit }

func (unreachableGit) Refresh(context.Context, string) (Repository, error) {
	return Repository{}, errors.New("could not resolve host")
}

func TestAStepThatFailedWhileTheServerWasDownFailsTheRun(t *testing.T) {
	f := newContinueFixture(t)
	f.docker.failStage, f.docker.failStatus = "build", 3
	first := f.leave(t, "build")
	run, err := f.service.TriggerRequest(context.Background(), f.request())
	if err == nil || run.ID != first.ID || run.Status != "failed" || run.Failure == nil || run.Failure.Kind != FailureBuild ||
		run.Failure.Step != 1 || run.Failure.Command != "build" || run.Failure.ExitStatus != 3 {
		t.Fatalf("run = %+v failure = %+v, %v; want step 1 failing with 3", run, run.Failure, err)
	}
	if f.store.history[run.ID]["installer"].Status != "skipped" || len(f.store.detached) != 0 || len(f.cluster.removed) != 1 {
		t.Fatalf("records %v removed %v, want the pod gone", f.store.detached, f.cluster.removed)
	}
}

func TestAStageThatCannotBePickedUpRunsAgainInANewRun(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "installer")
	f.ran()
	f.cluster.pickUpErr = fmt.Errorf("%w: another version of the program started it", ErrStageGone)
	second, err := f.service.TriggerRequest(context.Background(), f.request())
	if err != nil || second.ID == first.ID || second.Status != "succeeded" {
		t.Fatalf("second = %+v, %v", second, err)
	}
	f.wantRan(t, "installer") // the finished stage is kept, as today
	if f.store.runs[first.ID].Status != StatusInterrupted || len(f.cluster.discarded) != 1 || len(f.store.detached) != 0 {
		t.Fatalf("first = %+v discarded %v", f.store.runs[first.ID], f.cluster.discarded)
	}
	if log := f.store.history[second.ID]["installer"].Logs["container_setup"]; !strings.Contains(log, "another version of the program") {
		t.Fatalf("log = %q, want the reason", log)
	}
}

func TestStepsNeverRunTwiceWhenTheClusterIsOutOfReach(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "build")
	f.ran()
	f.cluster.pickUpErr = errors.New("connection refused")
	run, err := f.service.TriggerRequest(context.Background(), f.request())
	if err == nil || run.ID != first.ID || run.Status != "failed" || run.Failure.Kind != FailureInfrastructure || run.Failure.Stage != "build" {
		t.Fatalf("run = %+v failure %+v, %v", run, run.Failure, err)
	}
	f.wantRan(t)
	// The job is over now, so cleaning up removes the pod once it is reachable.
	f.store.ended = map[string]bool{job: false}
	f.cluster.discardErr = errors.New("connection refused")
	if err := f.service.CleanUpDetached(context.Background()); err == nil || len(f.store.detached) != 1 {
		t.Fatalf("err = %v records %v, want the record kept", err, f.store.detached)
	}
	f.cluster.discardErr = nil
	if err := f.service.CleanUpDetached(context.Background()); err != nil || len(f.store.detached) != 0 || len(f.cluster.discarded) != 1 {
		t.Fatalf("err = %v records %v", err, f.store.detached)
	}
	if f.store.runs[run.ID].Failure.Kind != FailureInfrastructure {
		t.Fatal("cleaning up changed a finished run")
	}
}

func TestACancellationWhileTheServerWasDownEndsTheRunAndThePod(t *testing.T) {
	f := newContinueFixture(t)
	first := f.leave(t, "build")
	f.store.ended = map[string]bool{job: true}
	if err := f.service.CleanUpDetached(context.Background()); err != nil {
		t.Fatal(err)
	}
	run := f.store.runs[first.ID]
	if run.Status != "failed" || run.Failure.Kind != FailureKilled || len(f.cluster.discarded) != 1 || len(f.store.detached) != 0 || len(f.summary.runs) != 1 {
		t.Fatalf("run = %+v discarded %v records %v", run, f.cluster.discarded, f.store.detached)
	}
}

func TestACancelledOrTerminalBuildRemovesThePod(t *testing.T) {
	for name, test := range map[string]struct {
		returns bool
		cause   error
		want    string
	}{
		"cancelled":   {true, ErrCancelled, "failed"},
		"run command": {false, nil, StatusInterrupted},
	} {
		t.Run(name, func(t *testing.T) {
			f := newContinueFixture(t)
			request := f.request()
			request.Returns = test.returns
			run, err := f.stopDuring(t, "build", request, test.cause)
			if err == nil || run.Status != test.want || len(f.cluster.removed) != 1 || len(f.store.detached) != 0 {
				t.Fatalf("run = %+v, %v; removed %v records %v", run, err, f.cluster.removed, f.store.detached)
			}
		})
	}
}

func TestThePodIsRemovedOnlyAfterTheResultIsRecorded(t *testing.T) {
	f := newContinueFixture(t)
	var statuses []string
	f.cluster.onRemove = func() {
		for _, name := range []string{"build", "installer"} {
			if stage, found := f.store.stages[name]; found {
				statuses = append(statuses, name+" "+stage.Status)
			}
		}
	}
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); err != nil {
		t.Fatal(err)
	}
	// The stage that had not started was already recorded.
	if want := []string{"build succeeded", "installer pending", "build succeeded", "installer succeeded"}; !slices.Equal(statuses, want) {
		t.Fatalf("at removal: %v, want %v", statuses, want)
	}
	first, second := f.store.stages["build"].Needs, f.store.stages["installer"].Needs
	if first == nil || len(first) != 0 || !slices.Equal(second, []string{"build"}) {
		t.Fatalf("the stages need %#v and %#v, want none and the build stage", first, second)
	}
}

func TestAContinuedRunUsesThePackagesItStartedWith(t *testing.T) {
	f := newContinueFixture(t)
	publish := func(content string) packagestore.Entry {
		t.Helper()
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "lib.txt"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, err := f.packages.Publish(context.Background(), packagestore.Publication{Package: "acme/lib",
			Repository: "https://example.com/acme/lib", Commit: strings.Repeat("c", 40), RunID: "lib", Source: source, Profile: packagestore.ProfileNone})
		if err != nil {
			t.Fatal(err)
		}
		if err := f.packages.SetLabel(context.Background(), "acme/lib", "1.0", entry.Name); err != nil {
			t.Fatal(err)
		}
		return entry
	}
	if err := f.packages.Claim(context.Background(), "acme/lib", "https://example.com/acme/lib"); err != nil {
		t.Fatal(err)
	}
	f.git.spec = `dependencies:
  lib: {package: acme/lib, version: "1.0"}
stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
  installer:
    container: {dockerfile: build/Dockerfile}
    inbox: {binaries: build, lib: dependency.lib}
    steps: [installer]
    outbox: [installer.bin]
`
	old := publish("old")
	run := f.leave(t, "build")
	if moved := publish("new"); moved.Digest == old.Digest {
		t.Fatal("the label did not move")
	}
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); err != nil {
		t.Fatal(err)
	}
	if log := f.store.history[run.ID]["installer"].Logs["inbox_transfer"]; !strings.Contains(log, old.Digest) {
		t.Fatalf("inbox = %q, want the package the run started with, %s", log, old.Digest)
	}
}

type fixedCredentials map[string]string

func (c fixedCredentials) StageEnv(credentials.Consumer, []string) (map[string]string, error) {
	return c, nil
}

func TestACredentialChangedWhileTheServerWasDownIsStillHidden(t *testing.T) {
	f := newContinueFixture(t)
	f.git.spec = strings.Replace(twoStages, "steps: [build]", "steps: [build]\n    credentials: [team/token]", 1)
	f.cluster.extra = " old-secret"
	f.service.Credentials = fixedCredentials{"TOKEN": "old-secret"}
	run := f.leave(t, "build")
	f.service.Credentials = fixedCredentials{"TOKEN": "new-secret"}
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); err != nil {
		t.Fatal(err)
	}
	log := f.store.history[run.ID]["build"].Logs["stage_run"]
	if strings.Contains(log, "old-secret") || !strings.Contains(log, "***") {
		t.Fatalf("log = %q, want the old value hidden", log)
	}
	if strings.Contains(fmt.Sprintf("%+v", f.store.runs), "old-secret") {
		t.Fatal("the value was recorded")
	}
}

func TestDockerStagesAreStillRunAgain(t *testing.T) {
	f := newInterruptFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.docker.onRun = func(string) { cancel() }
	f.docker.failStage, f.docker.failStatus = "build", -1
	request := TriggerRequest{RepositoryURL: f.repo.URL, Commit: f.commit, EventID: job, Returns: true}
	first, err := f.service.TriggerRequest(ctx, request)
	if err == nil || first.Status != StatusInterrupted || len(f.docker.containers) != 0 || len(f.store.detached) != 0 {
		t.Fatalf("first = %+v, %v", first, err)
	}
	f.docker.onRun, f.docker.failStage = nil, ""
	second, err := f.service.TriggerRequest(context.Background(), request)
	if err != nil || second.ID == first.ID {
		t.Fatalf("second = %+v, %v; want a new run", second, err)
	}
	f.wantRan(t, "build", "build", "installer")
}

func TestOnlyTheServerThatHasTheStageSavesItsLiveOutput(t *testing.T) {
	f := newContinueFixture(t)
	live := &liveStore{}
	f.service.LiveLogs = newTestLiveLogs(live, nil)
	first := f.leave(t, "build")
	for _, save := range live.saves {
		if save[0].Phase == "stage_run" {
			t.Fatalf("saved %+v after the stage was left to another server", save)
		}
	}
	// The store gives what the first server saved as the log so far.
	stage := f.store.history[first.ID]["build"]
	stage.Logs["stage_run"] = "$ build\npart"
	f.store.history[first.ID]["build"] = stage
	f.cluster.onFollow = nil
	ctx, cancel := context.WithCancelCause(context.Background())
	stop := f.stopping(t, "build", cancel, nil)
	f.cluster.running = "build"
	f.cluster.onFollow = func() {
		taken := f.store.history[first.ID]["build"]
		if taken.Logs["stage_run"] != "" || !strings.Contains(taken.Phases[2].Detail, "picked it up again at") {
			t.Errorf("stage = %+v, logs %q; want the old output gone and the pages told", taken, taken.Logs)
		}
		stop()
	}
	if _, err := f.service.TriggerRequest(ctx, f.request()); !errors.Is(err, ErrLeftRunning) {
		t.Fatal(err)
	}
}
