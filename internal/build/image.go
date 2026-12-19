package build

import (
	"context"
	"fmt"
	"net/url"
	"path"
	"strings"

	"app/internal/imagename"
	"app/internal/pipeline"
)

// Labels recorded on built images, so that inspecting one shows its origin.
const (
	ImageHashLabel       = "pipeline.dockerfile-hash"
	ImageDockerfileLabel = "pipeline.dockerfile-path"
	imageSourceLabel     = "org.opencontainers.image.source"
	imageRevisionLabel   = "org.opencontainers.image.revision"
)

// ensureImage returns the stage's image, building it only when the engine does
// not have it. Images are reused within a repository, not across repositories.
// The detail describes what happened, for the stage record.
func (s *Service) ensureImage(ctx context.Context, docker ImageBuilder, repo Repository, commit string, stage pipeline.Stage, contextDir, dockerfile string, stageRun *StageRun) (string, string, error) {
	if s.Images == nil {
		return "", "", fmt.Errorf("cannot name the container image: the control repo is not configured")
	}
	hash, err := hashImageInput(dockerfile, stage.Platform)
	if err != nil {
		return "", "", fmt.Errorf("hash Dockerfile: %w", err)
	}
	location, err := s.Images.ImageLocation(ctx, repo.URL)
	if err != nil {
		return "", "", fmt.Errorf("name container image: %w", err)
	}
	name := stage.Name
	if name == "" {
		name = imagename.DockerfileName(stage.Dockerfile)
	}
	if stage.Name != "" && location.Layout != imagename.Nested && imagename.Part(stage.Name) != stage.Name {
		return "", "", fmt.Errorf("container.name %q: the %s image layout reserves \"_\" and repeated \"-\"", stage.Name, location.Layout)
	}
	image, err := location.Reference(name, stage.Platform, hash)
	if err != nil {
		return "", "", fmt.Errorf("name container image: %w", err)
	}
	exists, err := docker.ImageExists(ctx, image)
	if err != nil {
		return "", "Could not check image " + image + ".", fmt.Errorf("check for existing container image: %w", err)
	}
	detail := "Image already exists; reusing " + image + "."
	if !exists {
		output, err := docker.Build(ctx, contextDir, dockerfile, image, map[string]string{
			ImageHashLabel:       hash,
			ImageDockerfileLabel: path.Clean(stage.Dockerfile),
			imageSourceLabel:     sourceURL(repo.URL),
			imageRevisionLabel:   commit,
		})
		stageRun.appendLog("container_setup", output)
		if err != nil {
			return "", "Image not found; building " + image + ".", fmt.Errorf("build container image: %w", err)
		}
		detail = "Image not found; built " + image + "."
	}
	if isDefaultBranchHead(repo, commit) {
		latest, err := location.Latest(name, stage.Platform)
		if err != nil {
			return "", detail, fmt.Errorf("name container image: %w", err)
		}
		if err := docker.Tag(ctx, image, latest); err != nil {
			return "", detail, fmt.Errorf("tag container image %s: %w", latest, err)
		}
		detail += " Tagged " + latest + "."
	}
	return image, detail, nil
}

func isDefaultBranchHead(repo Repository, commit string) bool {
	for _, branch := range repo.Branches {
		if branch.Name == repo.DefaultBranch {
			return strings.EqualFold(branch.Head, commit)
		}
	}
	return false
}

// sourceURL removes any user information from a repository URL.
func sourceURL(repositoryURL string) string {
	parsed, err := url.Parse(repositoryURL)
	if err != nil || parsed.User == nil {
		return repositoryURL
	}
	parsed.User = nil
	return parsed.String()
}
