package buildworker

import (
	"context"
	"errors"
	"fmt"
	"time"

	"app/internal/activity"
	"app/internal/build"
	"app/internal/localdata"
)

var ErrLeaseLost = errors.New("build queue lease was lost")

const (
	DefaultLeaseDuration = 2 * time.Minute
	DefaultPollInterval  = time.Second
)

type Queue interface {
	ClaimBuildJob(context.Context, string, time.Duration) (localdata.BuildJob, bool, error)
	RenewBuildLease(context.Context, localdata.BuildJob, time.Duration) (bool, bool, error)
	CompleteBuildJob(context.Context, localdata.BuildJob, error) error
	ReleaseBuildJob(context.Context, localdata.BuildJob) error
	BlockBuildJob(context.Context, localdata.BuildJob, error) error
}

type Executor interface {
	CheckBuildReadiness(context.Context) error
	TriggerRequest(context.Context, build.TriggerRequest) (build.Run, error)
}

type Worker struct {
	ID            string
	Queue         Queue
	Executor      Executor
	LeaseDuration time.Duration
	PollInterval  time.Duration
	OnReadiness   func(error)
	OnBuildStart  func(localdata.BuildJob)
	// OnBuildEnd is told how a job ended for this worker. The run has no ID
	// when the build did not get that far, and err is nil after a success.
	OnBuildEnd func(job localdata.BuildJob, end BuildEnd, run build.Run, err error)
}

// BuildEnd is how a job ended for the worker that had it.
type BuildEnd string

const (
	BuildSucceeded BuildEnd = "succeeded"
	BuildFailed    BuildEnd = "failed"
	BuildCancelled BuildEnd = "cancelled"
	BuildBlocked   BuildEnd = "blocked"
	// BuildReturned is a job given back to the queue by a worker that stops.
	BuildReturned BuildEnd = "returned"
	// BuildLost is a job that the worker no longer holds.
	BuildLost BuildEnd = "lost"
)

type readinessState struct {
	known bool
	ready bool
}

func (w Worker) Run(ctx context.Context) error {
	if w.ID == "" || w.Queue == nil || w.Executor == nil {
		return fmt.Errorf("build worker dependencies are not configured")
	}
	leaseDuration := w.LeaseDuration
	if leaseDuration <= 0 {
		leaseDuration = DefaultLeaseDuration
	}
	pollInterval := w.PollInterval
	if pollInterval <= 0 {
		pollInterval = DefaultPollInterval
	}
	readiness := readinessState{}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := w.waitForReadiness(ctx, pollInterval, &readiness); err != nil {
			return err
		}
		job, claimed, err := w.Queue.ClaimBuildJob(ctx, w.ID, leaseDuration)
		if err != nil {
			return fmt.Errorf("claim build queue job: %w", err)
		}
		if !claimed {
			timer := time.NewTimer(pollInterval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return ctx.Err()
			case <-timer.C:
			}
			continue
		}
		if err := w.execute(ctx, job, leaseDuration); err != nil {
			return err
		}
	}
}

func (w Worker) waitForReadiness(ctx context.Context, interval time.Duration, state *readinessState) error {
	for {
		err := w.Executor.CheckBuildReadiness(ctx)
		if err == nil {
			if w.OnReadiness != nil && (!state.known || !state.ready) {
				w.OnReadiness(nil)
			}
			state.known = true
			state.ready = true
			return nil
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if w.OnReadiness != nil && (!state.known || state.ready) {
			w.OnReadiness(err)
		}
		state.known = true
		state.ready = false

		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func (w Worker) execute(ctx context.Context, job localdata.BuildJob, leaseDuration time.Duration) error {
	var run build.Run
	var buildErr error
	cancelled := false
	end := func(how BuildEnd, err error) {
		if w.OnBuildEnd != nil {
			w.OnBuildEnd(job, how, run, err)
		}
	}
	if w.OnBuildStart != nil {
		w.OnBuildStart(job)
	}
	request := job.Request
	// A stopped worker gives the job back, so a stage may go on without it.
	request.Returns = true
	heartbeatErr := Hold(ctx, w.Queue, job, leaseDuration, func(buildContext context.Context) {
		needed := activity.NeededBy(buildContext, fmt.Sprintf("job %d", job.ID), job.ID)
		run, buildErr = w.Executor.TriggerRequest(needed, request)
		cancelled = errors.Is(context.Cause(buildContext), build.ErrCancelled)
	})
	if heartbeatErr != nil {
		end(BuildLost, heartbeatErr)
		if errors.Is(heartbeatErr, ErrLeaseLost) {
			return nil
		}
		return heartbeatErr
	}
	if ctx.Err() != nil {
		releaseContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := w.Queue.ReleaseBuildJob(releaseContext, job); err != nil {
			return errors.Join(ctx.Err(), err)
		}
		end(BuildReturned, nil)
		return ctx.Err()
	}
	completeContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if errors.Is(buildErr, build.ErrInfrastructureUnavailable) || errors.Is(buildErr, build.ErrDependencyUnavailable) {
		if err := w.Queue.BlockBuildJob(completeContext, job, buildErr); err != nil {
			return err
		}
		end(BuildBlocked, buildErr)
		return nil
	}
	if err := w.Queue.CompleteBuildJob(completeContext, job, buildErr); err != nil {
		return err
	}
	switch {
	case cancelled:
		end(BuildCancelled, buildErr)
	case buildErr != nil:
		end(BuildFailed, buildErr)
	default:
		end(BuildSucceeded, nil)
	}
	return nil
}

// Renewer keeps a claimed job's lease.
type Renewer interface {
	RenewBuildLease(context.Context, localdata.BuildJob, time.Duration) (bool, bool, error)
}

// Hold runs work while renewing a claimed job's lease, and cancels the work's
// context when the lease is lost, cannot be renewed, or someone asks to cancel
// the job. It returns ErrLeaseLost or the renewal error in those cases, after
// work has returned.
func Hold(ctx context.Context, queue Renewer, job localdata.BuildJob, leaseDuration time.Duration, work func(context.Context)) error {
	buildContext, cancelBuild := context.WithCancelCause(ctx)
	defer cancelBuild(nil)
	stopHeartbeat := make(chan struct{})
	heartbeatDone := make(chan struct{})
	heartbeatErrors := make(chan error, 1)
	go func() {
		defer close(heartbeatDone)
		interval := leaseDuration / 3
		if interval < time.Second {
			interval = time.Second
		}
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stopHeartbeat:
				return
			case <-buildContext.Done():
				return
			case <-ticker.C:
				renewContext, cancel := context.WithTimeout(context.Background(), interval)
				owned, cancelRequested, err := queue.RenewBuildLease(renewContext, job, leaseDuration)
				cancel()
				if err != nil {
					heartbeatErrors <- fmt.Errorf("renew lease for build queue job %d: %w", job.ID, err)
					cancelBuild(nil)
					return
				}
				if !owned {
					heartbeatErrors <- ErrLeaseLost
					cancelBuild(nil)
					return
				}
				if cancelRequested {
					cancelBuild(build.ErrCancelled)
					return
				}
			}
		}
	}()
	work(buildContext)
	close(stopHeartbeat)
	<-heartbeatDone
	select {
	case err := <-heartbeatErrors:
		return err
	default:
		return nil
	}
}
