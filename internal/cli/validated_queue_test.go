package cli

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"app/internal/build"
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
