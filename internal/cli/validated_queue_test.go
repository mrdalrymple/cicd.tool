package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"app/internal/activity"
	"app/internal/build"
	"app/internal/buildworker"
	"app/internal/config"
	"app/internal/localdata"
	"app/internal/product"
)

type testPipelineValidator struct {
	err error
}

func (v testPipelineValidator) ValidatePipeline(context.Context, string, string) error {
	return v.err
}

func TestPipelineValidatingQueueRejectsInvalidPipelineBeforeEnqueue(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RegisterRepositories(ctx, []build.Repository{{ID: "app", URL: "https://example.com/acme/app", FullName: "acme/app"}}); err != nil {
		t.Fatal(err)
	}

	validationFailure := &build.PipelineValidationError{Err: errors.New("required file " + product.PipelineFile + " is missing")}
	queue := pipelineValidatingQueue{Store: store, validator: testPipelineValidator{err: validationFailure}}
	added, err := queue.EnqueueBuild(ctx, build.TriggerRequest{
		RepositoryURL: "https://example.com/acme/app.git",
		Commit:        "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
	}, 10)
	var validationErr *build.PipelineValidationError
	if added || !errors.As(err, &validationErr) {
		t.Fatalf("EnqueueBuild result = %v, %v; want pipeline validation failure", added, err)
	}
	stats, err := store.BuildQueueStats(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if stats.Queued != 0 {
		t.Fatalf("queued builds = %d, want invalid pipeline not to enter the queue", stats.Queued)
	}
}

func TestQueuedBuildsNameTheRegisteredRepository(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RegisterRepositories(ctx, []build.Repository{{ID: "app", URL: "https://example.com/acme/app", FullName: "acme/app"}}); err != nil {
		t.Fatal(err)
	}
	queue := pipelineValidatingQueue{Store: store, validator: testPipelineValidator{}}
	if added, err := queue.EnqueueBuild(ctx, build.TriggerRequest{RepositoryURL: "https://example.com/acme/other.git", Commit: "one"}, 10); added || !errors.Is(err, build.ErrNotRegistered) {
		t.Errorf("a build of an unregistered repository: %v, %v", added, err)
	}
	if added, err := queue.EnqueueBuild(ctx, build.TriggerRequest{RepositoryURL: "https://example.com/acme/app.git", Commit: "one"}, 10); !added || err != nil {
		t.Fatalf("EnqueueBuild = %v, %v", added, err)
	}
	job, claimed, err := store.ClaimBuildJob(ctx, "worker", time.Minute)
	if err != nil || !claimed || job.Request.RepositoryURL != "https://example.com/acme/app" {
		t.Errorf("job = %+v, %v, %v; want the registered URL", job, claimed, err)
	}
}

func TestQueueActivity(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const url = "https://example.com/acme/app"
	if err := store.RegisterRepositories(ctx, []build.Repository{{ID: "app", URL: url, FullName: "acme/app"}}); err != nil {
		t.Fatal(err)
	}
	log := activity.New(store, io.Discard, "web")
	queue := pipelineValidatingQueue{Store: store, validator: testPipelineValidator{}, activity: log}
	request := build.TriggerRequest{RepositoryURL: url + ".git", Commit: "one", Trigger: "webhook"}
	for range 2 {
		if _, err := queue.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
	}
	// A waiting release tag keeps asking, which is not worth a line each time.
	tag := build.TriggerRequest{RepositoryURL: url, Commit: "one", Trigger: "tag", Promotion: "production"}
	for range 3 {
		if added, err := queue.EnqueueBuild(ctx, tag, 10); added || err != nil {
			t.Fatal(added, err)
		}
	}
	tag.Commit = "two"
	if added, err := queue.EnqueueBuild(ctx, tag, 10); !added || err != nil {
		t.Fatal(added, err)
	}
	job, _, err := store.ClaimBuildJob(ctx, "worker", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if err := store.BlockBuildJob(ctx, job, build.ErrInfrastructureUnavailable); err != nil {
		t.Fatal(err)
	}
	if retried, err := queue.RetryBlockedBuild(ctx, url, "one"); !retried || err != nil {
		t.Fatal(retried, err)
	}
	if cancelled, err := queue.CancelBuilds(ctx); cancelled != 2 || err != nil {
		t.Fatal(cancelled, err)
	}
	log.Close()
	page, err := store.Activity(ctx, activity.Query{Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, event := range page.Events {
		got = append(got, fmt.Sprintf("%s %s %d %s", event.Repository[strings.LastIndex(event.Repository, "/")+1:], event.Commit, event.Job, event.Message))
	}
	want := []string{
		"app one 1 Build queued by webhook.",
		"app one 1 Not queued again: a build of this commit is already queued, running or blocked.",
		"app two 2 Release (production) queued by tag.",
		"app one 1 Blocked build queued again.",
		"  0 All builds cancelled on request: 2.",
	}
	if !slices.Equal(got, want) {
		t.Errorf("recorded:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

func TestABuildFailureIsOnlySummarized(t *testing.T) {
	job := localdata.BuildJob{ID: 7, Request: build.TriggerRequest{RepositoryURL: "https://example.com/acme/app", Commit: "one"}}
	failed := errors.New("run step 2: exit status 3: step output with a secret")
	event := buildEndEvent(job, buildworker.BuildFailed,
		build.Run{ID: "run", Failure: &build.Failure{Kind: build.FailureBuild, Stage: "test", ExitStatus: 3}}, failed)
	if event.Message != "Job 7 failed: build failure in stage test, exit status 3" || !event.Problem || event.Run != "run" || event.Job != 7 {
		t.Errorf("event = %+v", event)
	}
	if event := buildEndEvent(job, buildworker.BuildCancelled, build.Run{ID: "run"}, failed); event.Problem || event.Message != "Job 7 cancelled." {
		t.Errorf("event = %+v", event)
	}
}

func TestActivityIsCleanedUp(t *testing.T) {
	ctx := context.Background()
	store, err := localdata.OpenStore(ctx, filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Now()
	if err := store.SaveActivity(ctx, []activity.Event{
		{At: now.Add(-7 * time.Hour), Message: "old"}, {At: now.Add(-5 * time.Hour), Message: "recent"},
	}); err != nil {
		t.Fatal(err)
	}
	left := func() int {
		page, err := store.Activity(ctx, activity.Query{Limit: 10})
		if err != nil {
			t.Fatal(err)
		}
		return len(page.Events)
	}
	cleanup := maintenance{store: store, out: io.Discard, now: func() time.Time { return now }}
	cleanup.cfg.Maintenance.External = []string{config.CleanupActivity}
	cleanup.cleanUpActivity(ctx)
	if left() != 2 {
		t.Error("activity was cleaned up although something else does that")
	}
	cleanup.cfg.Maintenance.External = nil
	cleanup.cleanUpActivity(ctx)
	if left() != 1 {
		t.Errorf("%d events are left, want the recent one", left())
	}
}
