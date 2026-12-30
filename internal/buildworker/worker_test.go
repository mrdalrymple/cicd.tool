package buildworker

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/localdata"
)

func TestWorkerExecutesClaimedJobAndPersistsOutcome(t *testing.T) {
	queue := &fakeQueue{}
	executor := &fakeExecutor{}
	worker := Worker{ID: "worker", Queue: queue, Executor: executor}
	job := localdata.BuildJob{
		ID: 42, WorkerID: "worker", LeaseToken: "lease",
		Request: build.TriggerRequest{RepositoryURL: "repo", Commit: "commit"},
	}

	if err := worker.execute(context.Background(), job, time.Minute); err != nil {
		t.Fatal(err)
	}
	if executor.calls != 1 || executor.request.Commit != "commit" || queue.completed != 1 || queue.released != 0 {
		t.Fatalf("executor calls=%d request=%+v completed=%d released=%d",
			executor.calls, executor.request, queue.completed, queue.released)
	}
}

func TestWorkerBlocksJobWhenInfrastructureIsUnavailable(t *testing.T) {
	queue := &fakeQueue{}
	executor := &fakeExecutor{buildErr: fmt.Errorf("%w: refused", build.ErrInfrastructureUnavailable)}
	failures := 0
	worker := Worker{
		ID: "worker-1", Queue: queue, Executor: executor,
		OnBuildEnd: func(_ localdata.BuildJob, end BuildEnd, _ build.Run, _ error) {
			if end != BuildBlocked {
				failures++
			}
		},
	}
	if err := worker.execute(context.Background(), localdata.BuildJob{ID: 1}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if queue.blocked != 1 || queue.completed != 0 || failures != 0 {
		t.Fatalf("blocked/completed/failures = %d/%d/%d; want 1/0/0", queue.blocked, queue.completed, failures)
	}
}

func TestWorkerBlocksJobWhenDependencyIsUnavailable(t *testing.T) {
	queue := &fakeQueue{}
	executor := &fakeExecutor{buildErr: fmt.Errorf("%w: refused", build.ErrDependencyUnavailable)}
	failures := 0
	worker := Worker{
		ID: "worker-1", Queue: queue, Executor: executor,
		OnBuildEnd: func(_ localdata.BuildJob, end BuildEnd, _ build.Run, _ error) {
			if end != BuildBlocked {
				failures++
			}
		},
	}
	if err := worker.execute(context.Background(), localdata.BuildJob{ID: 1}, time.Minute); err != nil {
		t.Fatal(err)
	}
	if queue.blocked != 1 || queue.completed != 0 || failures != 0 {
		t.Fatalf("blocked/completed/failures = %d/%d/%d; want 1/0/0", queue.blocked, queue.completed, failures)
	}
}

func TestWorkerReleasesClaimWhenShuttingDown(t *testing.T) {
	queue := &fakeQueue{}
	executor := &fakeExecutor{started: make(chan struct{})}
	worker := Worker{ID: "worker", Queue: queue, Executor: executor}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		done <- worker.execute(ctx, localdata.BuildJob{
			ID: 42, WorkerID: "worker", LeaseToken: "lease",
		}, time.Minute)
	}()
	<-executor.started
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("worker execute error = %v; want context cancellation", err)
	}
	if queue.released != 1 || queue.completed != 0 {
		t.Fatalf("released=%d completed=%d; want job returned to queue", queue.released, queue.completed)
	}
}

func TestWorkerWaitsForExecutorReadinessBeforeClaiming(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	queue := &fakeQueue{}
	executor := &fakeExecutor{readinessErrors: []error{errors.New("Docker daemon is unavailable")}}
	queue.onClaim = func() {
		if executor.readinessCalls != 2 {
			t.Errorf("queue claimed after %d readiness checks; want 2", executor.readinessCalls)
		}
		cancel()
	}
	readiness := make(chan error, 2)
	worker := Worker{
		ID: "worker", Queue: queue, Executor: executor, PollInterval: time.Millisecond,
		OnReadiness: func(err error) { readiness <- err },
	}

	err := worker.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("worker run error = %v; want context cancellation", err)
	}
	if executor.readinessCalls != 2 || queue.claimCalls != 1 {
		t.Fatalf("readiness checks=%d queue claims=%d; want 2 checks and 1 claim",
			executor.readinessCalls, queue.claimCalls)
	}
	if unavailable := <-readiness; unavailable == nil {
		t.Fatal("readiness callback did not report unavailable executor")
	}
	if ready := <-readiness; ready != nil {
		t.Fatalf("readiness callback error = %v; want nil after executor recovers", ready)
	}
}

