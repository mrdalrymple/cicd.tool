package cli

import (
	"context"
	"fmt"

	"cicd/internal/build"
	"cicd/internal/localdata"
)

type pipelineValidator interface {
	ValidatePipeline(context.Context, string, string) error
}

type pipelineValidatingQueue struct {
	*localdata.Store
	validator pipelineValidator
}

func (q pipelineValidatingQueue) EnqueueBuild(ctx context.Context, request build.TriggerRequest, maxQueued int) (bool, error) {
	if q.Store == nil || q.validator == nil {
		return false, fmt.Errorf("pipeline-validating build queue is not configured")
	}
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
