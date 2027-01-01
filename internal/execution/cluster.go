package execution

import (
	"context"
	"errors"
	"fmt"
	"io"

	"app/internal/build"
)

// Cluster runs each stage in a Kubernetes pod and builds the stage images with a
// local Docker engine. That is the split between the agent (the pods) and the
// agent builder (Docker): a cluster cannot build images, and Windows containers
// cannot be built inside one. The cluster pulls what Docker builds from the
// registry that the control repo's images.push names.
type Cluster struct {
	Images dockerPlatforms
	Pods   *Kubernetes
}

// dockerPlatforms is the local Docker engine, per target platform.
type dockerPlatforms interface {
	ForPlatform(platform string) build.Docker
}

var (
	_ build.Docker         = (*Cluster)(nil)
	_ build.PlatformDocker = (*Cluster)(nil)
)

type clusterPlatform struct {
	build.ImageBuilder
	build.StageRunner
	docker build.Docker
}

func (c *Cluster) ForPlatform(platform string) build.Docker {
	docker := c.Images.ForPlatform(platform)
	return clusterPlatform{ImageBuilder: docker, StageRunner: c.Pods.ForPlatform(platform), docker: docker}
}

var (
	_ build.WorkspacePlacer = clusterPlatform{}
	_ build.StageLocator    = clusterPlatform{}
)

// WithWorkspace returns this platform with stages' files at another directory of
// their pod. Images are still built as before.
func (p clusterPlatform) WithWorkspace(directory string) (build.Docker, error) {
	pods, ok := p.StageRunner.(kubernetesPlatform)
	if !ok {
		return nil, errors.New("this execution backend cannot place a signer's files")
	}
	placed, err := pods.withWorkspace(directory)
	if err != nil {
		return nil, err
	}
	p.StageRunner = placed
	return p, nil
}

// CheckBuildReadiness checks the Docker engine that builds the images before the
// cluster. The build service calls it before looking for an image, and for Docker
// it is what starts a stopped engine and keeps a WSL distro running, so skipping
// it would leave the image check talking to an engine nobody started.
func (p clusterPlatform) CheckBuildReadiness(ctx context.Context) error {
	if err := p.docker.CheckBuildReadiness(ctx); err != nil {
		return fmt.Errorf("the local Docker engine that builds stage images is not ready: %w", err)
	}
	return p.StageRunner.CheckBuildReadiness(ctx)
}

func (c *Cluster) CheckBuildReadiness(ctx context.Context) error {
	return c.ForPlatform("").CheckBuildReadiness(ctx)
}

func (c *Cluster) ImageExists(ctx context.Context, image string) (bool, error) {
	return c.ForPlatform("").ImageExists(ctx, image)
}

func (c *Cluster) Build(ctx context.Context, contextDir, dockerfile, image string, labels, args map[string]string, live io.Writer) (string, error) {
	return c.ForPlatform("").Build(ctx, contextDir, dockerfile, image, labels, args, live)
}

func (c *Cluster) Tag(ctx context.Context, image, reference string) error {
	return c.ForPlatform("").Tag(ctx, image, reference)
}

// ExecEnv runs a command in a pod with environment variables set, when the pod
// runner can; it is how a stage in a cluster receives its credentials.
func (p clusterPlatform) ExecEnv(ctx context.Context, pod, command string, env map[string]string, live io.Writer) (string, error) {
	runner, ok := p.StageRunner.(build.EnvExecer)
	if !ok {
		return "", fmt.Errorf("this execution backend cannot give a stage its credentials yet")
	}
	return runner.ExecEnv(ctx, pod, command, env, live)
}

// The build.StageContinuer methods pass on to the pod runner. They are written
// out because embedding build.StageRunner does not carry them over.
var _ build.StageContinuer = clusterPlatform{}

// Locate says where the stage runs, not where its image is built.
func (p clusterPlatform) Locate(ctx context.Context, pod string) (build.StageHost, error) {
	if locator, ok := p.StageRunner.(build.StageLocator); ok {
		return locator.Locate(ctx, pod)
	}
	return build.StageHost{}, nil
}

var errNotContinued = errors.New("this execution backend cannot continue stages")

func (p clusterPlatform) continuer() (build.StageContinuer, error) {
	if runner, ok := p.StageRunner.(build.StageContinuer); ok {
		return runner, nil
	}
	return nil, errNotContinued
}

func (p clusterPlatform) Continues() bool {
	runner, err := p.continuer()
	return err == nil && runner.Continues()
}

func (p clusterPlatform) Handle(pod string) (string, error) {
	runner, err := p.continuer()
	if err != nil {
		return "", err
	}
	return runner.Handle(pod)
}

func (p clusterPlatform) Launch(ctx context.Context, pod, script string, env map[string]string) error {
	runner, err := p.continuer()
	if err != nil {
		return err
	}
	return runner.Launch(ctx, pod, script, env)
}

func (p clusterPlatform) Follow(ctx context.Context, pod string, live io.Writer) (string, error) {
	runner, err := p.continuer()
	if err != nil {
		return "", err
	}
	return runner.Follow(ctx, pod, live)
}

func (p clusterPlatform) PickUp(ctx context.Context, handle, source string) (string, map[string]string, error) {
	runner, err := p.continuer()
	if err != nil {
		return "", nil, err
	}
	return runner.PickUp(ctx, handle, source)
}

func (p clusterPlatform) Discard(ctx context.Context, handle string) error {
	runner, err := p.continuer()
	if err != nil {
		return err
	}
	return runner.Discard(ctx, handle)
}

func (c *Cluster) ExecEnv(ctx context.Context, pod, command string, env map[string]string, live io.Writer) (string, error) {
	return c.ForPlatform("").(build.EnvExecer).ExecEnv(ctx, pod, command, env, live)
}

func (c *Cluster) Push(ctx context.Context, image string, login *build.RegistryLogin) (string, error) {
	return c.ForPlatform("").Push(ctx, image, login)
}

func (c *Cluster) Start(ctx context.Context, image, source, inbox string) (string, error) {
	return c.ForPlatform("").Start(ctx, image, source, inbox)
}

func (c *Cluster) Exec(ctx context.Context, pod, command string, live io.Writer) (string, error) {
	return c.ForPlatform("").Exec(ctx, pod, command, live)
}

func (c *Cluster) ReleaseWorkspace(ctx context.Context, pod string) error {
	return c.ForPlatform("").ReleaseWorkspace(ctx, pod)
}

func (c *Cluster) CollectOutbox(ctx context.Context, pod string, patterns []string) (string, error) {
	return c.ForPlatform("").CollectOutbox(ctx, pod, patterns)
}

func (c *Cluster) Remove(ctx context.Context, pod string) error {
	return c.ForPlatform("").Remove(ctx, pod)
}
