package build

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"app/internal/pipeline"
	"app/internal/product"
	"app/internal/version"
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

// committed is where the files of a checked-out commit are, as errors say it.
const committed = "in this commit"

// LoadPipeline reads the pipeline of a checked-out commit and checks it against
// the commit's files.
func LoadPipeline(checkout string) (*pipeline.Pipeline, []string, error) {
	path := filepath.Join(checkout, product.RepoDir, "pipeline.yaml")
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, &PipelineValidationError{
				Err: fmt.Errorf("required file " + product.PipelineFile + " is missing; add and commit it in the target repository"),
			}
		}
		return nil, nil, fmt.Errorf("open "+product.PipelineFile+": %w", err)
	}
	defer file.Close()
	return loadPipeline(file, product.PipelineFile, checkout, committed)
}

// loadPipeline reads a pipeline, whose file errors call name, and checks it
// against the files in a checkout. where says in errors what those are.
func loadPipeline(file io.Reader, name, checkout, where string) (*pipeline.Pipeline, []string, error) {
	spec, order, err := pipeline.Load(file)
	if err != nil {
		return nil, nil, &PipelineValidationError{Err: fmt.Errorf("%s: %w", name, err)}
	}

	for name, stage := range spec.Stages {
		if stage.Sign != nil {
			continue
		}
		dockerfile := filepath.Join(checkout, filepath.FromSlash(stage.Dockerfile))
		if info, err := os.Stat(dockerfile); err != nil {
			if errors.Is(err, os.ErrNotExist) {
				return nil, nil, &PipelineValidationError{
					Err: fmt.Errorf("stage %q Dockerfile %q does not exist %s", name, stage.Dockerfile, where),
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
					Err: fmt.Errorf("stage %q container context %q does not exist %s", name, stage.Context, where),
				}
			}
			return nil, nil, fmt.Errorf("inspect stage %q container context %q: %w", name, stage.Context, err)
		} else if !info.IsDir() {
			return nil, nil, &PipelineValidationError{
				Err: fmt.Errorf("stage %q container context %q is not a directory", name, stage.Context),
			}
		}
	}
	if _, err := checkVersioning(checkout, spec, where); err != nil {
		return nil, nil, err
	}
	return spec, order, nil
}

// buildVersionExpressions are the step expressions that need a version file.
var buildVersionExpressions = []string{"${{ build.version }}", "${{ build.version_full }}"}

// versionFile finds the commit's version file: the one versioning.file names,
// which must exist, or else the default one, if it exists. found is false when
// neither applies, and the build then has no version.
func versionFile(checkout string, spec *pipeline.Pipeline, where string) (path string, found bool, err error) {
	path, explicit := spec.VersionFile, spec.VersionFile != ""
	if !explicit {
		path = version.DefaultFile
	}
	info, statErr := os.Stat(filepath.Join(checkout, filepath.FromSlash(path)))
	switch {
	case errors.Is(statErr, os.ErrNotExist) && explicit:
		return path, false, &PipelineValidationError{Err: fmt.Errorf("versioning.file %q does not exist %s", path, where)}
	case errors.Is(statErr, os.ErrNotExist):
		return path, false, nil
	case statErr != nil:
		return path, false, fmt.Errorf("inspect version file %q: %w", path, statErr)
	case info.IsDir():
		return path, false, &PipelineValidationError{Err: fmt.Errorf("version file %q is a directory, not a file", path)}
	}
	return path, true, nil
}

// checkVersioning rejects a version file that does not parse, a step that uses
// the build version when there is none, and a package that sets its own version
// beside a version file, where two sources of the version would drift apart.
func checkVersioning(checkout string, spec *pipeline.Pipeline, where string) (found bool, err error) {
	path, found, err := versionFile(checkout, spec, where)
	if err != nil {
		return false, err
	}
	if !found {
		for _, name := range sortedKeys(spec.Stages) {
			for _, step := range spec.Stages[name].Steps {
				for _, expression := range buildVersionExpressions {
					if strings.Contains(step, expression) {
						return false, &PipelineValidationError{Err: fmt.Errorf(
							"stage %q uses %s, but there is no version file %s; add %s holding a version such as 1.0.0, or name another file under versioning.file",
							name, expression, where, version.DefaultFile)}
					}
				}
			}
		}
		return false, nil
	}
	content, err := os.ReadFile(filepath.Join(checkout, filepath.FromSlash(path)))
	if err != nil {
		return false, fmt.Errorf("read version file %q: %w", path, err)
	}
	if _, err := version.Parse(content); err != nil {
		return false, &PipelineValidationError{Err: fmt.Errorf("version file %q: %w", path, err)}
	}
	for _, name := range sortedKeys(spec.Packages) {
		if spec.Packages[name].Version != "" {
			return false, &PipelineValidationError{Err: fmt.Errorf(
				"package %q sets version, but the version comes from %s; remove version from the package", name, path)}
		}
	}
	return true, nil
}
