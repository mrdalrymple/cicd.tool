package localdata

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
)

func TestBuildQueuePersistsDeduplicatesAndEnforcesPendingLimit(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	first := build.TriggerRequest{
		RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main",
		Commit: "commit-a", EventID: "event-a", EventType: "push", Trigger: "poll",
	}
	if active, err := store.HasActiveBuild(ctx, first.RepositoryURL, first.Commit); err != nil || active {
		t.Fatalf("active build before enqueue = %v, %v; want false", active, err)
	}
	added, err := store.EnqueueBuild(ctx, first, 1)
	if err != nil || !added {
		t.Fatalf("first enqueue = %v, %v; want inserted", added, err)
	}
	if active, err := store.HasActiveBuild(ctx, first.RepositoryURL, first.Commit); err != nil || !active {
		t.Fatalf("active build after enqueue = %v, %v; want true", active, err)
	}
	added, err = store.EnqueueBuild(ctx, first, 1)
	if err != nil || added {
		t.Fatalf("duplicate enqueue = %v, %v; want deduplicated", added, err)
	}
	duplicate := first
	duplicate.EventID = "event-a-duplicate"
	if added, err := store.EnqueueBuild(ctx, duplicate, 1); err != nil || added {
		t.Fatalf("same-commit enqueue with a new event ID = %v, %v; want deduplicated", added, err)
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
	if added, err := store.EnqueueBuild(ctx, duplicate, 1); err != nil || added {
		t.Fatalf("same-commit enqueue while running = %v, %v; want deduplicated", added, err)
	}
	if added, err := store.EnqueueBuild(ctx, second, 1); err != nil || !added {
		t.Fatalf("enqueue while first job is running = %v, %v; want inserted", added, err)
	}
	if err := store.CompleteBuildJob(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	if active, err := store.HasActiveBuild(ctx, first.RepositoryURL, first.Commit); err != nil || active {
		t.Fatalf("active build after completion = %v, %v; want false", active, err)
	}
	stats, err := store.BuildQueueStats(ctx)
	if err != nil || stats.Queued != 1 || stats.Succeeded != 1 {
		t.Fatalf("queue stats = %+v, err=%v; want one queued and one succeeded", stats, err)
	}
}

func TestBuildOperationalStatsReportQueueAndStartTrends(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	since := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fixtures := []struct {
		eventID string
		created time.Time
		started time.Time
	}{
		{"event-mon", time.Date(2026, 1, 5, 10, 28, 0, 0, time.UTC), time.Date(2026, 1, 5, 10, 30, 0, 0, time.UTC)},
		{"event-wed", time.Date(2026, 1, 7, 11, 56, 0, 0, time.UTC), time.Date(2026, 1, 7, 12, 0, 0, 0, time.UTC)},
		{"event-old", time.Date(2025, 12, 31, 23, 0, 0, 0, time.UTC), time.Date(2025, 12, 31, 23, 5, 0, 0, time.UTC)},
	}
	for _, fixture := range fixtures {
		request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", EventID: fixture.eventID}
		if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE build_queue SET created_at=?,started_at=?,status='succeeded' WHERE event_id=?`,
			storedTime(fixture.created), storedTime(fixture.started), fixture.eventID); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveRun(ctx, build.Run{
			ID: fixture.eventID, Status: "succeeded", StartedAt: fixture.started,
		}); err != nil {
			t.Fatal(err)
		}
	}
	stats, err := store.BuildOperationalStats(ctx, since)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Queue.Succeeded != len(fixtures) || stats.QueueWaitSamples != 2 || stats.AverageQueueTimeSeconds != 180 {
		t.Fatalf("operational stats = %+v; want three succeeded, two recent samples averaging 180 seconds", stats)
	}
	if len(stats.BuildStartsByHour) != 2 ||
		stats.BuildStartsByHour[0] != (build.BuildStartBucket{Weekday: "Monday", Hour: 10, Count: 1}) ||
		stats.BuildStartsByHour[1] != (build.BuildStartBucket{Weekday: "Wednesday", Hour: 12, Count: 1}) {
		t.Fatalf("build start buckets = %+v; want Monday 10:00 and Wednesday 12:00 UTC", stats.BuildStartsByHour)
	}
}

func TestWorkerHealthReportsAvailabilityAndStaleHeartbeats(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), DatabaseFile)
	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	observer, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer observer.Close()
	if err := store.UpdateWorkerHealth(ctx, "worker-ready", build.WorkerStateReady, ""); err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateWorkerHealth(ctx, "worker-docker", build.WorkerStateUnavailable,
		"Docker daemon is unavailable"); err != nil {
		t.Fatal(err)
	}
	staleAt := time.Now().UTC().Add(-build.WorkerHealthStaleAfter - time.Minute)
	if _, err := store.db.ExecContext(ctx, `UPDATE worker_health SET last_seen_at=? WHERE worker_id=?`,
		storedTime(staleAt), "worker-docker"); err != nil {
		t.Fatal(err)
	}
	workers, err := observer.WorkerStatuses(ctx, time.Now().UTC().Add(-build.WorkerHealthHistory))
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 2 || workers[0].WorkerID != "worker-docker" ||
		workers[0].Status != build.WorkerStateUnavailable ||
		workers[0].Detail != "Docker daemon is unavailable" || workers[0].Reporting ||
		workers[1].WorkerID != "worker-ready" || !workers[1].Reporting {
		t.Fatalf("worker statuses = %+v; want one stale Docker failure and one reporting ready worker", workers)
	}
	if err := store.UpdateWorkerHealth(ctx, "worker-ready", build.WorkerStateStopped, "Worker stopped."); err != nil {
		t.Fatal(err)
	}
	workers, err = observer.WorkerStatuses(ctx, time.Now().UTC().Add(-build.WorkerHealthHistory))
	if err != nil {
		t.Fatal(err)
	}
	if len(workers) != 2 || workers[1].Status != build.WorkerStateStopped || workers[1].Reporting {
		t.Fatalf("stopped worker status = %+v; want stopped and not reporting", workers)
	}
}

func TestBuildQueueReclaimsExpiredLeaseAndTracksCancellation(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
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
	var firstStart int64
	if err := store.db.QueryRowContext(ctx, `SELECT started_at FROM build_queue WHERE event_id=?`, "event-a").Scan(&firstStart); err != nil {
		t.Fatal(err)
	}
	time.Sleep(40 * time.Millisecond)
	second, claimed, err := store.ClaimBuildJob(ctx, "worker-b", time.Minute)
	if err != nil || !claimed || second.ID != first.ID || second.Attempts != 2 {
		t.Fatalf("reclaimed job = %+v, claimed=%v, err=%v; want same job on second attempt", second, claimed, err)
	}
	var reclaimedStart int64
	if err := store.db.QueryRowContext(ctx, `SELECT started_at FROM build_queue WHERE event_id=?`, "event-a").Scan(&reclaimedStart); err != nil {
		t.Fatal(err)
	}
	if reclaimedStart != firstStart {
		t.Fatalf("build first-start timestamp changed from %d to %d after lease recovery", firstStart, reclaimedStart)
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
	databasePath := filepath.Join(t.TempDir(), DatabaseFile)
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

func TestBuildJobStatesCoverOneRepository(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, request := range []build.TriggerRequest{
		{RepositoryURL: "https://example.test/a", Commit: "one"},
		{RepositoryURL: "https://example.test/b", Commit: "two"},
	} {
		if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
	}
	states, err := store.BuildJobStates(ctx, "https://example.test/a")
	if err != nil || len(states) != 1 || states["one"] != "queued" {
		t.Fatalf("states = %v, %v", states, err)
	}
}

func TestBuildQueueKeepsTheRebuildReason(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", Commit: "commit-a",
		Trigger: "web", RebuildReason: "base image patched"}
	if added, err := store.EnqueueBuild(ctx, request, 1); err != nil || !added {
		t.Fatalf("enqueue = %v, %v", added, err)
	}
	job, claimed, err := store.ClaimBuildJob(ctx, "worker", time.Minute)
	if err != nil || !claimed || job.Request.RebuildReason != "base image patched" {
		t.Fatalf("claimed %v %+v err=%v; want the reason kept", claimed, job.Request, err)
	}
}

func TestInlineBuildsShareTheCommitSlot(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", Commit: "commit-a", Trigger: "manual"}
	job, err := store.StartInlineBuild(ctx, request, "inline:host:1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartInlineBuild(ctx, request, "inline:host:2", time.Minute); !errors.Is(err, ErrBuildActive) ||
		!strings.Contains(err.Error(), "another run command") {
		t.Fatalf("second inline build error = %v, want the slot taken by another run command", err)
	}
	queued := request
	queued.Trigger = "web"
	if added, err := store.EnqueueBuild(ctx, queued, 5); err != nil || added {
		t.Fatalf("enqueue beside an inline build = %v, %v; want refused", added, err)
	}
	if claimed, found, err := store.ClaimBuildJob(ctx, "worker", time.Minute); err != nil || found {
		t.Fatalf("a worker claimed %+v (%v, %v); inline jobs are never claimed", claimed, found, err)
	}
	if err := store.CompleteBuildJob(ctx, job, nil); err != nil {
		t.Fatal(err)
	}
	if added, err := store.EnqueueBuild(ctx, queued, 5); err != nil || !added {
		t.Fatalf("enqueue after the inline build = %v, %v; want queued", added, err)
	}
	if _, err := store.StartInlineBuild(ctx, request, "inline:host:3", time.Minute); !errors.Is(err, ErrBuildActive) ||
		!strings.Contains(err.Error(), "queued (started by web)") {
		t.Fatalf("inline build beside a queued one: %v", err)
	}
}

func TestAnExpiredInlineBuildFailsAndFreesTheSlot(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", Commit: "commit-a", Trigger: "manual"}
	job, err := store.StartInlineBuild(ctx, request, "inline:host:1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	// The command died: its lease runs out.
	if _, err := store.db.ExecContext(ctx, `UPDATE build_queue SET lease_until=0 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	if claimed, found, err := store.ClaimBuildJob(ctx, "worker", time.Minute); err != nil || found {
		t.Fatalf("a worker claimed the expired inline job: %+v %v %v", claimed, found, err)
	}
	var status, lastError string
	if err := store.db.QueryRowContext(ctx, `SELECT status,last_error FROM build_queue WHERE id=?`, job.ID).Scan(&status, &lastError); err != nil {
		t.Fatal(err)
	}
	if status != "failed" || !strings.Contains(lastError, "stopped without finishing") {
		t.Fatalf("expired inline job = %s %q, want failed", status, lastError)
	}
	if _, err := store.StartInlineBuild(ctx, request, "inline:host:2", time.Minute); err != nil {
		t.Fatalf("the slot is still taken: %v", err)
	}
	if owned, _, err := store.RenewBuildLease(ctx, job, time.Minute); err != nil || owned {
		t.Fatalf("the dead command's lease renewed: %v %v", owned, err)
	}
}

func TestQueueSlotsIgnoreHowTheRepositoryURLIsSpelled(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	// A webhook names the clone URL; polling, the UI and the CLI the registered one.
	webhook := build.TriggerRequest{RepositoryURL: "https://GitHub.com/acme/tool.git", Commit: "commit-a", EventID: "delivery", Trigger: "webhook"}
	if added, err := store.EnqueueBuild(ctx, webhook, 5); err != nil || !added {
		t.Fatalf("webhook enqueue = %v, %v", added, err)
	}
	registered := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool", Commit: "commit-a", Trigger: "poll"}
	if added, err := store.EnqueueBuild(ctx, registered, 5); err != nil || added {
		t.Fatalf("poll enqueue of the same commit = %v, %v; want refused", added, err)
	}
	if _, err := store.StartInlineBuild(ctx, registered, "inline:host:1", time.Minute); !errors.Is(err, ErrBuildActive) {
		t.Fatalf("inline build of the same commit: %v, want refused", err)
	}
	if states, err := store.BuildJobStates(ctx, "https://github.com/acme/tool/"); err != nil || states["commit-a"] != "queued" {
		t.Fatalf("job states = %v, %v", states, err)
	}
}

func TestEnqueueRecoversAnExpiredInlineBuild(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool", Commit: "commit-a", Trigger: "manual"}
	job, err := store.StartInlineBuild(ctx, request, "inline:host:1", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := store.db.ExecContext(ctx, `UPDATE build_queue SET lease_until=0 WHERE id=?`, job.ID); err != nil {
		t.Fatal(err)
	}
	web := request
	web.Trigger = "web"
	if added, err := store.EnqueueBuild(ctx, web, 5); err != nil || !added {
		t.Fatalf("enqueue after the inline lease expired = %v, %v; want queued without a worker running", added, err)
	}
}

func TestBuildWaitingCountsWhatAWorkerCouldClaim(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	check := func(when string, want bool) {
		t.Helper()
		if waiting, err := store.BuildWaiting(ctx); err != nil || waiting != want {
			t.Fatalf("%s: waiting = %v, %v; want %v", when, waiting, err, want)
		}
	}
	expire := func() {
		t.Helper()
		if _, err := store.db.ExecContext(ctx, `UPDATE build_queue SET lease_until=0 WHERE status='running'`); err != nil {
			t.Fatal(err)
		}
	}
	check("empty queue", false)
	request := build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", Commit: "commit-a", Trigger: "manual"}
	if _, err := store.StartInlineBuild(ctx, request, "inline:host:1", time.Minute); err != nil {
		t.Fatal(err)
	}
	expire()
	check("an expired build of a run command", false)
	request.Commit, request.EventID = "commit-b", "event-b"
	if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
		t.Fatal(err)
	}
	check("a queued build", true)
	job, claimed, err := store.ClaimBuildJob(ctx, "worker", time.Minute)
	if err != nil || !claimed {
		t.Fatalf("claim = %v, %v", claimed, err)
	}
	check("a build that runs", false)
	expire()
	check("a build whose worker is gone", true)
	if job, claimed, err = store.ClaimBuildJob(ctx, "worker", time.Minute); err != nil || !claimed {
		t.Fatalf("second claim = %v, %v", claimed, err)
	}
	if err := store.BlockBuildJob(ctx, job, errors.New("no engine")); err != nil {
		t.Fatal(err)
	}
	check("a blocked build", false)
}

func TestTheDatabaseRefusesASecondActiveBuildOfACommit(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	insert := func(event, status string) error {
		_, err := store.db.ExecContext(ctx, `INSERT INTO build_queue
			(event_id,repository_url,repository_key,ref,commit_sha,event_type,trigger_source,retry,status,created_at)
			VALUES (?,'u','u','main','commit-a','push','poll',0,?,1)`, event, status)
		return err
	}
	for _, ended := range []string{"succeeded", "failed", "cancelled"} {
		if err := insert(ended, ended); err != nil {
			t.Fatal(err)
		}
	}
	for _, active := range []string{"queued", "running", "blocked"} {
		if err := insert(active, active); err != nil {
			t.Fatalf("a %s build after ended ones: %v", active, err)
		}
		for _, second := range []string{"queued", "running", "blocked"} {
			if insert("second", second) == nil {
				t.Errorf("a %s build was added beside a %s one", second, active)
			}
		}
		if _, err := store.db.ExecContext(ctx, `UPDATE build_queue SET status='failed' WHERE event_id=?`, active); err != nil {
			t.Fatal(err)
		}
	}
}
