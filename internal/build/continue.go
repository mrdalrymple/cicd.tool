package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"app/internal/packagestore"
)

// A stage normally lives and dies with the process that runs it: when the
// server stops, its container is removed and the retry runs the stage again
// from its first step. A runner that is a StageContinuer can do better. Its
// stages run on by themselves, and the next server picks them up.
//
// The build service records such a stage (DetachedStage) before its steps
// start. When it is stopped after that, it leaves the container, the run and
// the record as they are. The worker that claims the job again finds the record
// by the job's event ID and continues the same run (pickUp). If the container
// cannot be picked up, the run ends as interrupted and the build is retried like
// any other interrupted build.

// StageContinuer is implemented by a stage runner whose stages can run on while
// no server is there. Start, CollectOutbox and Remove work as for any stage;
// Launch and Follow replace Exec.
type StageContinuer interface {
	// Continues reports whether stages on this runner's platform can do this.
	// It is the only place that decides it.
	Continues() bool
	// Handle describes a started container for PickUp and Discard, which may
	// be called by a later version of the program. The caller stores it as is.
	Handle(id string) (string, error)
	// Launch starts the stage's script in the container, once, however often
	// the connection fails on the way.
	Launch(ctx context.Context, id, script string, env map[string]string) error
	// Follow waits for the script to end and returns its whole combined
	// output, also when it fails. It also writes it to live, unless that is
	// nil, as it comes, from the start.
	Follow(ctx context.Context, id string, live io.Writer) (string, error)
	// PickUp takes over a container that another process launched. It returns
	// its ID and the environment its script was given, whose values have to be
	// hidden in the output. source is where the stage's source would be on
	// this host. An error wrapping ErrStageGone means it can never be picked up.
	PickUp(ctx context.Context, handle, source string) (id string, env map[string]string, err error)
	// Discard removes the container a handle describes, if it still exists. An
	// error wrapping ErrStageGone means that trying again cannot help.
	Discard(ctx context.Context, handle string) error
}

// ErrStageGone means a stage left running can never be picked up: its
// container ended or was removed, its steps had not started, or another version
// of the program that this one does not understand started it.
var ErrStageGone = errors.New("the stage cannot be picked up")

// ErrLeftRunning is returned for a build whose process is stopping while its
// stage runs on. Its run is still running; the job must go back to the queue.
var ErrLeftRunning = errors.New("the stage was left running and is picked up when the job is claimed again")

// DetachedStage records a stage whose steps run on without the server.
type DetachedStage struct {
	RunID string
	Stage string
	// EventID identifies the queue job, which stays the same however often the
	// job is claimed.
	EventID  string
	Platform string
	// Handle is the runner's own description of the container.
	Handle    string
	StartedAt time.Time
}

// AbandonedStage is a detached stage that nothing will come back for, because
// its job has ended.
type AbandonedStage struct {
	DetachedStage
	// Cancelled is true when the job ended because someone cancelled it.
	Cancelled bool
}

// CancelledMessage is the error of a run cancelled while no server was running it.
const CancelledMessage = "the build was cancelled while the server was not running it"

// errStageOver is the ErrStageGone of a stage whose result is already recorded:
// only its container was left, so there is nothing to explain.
var errStageOver = fmt.Errorf("%w: it had already finished", ErrStageGone)

func (s *Service) continuer(platform string) (StageContinuer, bool) {
	return continuerOf(s.dockerForPlatform(platform))
}

func continuerOf(docker Docker) (StageContinuer, bool) {
	runner, ok := docker.(StageContinuer)
	return runner, ok && runner.Continues()
}

// left reports whether a stage goes on without this process: its steps were
// launched, its job comes back, and the process is stopping (or lost the job)
// without anyone having cancelled the build. Nothing may be recorded about the
// stage or its run from then on, because another process may own them.
func (stage *StageRun) left(ctx context.Context) bool {
	return stage.leavable && interrupted(ctx)
}

// pickedUp is a stage left running that this process took over.
type pickedUp struct {
	stage       StageRun
	containerID string
	env         map[string]string
	// earlier holds the stages that had finished, and outputs where theirs are.
	earlier int
	outputs map[string]string
}