func TestWorkerRechecksReadinessBeforeClaimingAnotherJob(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	queue := &fakeQueue{}
	executor := &fakeExecutor{readinessErrors: []error{nil, errors.New("Docker daemon is unavailable")}}
	queue.onClaim = func() {
		if queue.claimCalls == 2 {
			if executor.readinessCalls != 3 {
				t.Errorf("second queue claim followed %d readiness checks; want 3", executor.readinessCalls)
			}
			cancel()
		}
	}
	readiness := make(chan error, 3)
	worker := Worker{
		ID: "worker", Queue: queue, Executor: executor, PollInterval: time.Millisecond,
		OnReadiness: func(err error) { readiness <- err },
	}

	err := worker.Run(ctx)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("worker run error = %v; want context cancellation", err)
	}
	if executor.readinessCalls != 3 || queue.claimCalls != 2 {
		t.Fatalf("readiness checks=%d queue claims=%d; want 3 checks and 2 claims",
			executor.readinessCalls, queue.claimCalls)
	}
	if ready := <-readiness; ready != nil {
		t.Fatalf("initial readiness error = %v; want ready", ready)
	}
	if unavailable := <-readiness; unavailable == nil {
		t.Fatal("readiness callback did not report Docker unavailability")
	}
	if recovered := <-readiness; recovered != nil {
		t.Fatalf("recovered readiness error = %v; want ready", recovered)
	}
}

type fakeQueue struct {
	completed  int
	released   int
	blocked    int
	claimCalls int
	onClaim    func()
}

func (q *fakeQueue) ClaimBuildJob(context.Context, string, time.Duration) (localdata.BuildJob, bool, error) {
	q.claimCalls++
	if q.onClaim != nil {
		q.onClaim()
	}
	return localdata.BuildJob{}, false, nil
}

func (*fakeQueue) RenewBuildLease(context.Context, localdata.BuildJob, time.Duration) (bool, bool, error) {
	return true, false, nil
}

func (q *fakeQueue) CompleteBuildJob(_ context.Context, _ localdata.BuildJob, _ error) error {
	q.completed++
	return nil
}

func (q *fakeQueue) ReleaseBuildJob(_ context.Context, _ localdata.BuildJob) error {
	q.released++
	return nil
}

func (q *fakeQueue) BlockBuildJob(context.Context, localdata.BuildJob, error) error {
	q.blocked++
	return nil
}

type fakeExecutor struct {
	buildErr        error
	calls           int
	request         build.TriggerRequest
	started         chan struct{}
	readinessErrors []error
	readinessCalls  int
}

func (e *fakeExecutor) CheckBuildReadiness(context.Context) error {
	e.readinessCalls++
	if e.readinessCalls <= len(e.readinessErrors) {
		return e.readinessErrors[e.readinessCalls-1]
	}
	return nil
}

func (e *fakeExecutor) TriggerRequest(ctx context.Context, request build.TriggerRequest) (build.Run, error) {
	e.calls++
	e.request = request
	if e.started != nil {
		close(e.started)
		<-ctx.Done()
		return build.Run{}, ctx.Err()
	}
	return build.Run{Status: "succeeded"}, e.buildErr
}

type cancellingQueue struct{ fakeQueue }

func (*cancellingQueue) RenewBuildLease(context.Context, localdata.BuildJob, time.Duration) (bool, bool, error) {
	return true, true, nil
}

func TestHoldTellsARequestedCancellationFromAShutdown(t *testing.T) {
	cause := func(ctx context.Context, queue Renewer) (cause error) {
		if err := Hold(ctx, queue, localdata.BuildJob{}, time.Second, func(ctx context.Context) {
			<-ctx.Done()
			cause = context.Cause(ctx)
		}); err != nil {
			t.Fatal(err)
		}
		return cause
	}
	if got := cause(context.Background(), &cancellingQueue{}); !errors.Is(got, build.ErrCancelled) {
		t.Errorf("a requested cancellation has cause %v", got)
	}
	stopping, stop := context.WithCancel(context.Background())
	stop()
	if got := cause(stopping, &fakeQueue{}); errors.Is(got, build.ErrCancelled) {
		t.Errorf("a shutdown has cause %v", got)
	}
}

func TestWorkerTellsHowJobsEnd(t *testing.T) {
	broken := errors.New("broken")
	for _, test := range []struct {
		want     BuildEnd
		queue    Queue
		executor *fakeExecutor
	}{
		{BuildSucceeded, &fakeQueue{}, &fakeExecutor{}},
		{BuildFailed, &fakeQueue{}, &fakeExecutor{buildErr: broken}},
		{BuildBlocked, &fakeQueue{}, &fakeExecutor{buildErr: build.ErrInfrastructureUnavailable}},
		{BuildCancelled, &cancellingQueue{}, &fakeExecutor{started: make(chan struct{})}},
	} {
		var told []string
		worker := Worker{ID: "worker", Queue: test.queue, Executor: test.executor,
			OnBuildStart: func(job localdata.BuildJob) { told = append(told, "start") },
			OnBuildEnd: func(_ localdata.BuildJob, end BuildEnd, _ build.Run, err error) {
				if (err == nil) != (end == BuildSucceeded) {
					t.Errorf("%s with error %v", end, err)
				}
				told = append(told, string(end))
			}}
		if err := worker.execute(context.Background(), localdata.BuildJob{ID: 1}, time.Second); err != nil {
			t.Fatal(err)
		}
		if len(told) != 2 || told[0] != "start" || told[1] != string(test.want) {
			t.Errorf("told %q, want start and %s", told, test.want)
		}
	}
}
