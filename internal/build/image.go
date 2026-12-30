package build

import (
	"context"
	"fmt"
	"net/url"
	"os"
	"path"
	"strings"

	"app/internal/imageargs"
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
	args, err := s.imageArguments(ctx, dockerfile)
	if err != nil {
		return "", "", err
	}
	hash = args.Identity(hash)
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
	// Recorded before the check, so cleanup leaves the image alone from here on.
	if err := s.recordImageUse(ctx, image, stage.Platform); err != nil {
		return "", "", err
	}
	exists, err := docker.ImageExists(ctx, image)
	if err != nil {
		return "", "Could not check image " + image + ".", fmt.Errorf("check for existing container image: %w", err)
	}
	detail := "Image already exists; reusing " + image + "."
	if !exists {
		stageRun.appendLog("container_setup", args.String())
		output, err := docker.Build(ctx, contextDir, dockerfile, image, map[string]string{
			ImageHashLabel:       hash,
			ImageDockerfileLabel: path.Clean(stage.Dockerfile),
			imageSourceLabel:     sourceURL(repo.URL),
			imageRevisionLabel:   commit,
		}, args.All())
		stageRun.appendLog("container_setup", output)
		if err != nil {
			return "", "Image not found; building " + image + ".", fmt.Errorf("build container image: %w", err)
		}
		detail = "Image not found; built " + image + "."
	}
	references := []string{image}
	if isDefaultBranchHead(repo, commit) {
		latest, err := location.Latest(name, stage.Platform)
		if err != nil {
			return "", detail, fmt.Errorf("name container image: %w", err)
		}
		if err := s.recordImageUse(ctx, latest, stage.Platform); err != nil {
			return "", detail, err
		}
		if err := docker.Tag(ctx, image, latest); err != nil {
			return "", detail, fmt.Errorf("tag container image %s: %w", latest, err)
		}
		detail += " Tagged " + latest + "."
		references = append(references, latest)
	}
	pushed, err := s.pushImages(ctx, docker, references, stageRun)
	detail += pushed
	if err != nil {
		return "", detail, err
	}
	return image, detail, nil
}

// imageArguments returns the build arguments the control repo gives to a
// Dockerfile, which are those it declares.
func (s *Service) imageArguments(ctx context.Context, dockerfile string) (imageargs.Settings, error) {
	arguments, ok := s.Images.(ImageArguments)
	if !ok {
		return imageargs.Settings{}, nil
	}
	settings, err := arguments.ImageArguments(ctx)
	if err != nil {
		return imageargs.Settings{}, fmt.Errorf("read image build arguments: %w", err)
	}
	content, err := os.ReadFile(dockerfile)
	if err != nil {
		return imageargs.Settings{}, fmt.Errorf("read Dockerfile: %w", err)
	}
	return settings.For(content), nil
}

func (s *Service) recordImageUse(ctx context.Context, reference, platform string) error {
	if s.ImageUses == nil {
		return nil
	}
	return s.ImageUses.RecordImageUse(ctx, reference, platform, s.now())
}

// pushImages sends the references to the registry the control repo names, and
// does nothing when it names none: pushing is opt-in and has no default
// destination. A reused image is pushed again, which a registry that already
// has its layers answers cheaply, so a registry that lost it or was added
// later gets it too. The returned text describes what was pushed.
func (s *Service) pushImages(ctx context.Context, docker ImageBuilder, references []string, stageRun *StageRun) (string, error) {
	publishing, ok := s.Images.(ImagePublishing)
	if !ok {
		return "", nil
	}
	push, enabled, err := publishing.ImagePush(ctx)
	if err != nil {
		return "", fmt.Errorf("read image push settings: %w", err)
	}
	if !enabled {
		return "", nil
	}
	var login *RegistryLogin
	if push.Credential != "" {
		if s.Registry == nil {
			return "", fmt.Errorf("images.push names credential %s/%s, but this service cannot resolve credentials", push.Store, push.Credential)
		}
		username, password, err := s.Registry.RegistryLogin(ctx, push.Store, push.Credential)
		if err != nil {
			return "", fmt.Errorf("log in to %s: %w", push.Registry, err)
		}
		login = &RegistryLogin{Server: push.Registry, Username: username, Password: password}
	}
	secrets := map[string]string{}
	if login != nil {
		secrets["password"] = login.Password
	}
	var detail string
	for _, reference := range references {
		output, err := docker.Push(ctx, reference, login)
		stageRun.appendLog("container_setup", maskValues(output, secrets))
		if err != nil {
			return detail, maskedError{message: fmt.Sprintf("push container image %s: %s", reference, maskValues(err.Error(), secrets)), err: err}
		}
		detail += " Pushed " + reference + "."
	}
	return detail, nil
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