// continueRun continues the run whose stage was left running for this job. It
// reports false when there is none, or when it could not be picked up; the build
// then starts as usual, and the note says why the stage has to run again.
func (s *Service) continueRun(ctx context.Context, repo Repository, request TriggerRequest) (run Run, continued bool, note string, err error) {
	record, found, err := s.Store.DetachedStage(ctx, request.EventID)
	if err != nil || !found {
		return Run{}, false, "", err
	}
	run, prepared, taken, err := s.pickUp(ctx, repo, record)
	if errors.Is(err, ErrStageGone) {
		// The run ends here, not when the next one starts, which may fail first.
		if closeErr := s.closeAbandoned(ctx, AbandonedStage{DetachedStage: record}); closeErr != nil {
			return Run{}, false, "", errors.Join(closeErr, prepared.remove())
		}
		// Whatever is left has to be gone before its steps may run again.
		if cleanup := errors.Join(prepared.remove(), s.discardDetached(ctx, record)); cleanup != nil {
			return Run{}, false, "", fmt.Errorf("%w: remove the stage left running by run %s: %w", ErrInfrastructureUnavailable, record.RunID, cleanup)
		}
		if errors.Is(err, errStageOver) {
			return Run{}, false, "", nil
		}
		return Run{}, false, fmt.Sprintf("Running again: %v (stage %s of interrupted run %s).", err, record.Stage, record.RunID), nil
	}
	if err != nil && interrupted(ctx) {
		// Stopped again before it was picked up; it is still there to be found.
		return run, true, "", errors.Join(fmt.Errorf("%w: %w", ErrLeftRunning, err), prepared.remove())
	}
	if err == nil {
		// The remote says which branch is the default, which decides what the
		// remaining stages' images are tagged. The build does without it.
		refreshContext, cancel := context.WithTimeout(ctx, 30*time.Second)
		if refreshed, refreshErr := s.RefreshRepository(refreshContext, repo.URL); refreshErr == nil {
			repo = refreshed
		} else {
			repo.headsUnknown = true
		}
		cancel()
		err = s.execute(ctx, repo, prepared, &run, "", taken)
	} else {
		err = s.failPickUp(ctx, record, err)
	}
	run, err = s.finish(ctx, repo, prepared, run, err)
	return run, true, "", err
}

// pickUp prepares to continue a run. Everything the run was given at its start
// comes from its own record: the packages by digest, whatever their labels name
// by now, and the outputs of the stages that finished.
func (s *Service) pickUp(ctx context.Context, repo Repository, record DetachedStage) (Run, preparedRun, *pickedUp, error) {
	gone := func(format string, args ...any) error {
		return fmt.Errorf("%w: "+format, append([]any{ErrStageGone}, args...)...)
	}
	runs, err := s.Store.Runs(ctx, record.RunID)
	if err != nil {
		return Run{ID: record.RunID}, preparedRun{}, nil, err
	}
	if len(runs) != 1 || runs[0].Status != "running" {
		return Run{}, preparedRun{}, nil, errStageOver
	}
	run := runs[0]
	if run.Promotion != "" {
		// The stages it finished are kept, and only the others run again.
		return run, preparedRun{}, nil, gone("a promotion is not continued")
	}
	runner, ok := s.continuer(record.Platform)
	if !ok {
		return run, preparedRun{}, nil, gone("stages on platform %q now run on a backend that cannot continue them", record.Platform)
	}
	stages, err := s.Store.Stages(ctx, run.ID)
	if err != nil {
		return run, preparedRun{}, nil, err
	}
	recorded := make(map[string]StageRun, len(stages))
	for _, stage := range stages {
		recorded[stage.Name] = stage
	}
	taken := &pickedUp{stage: recorded[record.Stage], outputs: make(map[string]string)}
	if taken.stage.Status != "running" {
		return run, preparedRun{}, nil, errStageOver
	}
	if taken.stage.Logs, _, err = s.Store.StageLogs(ctx, run.ID, record.Stage); err != nil {
		return run, preparedRun{}, nil, err
	}

	if err := s.Git.EnsureCommit(ctx, repo.URL, run.Commit); err != nil {
		return run, preparedRun{}, nil, fmt.Errorf("ensure the run's commit is available: %w", err)
	}
	prepared, err := s.prepare(ctx, repo, run)
	if err != nil {
		return run, prepared, nil, err
	}
	if prepared.spec.Stages[record.Stage].Sign != nil {
		// Signing is short, and the stages before it are kept, so it is simply
		// done again.
		return run, prepared, nil, gone("a signing stage is not continued")
	}
	prepared.eventID, prepared.returns = record.EventID, true
	if prepared.dependencies, err = s.recordedDependencies(ctx, run.ID); err != nil {
		return run, prepared, nil, err
	}
	// Unlike packages, a certificate is looked up again: the run may only go on
	// if it still means what the run's identity says it signs with.
	if err := s.resolveSigning(ctx, repo, &prepared); err != nil {
		if ctx.Err() != nil {
			return run, prepared, nil, err
		}
		return run, prepared, nil, gone("its signing stages can no longer be prepared: %v", err)
	}
	if len(prepared.signing) > 0 {
		now := run
		if err := identify(repo, &now, prepared); err != nil {
			return run, prepared, nil, err
		}
		if now.BaseIdentity != run.BaseIdentity {
			return run, prepared, nil, gone("what its signing stages sign with has changed since it started")
		}
	}
	for _, name := range prepared.order {
		if name == record.Stage {
			break
		}
		stage := recorded[name]
		path, intact, err := s.Artifacts.Stored(ctx, stageOutputKey(run.ID, name), stage.OutputHash)
		if err != nil {
			return run, prepared, nil, fmt.Errorf("check the outputs of stage %q: %w", name, err)
		}
		if stage.Status != "succeeded" || !intact {
			return run, prepared, nil, gone("the stored outputs of stage %s, which ran before it, are missing or changed", name)
		}
		taken.outputs[name] = path
		taken.earlier++
	}
	taken.containerID, taken.env, err = runner.PickUp(ctx, record.Handle, stageSource(prepared.root, record.Stage))
	return run, prepared, taken, err
}

