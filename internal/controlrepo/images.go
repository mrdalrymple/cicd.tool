package controlrepo

import (
	"context"
	"fmt"
	"path/filepath"

	"cicd/internal/imagename"
)

// Images configures the names of built stage images.
type Images struct {
	// Prefix starts every image path and may include a registry host.
	Prefix string `yaml:"prefix,omitempty"`
}

// ImagePath returns the path a repository's images are named under: the
// prefix followed by the registration's image_path or the URL's path. It
// fails when another registered repository has the same path, because the two
// would then share images.
func (r *Repository) ImagePath(_ context.Context, repositoryURL string) (string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return "", err
	}
	prefix := registry.Images.Prefix
	if prefix == "" {
		prefix = imagename.DefaultPrefix
	}
	registrations, _ := UniqueRegistrations(registry.Repositories)
	remote := normalizeRemote(repositoryURL)
	own := Registration{URL: repositoryURL}
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == remote {
			own = registration
		}
	}
	ownPath, err := registrationPath(own)
	if err != nil {
		return "", err
	}
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == remote {
			continue
		}
		// An unusable URL elsewhere in the registry cannot share this path.
		if other, err := registrationPath(registration); err == nil && other == ownPath {
			return "", fmt.Errorf("repositories %q and %q would both name images %q; set image_path for one of them in %s",
				own.URL, registration.URL, prefix+"/"+ownPath, RegistryPath)
		}
	}
	return prefix + "/" + ownPath, nil
}

func registrationPath(registration Registration) (string, error) {
	if registration.ImagePath != "" {
		return registration.ImagePath, nil
	}
	return imagename.RepositoryPath(registration.URL)
}

func validateImageConfig(registry Registry) error {
	if prefix := registry.Images.Prefix; prefix != "" {
		if err := imagename.ValidatePrefix(prefix); err != nil {
			return fmt.Errorf("images.prefix: %w", err)
		}
	}
	for _, registration := range registry.Repositories {
		if registration.ImagePath == "" {
			continue
		}
		if err := imagename.ValidatePath(registration.ImagePath); err != nil {
			return fmt.Errorf("image_path for %q: %w", registration.URL, err)
		}
	}
	return nil
}
