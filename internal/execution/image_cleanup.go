package execution

import (
	"context"
	"fmt"
)

// EngineRunning returns nil when a local engine for the platform answers, and
// otherwise says why not. Unlike CheckBuildReadiness it never starts one.
func (d *DockerCLI) EngineRunning(ctx context.Context, platform string) error {
	targetOS, err := dockerPlatformOS(platform)
	if err != nil {
		return err
	}
	engine, err := d.contextForPlatform(ctx, targetOS)
	if err != nil {
		return err
	}
	probe, cancel := context.WithTimeout(ctx, dockerContextTimeout)
	defer cancel()
	serverOS, err := d.serverOS(probe, engine)
	if err != nil {
		return err
	}
	if serverOS != targetOS {
		return fmt.Errorf("Docker context %q serves %s containers, not %s", engine.name, serverOS, targetOS)
	}
	return nil
}

// RemoveImage removes one image reference from the platform's engine, and
// reports false when the engine does not have it. It never forces: Docker
// refuses to remove an image that a container uses.
func (d *DockerCLI) RemoveImage(ctx context.Context, platform, reference string) (bool, error) {
	docker := dockerPlatform{cli: d, platform: platform}
	exists, err := docker.ImageExists(ctx, reference)
	if err != nil || !exists {
		return false, err
	}
	if _, err := d.runForPlatform(ctx, platform, "image", "rm", reference); err != nil {
		return false, fmt.Errorf("remove stage image %s: %w", reference, err)
	}
	return true, nil
}
