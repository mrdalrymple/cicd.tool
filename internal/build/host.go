package build

import (
	"context"
	"errors"
	"fmt"
	"time"
)

// StageHost says on what infrastructure a stage ran, for whoever has to find
// out why it went wrong there. Parts that do not apply are empty. It is always
// recorded; the show_infrastructure setting only says whether pages show it.
type StageHost struct {
	// Machine is the host name of the machine: of the Docker engine, or of the
	// node a pod was scheduled on.
	Machine string `json:"machine,omitempty"`
	// DockerContext and Container are set for a stage in a Docker engine.
	DockerContext string `json:"docker_context,omitempty"`
	Container     string `json:"container,omitempty"`
	// Cluster, Namespace and Pod are set for a stage in Kubernetes.
	Cluster   string `json:"cluster,omitempty"`
	Namespace string `json:"namespace,omitempty"`
	Pod       string `json:"pod,omitempty"`
}

// StageLocator is implemented by a stage runner that knows where its stages run.
type StageLocator interface {
	// Locate says where a started container is, or for an empty ID what is known
	// before there is one. What it could find out counts also when it fails.
	Locate(ctx context.Context, id string) (StageHost, error)
}

// StartError is a container or pod that did not start, and where that was.
// Afterwards it is gone, so nothing can be asked about it any more.
type StartError struct {
	Host StageHost
	Err  error
}

func (e *StartError) Error() string { return e.Err.Error() }
func (e *StartError) Unwrap() error { return e.Err }

// locateTimeout bounds how long a stage waits for what is only information.
const locateTimeout = 10 * time.Second

// locate records where a stage runs, or as much as is known.
func (s *Service) locate(ctx context.Context, runner StageRunner, id string, stage *StageRun) error {
	locator, ok := runner.(StageLocator)
	if !ok {
		return nil
	}
	bounded, cancel := context.WithTimeout(ctx, locateTimeout)
	defer cancel()
	host, err := locator.Locate(bounded, id)
	if host != (StageHost{}) {
		stage.Host = &host
	}
	return err
}

// locateBeforeStart records what is known about where a stage is going to run,
// so that it is there while an image is built and when that fails. It saves the
// stage, which would remove live output, so it comes before there is any.
func (s *Service) locateBeforeStart(ctx context.Context, runner StageRunner, stage *StageRun) error {
	// What is not known yet is asked again once the stage has started.
	_ = s.locate(ctx, runner, "", stage)
	if stage.Host == nil {
		return nil
	}
	if err := s.Store.SaveStage(ctx, *stage); err != nil {
		return fmt.Errorf("record where stage %q runs: %w", stage.Name, err)
	}
	return nil
}

// startStage starts a stage's container and records where it runs, or where it
// failed to start.
func (s *Service) startStage(ctx context.Context, runner StageRunner, stage *StageRun, image, source, inbox string) (string, error) {
	id, err := runner.Start(ctx, image, source, inbox)
	var failed *StartError
	switch {
	case errors.As(err, &failed):
		stage.Host = &failed.Host
	case err == nil && id != "":
		// Not knowing is no reason to fail a build, so its log says it instead.
		if problem := s.locate(ctx, runner, id, stage); problem != nil && ctx.Err() == nil {
			stage.appendLog("container_setup", fmt.Sprintf("Where this stage runs is not fully known: %v\n", problem))
		}
	}
	return id, err
}
