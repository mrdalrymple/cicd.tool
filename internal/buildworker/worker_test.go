package buildworker

import (
	"context"
	"errors"
	"testing"
	"time"

	"cicd/internal/build"
	"cicd/internal/localdata"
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

type fakeQueue struct {
	completed int
	released  int
}

func (*fakeQueue) ClaimBuildJob(context.Context, string, time.Duration) (localdata.BuildJob, bool, error) {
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

type fakeExecutor struct {
	calls   int
	request build.TriggerRequest
	started chan struct{}
}

func (e *fakeExecutor) TriggerRequest(ctx context.Context, request build.TriggerRequest) (build.Run, error) {
	e.calls++
	e.request = request
	if e.started != nil {
		close(e.started)
		<-ctx.Done()
		return build.Run{}, ctx.Err()
	}
	return build.Run{Status: "succeeded"}, nil
}
