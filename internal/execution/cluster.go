package execution

import (
	"context"

	"app/internal/build"
)

// Cluster runs each stage in a Kubernetes pod and builds the stage images with a
// local Docker engine. That is the split between the agent (the pods) and the
// agent builder (Docker): a cluster cannot build images, and Windows containers
// cannot be built inside one. The cluster must be able to pull what Docker
// builds, which needs a registry; pushing is not implemented yet.
type Cluster struct {
	Images *DockerCLI
	Pods   *Kubernetes
}

var (
	_ build.Docker         = (*Cluster)(nil)
	_ build.PlatformDocker = (*Cluster)(nil)
)

type clusterPlatform struct {
	build.ImageBuilder
	build.StageRunner
}

func (c *Cluster) ForPlatform(platform string) build.Docker {
	return clusterPlatform{ImageBuilder: c.Images.ForPlatform(platform), StageRunner: c.Pods.ForPlatform(platform)}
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

func (c *Cluster) Start(ctx context.Context, image, source, inbox string) (string, error) {
	return c.ForPlatform("").Start(ctx, image, source, inbox)
}

func (c *Cluster) Exec(ctx context.Context, pod, command string) (string, error) {
	return c.ForPlatform("").Exec(ctx, pod, command)
}

func (c *Cluster) ReleaseWorkspace(ctx context.Context, pod string) error {
	return c.ForPlatform("").ReleaseWorkspace(ctx, pod)
}

func (c *Cluster) Remove(ctx context.Context, pod string) error {
	return c.ForPlatform("").Remove(ctx, pod)
}
