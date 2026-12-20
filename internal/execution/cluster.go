package execution

import (
	"context"
	"fmt"

	"app/internal/build"
)

// Cluster runs each stage in a Kubernetes pod and builds the stage images with a
// local Docker engine. That is the split between the agent (the pods) and the
// agent builder (Docker): a cluster cannot build images, and Windows containers
// cannot be built inside one. The cluster must be able to pull what Docker
// builds, which needs a registry; pushing is not implemented yet.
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

func (c *Cluster) Build(ctx context.Context, contextDir, dockerfile, image string, labels map[string]string) (string, error) {
	return c.ForPlatform("").Build(ctx, contextDir, dockerfile, image, labels)
}

func (c *Cluster) Tag(ctx context.Context, image, reference string) error {
	return c.ForPlatform("").Tag(ctx, image, reference)
}

// ExecEnv runs a command in a pod with environment variables set, when the pod
// runner can; it is how a stage in a cluster receives its credentials.
func (p clusterPlatform) ExecEnv(ctx context.Context, pod, command string, env map[string]string) (string, error) {
	runner, ok := p.StageRunner.(build.EnvExecer)
	if !ok {
		return "", fmt.Errorf("this execution backend cannot give a stage its credentials yet")
	}
	return runner.ExecEnv(ctx, pod, command, env)
}

func (c *Cluster) ExecEnv(ctx context.Context, pod, command string, env map[string]string) (string, error) {
	return c.ForPlatform("").(build.EnvExecer).ExecEnv(ctx, pod, command, env)
}

func (c *Cluster) Push(ctx context.Context, image string, login *build.RegistryLogin) (string, error) {
	return c.ForPlatform("").Push(ctx, image, login)
}

func (c *Cluster) Start(ctx context.Context, image, source, inbox string) (string, error) {
	return c.ForPlatform("").Start(ctx, image, source, inbox)
}

func (c *Cluster) Exec(ctx context.Context, pod, command string) (string, error) {
	return c.ForPlatform("").Exec(ctx, pod, command)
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
