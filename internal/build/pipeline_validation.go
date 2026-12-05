package build

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"cicd/internal/pipeline"
)

type PipelineValidationError struct {
	Err error
}

func (e *PipelineValidationError) Error() string {
	return fmt.Sprintf("invalid repository pipeline: %v", e.Err)
}

func (e *PipelineValidationError) Unwrap() error {
	return e.Err
}

func LoadPipeline(checkout string) (*pipeline.Pipeline, []string, error) {
	path := filepath.Join(checkout, ".cicd", "pipeline.yaml")
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, &PipelineValidationError{
				Err: fmt.Errorf("required file .cicd/pipeline.yaml is missing; add and commit it in the target repository"),
			}
		}
		return nil, nil, fmt.Errorf("open .cicd/pipeline.yaml: %w", err)
	}
	spec, order, loadErr := pipeline.Load(file)
	closeErr := file.Close()
	if loadErr != nil {
		return nil, nil, &PipelineValidationError{Err: fmt.Errorf(".cicd/pipeline.yaml: %w", loadErr)}
	}
	if closeErr != nil {
		return nil, nil, fmt.Errorf("close .cicd/pipeline.yaml: %w", closeErr)
	}

	for name, stage := range spec.Stages {
		dockerfile := filepath.Join(checkout, filepath.FromSlash(stage.Dockerfile))
		if info, err := os.Stat(dockerfile); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, &PipelineValidationError{
					Err: fmt.Errorf("stage %q Dockerfile %q does not exist in this commit", name, stage.Dockerfile),
				}
			}
			return nil, nil, fmt.Errorf("inspect stage %q Dockerfile %q: %w", name, stage.Dockerfile, err)
		} else if info.IsDir() {
			return nil, nil, &PipelineValidationError{
				Err: fmt.Errorf("stage %q Dockerfile %q is a directory, not a file", name, stage.Dockerfile),
			}
		}

		contextDir := filepath.Join(checkout, filepath.FromSlash(stage.Context))
		if info, err := os.Stat(contextDir); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, &PipelineValidationError{
					Err: fmt.Errorf("stage %q container context %q does not exist in this commit", name, stage.Context),
				}
			}
			return nil, nil, fmt.Errorf("inspect stage %q container context %q: %w", name, stage.Context, err)
		} else if !info.IsDir() {
			return nil, nil, &PipelineValidationError{
				Err: fmt.Errorf("stage %q container context %q is not a directory", name, stage.Context),
			}
		}
	}
	return spec, order, nil
}
