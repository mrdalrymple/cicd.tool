package cli

import (
	"context"
	"fmt"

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
	if active {
		return false, nil
	}
	if err := q.validator.ValidatePipeline(ctx, request.RepositoryURL, request.Commit); err != nil {
		return false, err
	}
	return q.Store.EnqueueBuild(ctx, request, maxQueued)
}