// failPickUp ends the stage of a run that can be neither continued nor
// restarted, such as when its cluster stays out of reach. The record stays until
// CleanUpDetached has removed the container.
func (s *Service) failPickUp(ctx context.Context, record DetachedStage, cause error) error {
	cause = fmt.Errorf("pick up the stage left running: %w", cause)
	// The end is recorded even when a cancellation is the cause.
	saving := context.WithoutCancel(ctx)
	stages, err := s.Store.Stages(saving, record.RunID)
	if err != nil {
		return errors.Join(cause, err)
	}
	for _, stage := range stages {
		if stage.Name != record.Stage {
			continue
		}
		if stage.Logs, _, err = s.Store.StageLogs(saving, record.RunID, stage.Name); err != nil {
			return errors.Join(cause, err)
		}
		stage.Status, stage.Error = unsuccessful(ctx, cause)
		stage.FinishedAt = s.now()
		for index := range stage.Phases {
			if phase := &stage.Phases[index]; phase.Status == "running" {
				phase.Status, phase.Error, phase.FinishedAt = stage.Status, stage.Error, stage.FinishedAt
			}
		}
		if err := s.Store.SaveStage(saving, stage); err != nil {
			return errors.Join(cause, err)
		}
		return fmt.Errorf("stage %q: %w", stage.Name, locateFailure(cause, &stage))
	}
	return cause
}

// recordedDependencies returns the packages a run was given when it started.
func (s *Service) recordedDependencies(ctx context.Context, runID string) (map[string]packagestore.Entry, error) {
	records, err := s.Store.RunPackages(ctx, runID)
	if err != nil {
		return nil, fmt.Errorf("read the packages of run %s: %w", runID, err)
	}
	dependencies := make(map[string]packagestore.Entry)
	for _, record := range records {
		if record.Role != PackageConsumed {
			continue
		}
		entry, err := s.Packages.Entry(ctx, record.Package, packagestore.EntryName(record.Commit, record.Digest, record.Profile))
		if err != nil {
			return nil, fmt.Errorf("find package %s, which the run started with: %w", record.Package, err)
		}
		dependencies[record.Alias] = entry
	}
	return dependencies, nil
}

// discardDetached removes a stage's container, then its record. The record is
// kept when removing fails, so that CleanUpDetached tries again.
func (s *Service) discardDetached(ctx context.Context, record DetachedStage) error {
	if runner, ok := s.continuer(record.Platform); ok {
		if err := runner.Discard(ctx, record.Handle); err != nil && !errors.Is(err, ErrStageGone) {
			return err
		}
	}
	return s.Store.DeleteDetachedStage(ctx, record.RunID, record.Stage)
}

