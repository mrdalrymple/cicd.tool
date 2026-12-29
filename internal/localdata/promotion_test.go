package localdata

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"app/internal/build"
)

func TestPromotionsSurviveTheQueueAndTheRunRecord(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	request := build.TriggerRequest{RepositoryURL: "https://example.com/a", Commit: "one", Trigger: "web", Promotion: "release", PromotedRun: "built"}
	if added, err := store.EnqueueBuild(ctx, request, 10); err != nil || !added {
		t.Fatalf("enqueue = %v, %v", added, err)
	}
	// The promotion holds the commit's slot like any build, and keeps being a
	// promotion when it was held and is tried again.
	for _, attempt := range []string{"first", "after being blocked"} {
		job, claimed, err := store.ClaimBuildJob(ctx, "worker", time.Minute)
		if err != nil || !claimed || job.Request.Promotion != "release" || job.Request.PromotedRun != "built" {
			t.Fatalf("%s: job = %+v, %v, %v", attempt, job, claimed, err)
		}
		if err := store.BlockBuildJob(ctx, job, build.ErrInfrastructureUnavailable); err != nil {
			t.Fatal(err)
		}
		if retried, err := store.RetryBlockedBuild(ctx, request.RepositoryURL, request.Commit); err != nil || !retried {
			t.Fatalf("retry = %v, %v", retried, err)
		}
	}
	request.Commit = "two"
	if job, err := store.StartInlineBuild(ctx, request, "command", time.Minute); err != nil || job.Request.Promotion != "release" {
		t.Fatalf("inline job = %+v, %v", job, err)
	}

	start := time.Unix(1000, 0).UTC()
	for _, run := range []build.Run{
		{ID: "built", Repository: "r", Commit: "one", Status: "succeeded", StartedAt: start, FinishedAt: start},
		{ID: "released", Repository: "r", Commit: "one", Status: "failed", StartedAt: start.Add(time.Hour), FinishedAt: start.Add(time.Hour), Promotion: "release", PromotedRun: "built", Tag: "v1"},
	} {
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	if runs, err := store.Runs(ctx, "released"); err != nil || len(runs) != 1 || runs[0].Promotion != "release" || runs[0].PromotedRun != "built" || runs[0].Tag != "v1" {
		t.Fatalf("recorded promotion = %+v, %v", runs, err)
	}
	if statuses, err := store.LatestRunStatuses(ctx, "r"); err != nil || statuses["one"] != "succeeded" {
		t.Errorf("the commit's status = %v, %v; a failed promotion must not change it", statuses, err)
	}
}
