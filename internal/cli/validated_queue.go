package cli

import (
	"context"
	"fmt"

	"app/internal/activity"
	"app/internal/build"
	"app/internal/localdata"
)

type pipelineValidator interface {
	ValidatePipeline(context.Context, string, string) error
}

// pipelineValidatingQueue takes only builds of registered repositories whose
// commit has a usable pipeline.
type pipelineValidatingQueue struct {
	*localdata.Store
	validator pipelineValidator
	activity  *activity.Log
}

func (q pipelineValidatingQueue) EnqueueBuild(ctx context.Context, request build.TriggerRequest, maxQueued int) (bool, error) {
	if q.Store == nil || q.validator == nil {
		return false, fmt.Errorf("pipeline-validating build queue is not configured")
	}
	// A webhook may write the URL in another way than the control repo does. The
	// registered one names the local copy and the build history.
	registered, err := q.Store.RegisteredURL(ctx, request.RepositoryURL)
	if err != nil {
		return false, err
	}
	if registered == "" {
		return false, fmt.Errorf("%s: %w", request.RepositoryURL, build.ErrNotRegistered)
	}
	request.RepositoryURL = registered
	active, err := q.Store.HasActiveBuild(ctx, request.RepositoryURL, request.Commit)
	if err != nil {
		return false, err
	}
	// A release tag that waits for a build asks again every few seconds.
	again := request.Trigger == "tag"
	if active {
		if !again {
			q.record(ctx, request.RepositoryURL, request.Commit, "Not queued again: a build of this commit is already queued, running or blocked.")
		}
		return false, nil
	}
	if err := q.validator.ValidatePipeline(ctx, request.RepositoryURL, request.Commit); err != nil {
		return false, err
	}
	added, err := q.Store.EnqueueBuild(ctx, request, maxQueued)
	if err != nil || !added && again {
		return added, err
	}
	message := "Not queued again: this was queued before."
	if added {
		message = "Build queued by " + request.Trigger + "."
		if request.Promotion != "" {
			message = "Release (" + request.Promotion + ") queued by " + request.Trigger + "."
		}
	}
	q.record(ctx, request.RepositoryURL, request.Commit, message)
	return added, nil
}

func (q pipelineValidatingQueue) RetryBlockedBuild(ctx context.Context, repositoryURL, commit string) (bool, error) {
	retried, err := q.Store.RetryBlockedBuild(ctx, repositoryURL, commit)
	if retried {
		q.record(ctx, repositoryURL, commit, "Blocked build queued again.")
	}
	return retried, err
}

func (q pipelineValidatingQueue) DismissBlockedBuild(ctx context.Context, repositoryURL, commit string) (bool, error) {
	dismissed, err := q.Store.DismissBlockedBuild(ctx, repositoryURL, commit)
	if dismissed {
		q.record(ctx, repositoryURL, commit, "Blocked build dismissed.")
	}
	return dismissed, err
}

func (q pipelineValidatingQueue) CancelBuilds(ctx context.Context) (int, error) {
	cancelled, err := q.Store.CancelBuilds(ctx)
	if cancelled > 0 {
		q.activity.Record(ctx, activity.Event{Component: activity.Queue, Message: fmt.Sprintf("All builds cancelled on request: %d.", cancelled)})
	}
	return cancelled, err
}

func (q pipelineValidatingQueue) record(ctx context.Context, repositoryURL, commit, message string) {
	if q.activity == nil {
		return
	}
	event := activity.Event{Component: activity.Queue, Repository: repositoryURL, Commit: commit, Message: message}
	// Only the job's number is missing when this fails or it has ended already.
	if job, found, err := q.Store.ActiveBuild(ctx, repositoryURL, commit); err == nil && found {
		event.Job = job.ID
	}
	q.activity.Record(ctx, event)
}