// CleanUpDetached ends what is left of stages that nothing will come back for:
// the job was cancelled or failed while no server was running it, or the `run`
// command that owned it died. Their runs are closed and their containers
// removed. No worker claims such a job, so this has to be called regularly.
func (s *Service) CleanUpDetached(ctx context.Context) error {
	abandoned, err := s.Store.AbandonedStages(ctx)
	if err != nil {
		return err
	}
	var problems []error
	for _, stage := range abandoned {
		if err := s.closeAbandoned(ctx, stage); err != nil {
			problems = append(problems, fmt.Errorf("close run %s: %w", stage.RunID, err))
			continue
		}
		if err := s.discardDetached(ctx, stage.DetachedStage); err != nil {
			problems = append(problems, fmt.Errorf("remove stage %q left by run %s: %w", stage.Stage, stage.RunID, err))
		}
	}
	return errors.Join(problems...)
}

func (s *Service) closeAbandoned(ctx context.Context, stage AbandonedStage) error {
	run, closed, err := s.Store.CloseRun(ctx, stage.RunID, stage.Cancelled, s.now())
	if err != nil || !closed || s.Summary == nil || !s.Summary.Enabled() {
		return err
	}
	repositories, err := s.Store.Repositories(ctx)
	if err != nil {
		s.Summary.NotRecorded(run.ID, err)
		return nil
	}
	for _, repo := range repositories {
		if repo.ID != run.Repository {
			continue
		}
		// The pipeline names the steps that ran; without it only stages count.
		prepared, prepareErr := s.prepare(ctx, repo, run)
		if err := errors.Join(prepareErr, prepared.remove()); err != nil {
			s.Summary.NotRecorded(run.ID, err)
			return nil
		}
		s.summarize(ctx, repo, run, prepared.spec)
	}
	return nil
}

// runSteps runs a stage's script and returns its output, which it also writes to
// live as it comes. The caller hides the environment's values in both.
func (s *Service) runSteps(ctx context.Context, docker Docker, prepared preparedRun, stageRun *StageRun, platform, containerID, script string, env map[string]string, live io.Writer) (string, error) {
	if runner, ok := continuerOf(docker); ok {
		handle, err := runner.Handle(containerID)
		if err != nil {
			return "", err
		}
		// Recorded first: a container whose steps run must never be unknown.
		if err := s.Store.SaveDetachedStage(ctx, DetachedStage{
			RunID: stageRun.RunID, Stage: stageRun.Name, EventID: prepared.eventID,
			Platform: platform, Handle: handle, StartedAt: s.now(),
		}); err != nil {
			return "", err
		}
		stageRun.detached, stageRun.leavable = true, prepared.returns
		if err := runner.Launch(ctx, containerID, script, env); err != nil {
			return "", err
		}
		return runner.Follow(ctx, containerID, live)
	}
	if len(env) == 0 {
		return docker.Exec(ctx, containerID, script, live)
	}
	runner, ok := docker.(EnvExecer)
	if !ok {
		return "", fmt.Errorf("this execution backend cannot give a stage its credentials yet")
	}
	return runner.ExecEnv(ctx, containerID, script, env, live)
}

func (s *Service) followTaken(ctx context.Context, platform, containerID string, live io.Writer) (string, error) {
	runner, ok := s.continuer(platform)
	if !ok {
		return "", fmt.Errorf("stages on platform %q cannot be continued", platform)
	}
	return runner.Follow(ctx, containerID, live)
}

// releaseDetached removes a stage's container after the stage's result was
// recorded, so that a crash in between cannot make finished steps run again.
// If it fails the record stays, and CleanUpDetached removes the container.
func (s *Service) releaseDetached(stageRun *StageRun, platform, containerID string) {
	if !stageRun.detached {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := s.dockerForPlatform(platform).Remove(ctx, containerID); err == nil {
		_ = s.Store.DeleteDetachedStage(ctx, stageRun.RunID, stageRun.Name)
	}
}

func joinNotes(notes ...string) string {
	var present []string
	for _, note := range notes {
		if note != "" {
			present = append(present, note)
		}
	}
	return strings.Join(present, "\n")
}
