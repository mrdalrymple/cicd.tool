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

func TestBlockedBuildWaitsForRetryAcrossRestarts(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), DatabaseFile)
	store, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { store.Close() }()
	request := build.TriggerRequest{RepositoryURL: "https://example.com/tool.git", Commit: strings.Repeat("a", 40)}
	if added, err := store.EnqueueBuild(ctx, request, 10); err != nil || !added {
		t.Fatalf("enqueue = %v, %v", added, err)
	}
	claim := func() (BuildJob, bool) {
		t.Helper()
		job, claimed, err := store.ClaimBuildJob(ctx, "worker-1", time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return job, claimed
	}
	job, _ := claim()
	if err := store.BlockBuildJob(ctx, job, &build.MissingPackagesError{Packages: []string{"acme/lib@1.0"}}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = OpenStore(ctx, path); err != nil {
		t.Fatal(err)
	}

	if _, claimed := claim(); claimed {
		t.Fatal("blocked build was claimed without a retry")
	}
	if added, err := store.EnqueueBuild(ctx, request, 10); err != nil || added {
		t.Fatalf("duplicate of blocked build = %v, %v; want ignored", added, err)
	}
	blocked, err := store.BlockedBuilds(ctx)
	if err != nil || len(blocked) != 1 || !strings.Contains(blocked[0].Reason, "acme/lib@1.0") ||
		blocked[0].Kind != build.BlockedPackage || !strings.Contains(blocked[0].Summary, "acme/lib@1.0") {
		t.Fatalf("blocked builds = %#v, %v", blocked, err)
	}
	stats, err := store.BuildQueueStats(ctx)
	if err != nil || stats.Blocked != 1 || stats.Failed != 0 {
		t.Fatalf("stats = %#v, %v", stats, err)
	}

	if found, err := store.RetryBlockedBuild(ctx, request.RepositoryURL, request.Commit); err != nil || !found {
		t.Fatalf("retry = %v, %v", found, err)
	}
	job, claimed := claim()
	if !claimed || job.Attempts != 1 {
		t.Fatalf("retried claim = %v, attempts %d; want claimed first attempt", claimed, job.Attempts)
	}
	if err := store.BlockBuildJob(ctx, job, errors.New("still refused")); err != nil {
		t.Fatal(err)
	}
	if found, err := store.DismissBlockedBuild(ctx, request.RepositoryURL, request.Commit); err != nil || !found {
		t.Fatalf("dismiss = %v, %v", found, err)
	}
	if active, err := store.HasActiveBuild(ctx, request.RepositoryURL, request.Commit); err != nil || active {
		t.Fatalf("active after dismiss = %v, %v; want buildable again", active, err)
	}
}
