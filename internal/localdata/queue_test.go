package localdata

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"cicd/internal/build"
)

func TestBuildQueuePersistsDeduplicatesAndEnforcesPendingLimit(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "cicd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first := build.TriggerRequest{
		RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main",
		Commit: "commit-a", EventID: "event-a", EventType: "push", Trigger: "poll",
	}
	added, err := store.EnqueueBuild(ctx, first, 1)
	if err != nil || !added {
		t.Fatalf("first enqueue = %v, %v; want inserted", added, err)
	}
	added, err = store.EnqueueBuild(ctx, first, 1)
	if err != nil || added {
		t.Fatalf("duplicate enqueue = %v, %v; want deduplicated", added, err)
	}
	second := first
	second.EventID = "event-b"
	second.Commit = "commit-b"
	if _, err := store.EnqueueBuild(ctx, second, 1); !errors.Is(err, build.ErrQueueFull) {
		t.Fatalf("enqueue beyond pending limit error = %v; want queue full", err)
	}

	job, claimed, err := store.ClaimBuildJob(ctx, "worker-a", time.Minute)
	if err != nil || !claimed || job.Request.EventID != "event-a" || job.Attempts != 1 {
		t.Fatalf("claimed job = %+v, claimed=%v, err=%v", job, claimed, err)
	}
	if added, err := store.EnqueueBuild(ctx, second, 1); err != nil || !added {
		t.Fatalf("enqueue while first job is running = %v, %v; want inserted", added, err)
	}
	if err := store.CompleteBuildJob(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	stats, err := store.BuildQueueStats(ctx)
	if err != nil || stats.Queued != 1 || stats.Succeeded != 1 {
		t.Fatalf("queue stats = %+v, err=%v; want one queued and one succeeded", stats, err)
	}
}

func TestBuildQueueReclaimsExpiredLeaseAndTracksCancellation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "cicd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{
		RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main",
		Commit: "commit-a", EventID: "event-a", Trigger: "webhook",
	}
	if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
		t.Fatal(err)
	}
	first, claimed, err := store.ClaimBuildJob(ctx, "worker-a", 20*time.Millisecond)
	if err != nil || !claimed {
		t.Fatalf("first claim = %+v, claimed=%v, err=%v", first, claimed, err)
	}
	time.Sleep(40 * time.Millisecond)
	second, claimed, err := store.ClaimBuildJob(ctx, "worker-b", time.Minute)
	if err != nil || !claimed || second.ID != first.ID || second.Attempts != 2 {
		t.Fatalf("reclaimed job = %+v, claimed=%v, err=%v; want same job on second attempt", second, claimed, err)
	}

	if count, err := store.CancelBuilds(ctx); err != nil || count != 1 {
		t.Fatalf("cancel running builds = %d, %v; want one cancellation request", count, err)
	}
	owned, cancelRequested, err := store.RenewBuildLease(ctx, second, time.Minute)
	if err != nil || !owned || !cancelRequested {
		t.Fatalf("renew after cancellation = owned:%v cancel:%v err:%v", owned, cancelRequested, err)
	}
	if err := store.CompleteBuildJob(ctx, second, nil); err != nil {
		t.Fatal(err)
	}
	stats, err := store.BuildQueueStats(ctx)
	if err != nil || stats.Cancelled != 1 || stats.Running != 0 {
		t.Fatalf("queue stats = %+v, err=%v; want one cancelled job", stats, err)
	}
}

func TestBuildQueueConcurrentWorkersClaimDistinctJobs(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), "cicd.db")
	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	otherStore, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer otherStore.Close()
	request := build.TriggerRequest{
		RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main",
		Commit: "commit-a", EventID: "event-a", Trigger: "webhook",
	}
	if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
		t.Fatal(err)
	}

	type claimResult struct {
		job     BuildJob
		claimed bool
		err     error
	}
	results := make(chan claimResult, 2)
	for _, worker := range []struct {
		id    string
		store *Store
	}{{"worker-a", store}, {"worker-b", otherStore}} {
		go func(workerID string, workerStore *Store) {
			job, claimed, err := workerStore.ClaimBuildJob(ctx, workerID, time.Minute)
			results <- claimResult{job: job, claimed: claimed, err: err}
		}(worker.id, worker.store)
	}
	first := <-results
	second := <-results
	if first.err != nil || second.err != nil {
		t.Fatalf("concurrent claims returned errors: %v, %v", first.err, second.err)
	}
	if first.claimed == second.claimed {
		t.Fatalf("concurrent claims = %+v and %+v; want exactly one worker to claim the job", first, second)
	}
}
