package controlrepo

import (
	"context"
	"fmt"
	"path/filepath"

	"app/internal/imageargs"
	"app/internal/imagename"
)

// Images configures the names of built stage images.
type Images struct {
	// Prefix starts every image path and may include a registry host.
	Prefix string `yaml:"prefix,omitempty"`
	// Layout is nested, flat, or single; empty chooses by the prefix.
	Layout string `yaml:"layout,omitempty"`
	// Push turns on pushing built images to the registry the prefix names. It
	// is absent by default, and nothing is pushed without it.
	Push *ImagePush `yaml:"push,omitempty"`
	// BaseRegistries and BuildArgs are build arguments, by name, for the
	// Dockerfiles that declare them. A changed registry address rebuilds
	// nothing; a changed build argument rebuilds the images that declare it.
	BaseRegistries map[string]string `yaml:"base_registries,omitempty"`
	BuildArgs      map[string]string `yaml:"build_args,omitempty"`
	// Proxy is given to every image build, without an ARG in the Dockerfile. A
	// changed proxy rebuilds nothing.
	Proxy imageargs.Proxy `yaml:"proxy,omitempty"`
}

// ImagePush configures pushing images.
type ImagePush struct {
	// Store and Credential name a basic credential in an internal store, used
	// to log in to the registry. Both empty means no login beyond the host's own.
	Store      string `yaml:"store,omitempty"`
	Credential string `yaml:"credential,omitempty"`
}

// ImagePush returns where images are pushed, and false when the control repo
// does not ask for pushing or local mode turns it off.
func (r *Repository) ImagePush(_ context.Context) (imagename.Push, bool, error) {
	if r.options.Local {
		return imagename.Push{}, false, nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return imagename.Push{}, false, err
	}
	if registry.Images.Push == nil {
		return imagename.Push{}, false, nil
	}
	host, err := imagename.RegistryHost(registry.Images.Prefix)
	if err != nil {
		return imagename.Push{}, false, err
	}
	return imagename.Push{Registry: host, Store: registry.Images.Push.Store, Credential: registry.Images.Push.Credential}, true, nil
}

func (i Images) resolve() (string, imagename.Layout, error) {
	prefix := i.Prefix
	if prefix == "" {
		prefix = imagename.DefaultPrefix
	}
	layout, err := imagename.ResolveLayout(prefix, i.Layout)
	return prefix, layout, err
}

// imageNames returns the prefix and layout that images are named with. Local
// mode leaves out the registry host, which would name a server that is not
// used; the layout is still the one the whole prefix gives.
func (r *Repository) imageNames(images Images) (string, imagename.Layout, error) {
	prefix, layout, err := images.resolve()
	if err == nil && r.options.Local {
		prefix = imagename.WithoutHost(prefix)
	}
	return prefix, layout, err
}

func (i Images) arguments() (imageargs.Settings, error) {
	settings, err := imageargs.New(i.BaseRegistries, i.BuildArgs)
	if err != nil {
		return imageargs.Settings{}, err
	}
	return settings.WithProxy(i.Proxy)
}

// ImageArguments returns the build arguments offered to every image.
func (r *Repository) ImageArguments(context.Context) (imageargs.Settings, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return imageargs.Settings{}, err
	}
	images := registry.Images
	if r.options.IgnoreBaseRegistries {
		images.BaseRegistries = nil
	}
	if r.options.IgnoreProxy {
		images.Proxy = imageargs.Proxy{}
	}
	return images.arguments()
}

// ImageLocation returns where a repository's images are named: under the
// prefix, by the registration's image_path or the URL's path. It fails when
// another registered repository would get the same names, because the two
// would then share images.
func (r *Repository) ImageLocation(_ context.Context, repositoryURL string) (imagename.Location, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	var none imagename.Location
	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return none, err
	}
	prefix, layout, err := r.imageNames(registry.Images)
	if err != nil {
		return none, err
	}
	registrations, _ := UniqueRegistrations(registry.Repositories)
	remote := normalizeRemote(repositoryURL)
	own := Registration{URL: repositoryURL}
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == remote {
			own = registration
		}
	}
	location := imagename.Location{Prefix: prefix, Layout: layout}
	if location.RepositoryPath, err = registrationPath(own); err != nil {
		return none, err
	}
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == remote {
			continue
		}
		// An unusable URL elsewhere in the registry cannot share this name.
		otherPath, err := registrationPath(registration)
		if err != nil {
			continue
		}
		other := imagename.Location{Layout: layout, RepositoryPath: otherPath}
		if other.Key() == location.Key() {
			return none, fmt.Errorf("repositories %q and %q would both name their images %q; set image_path for one of them in %s",
				own.URL, registration.URL, location.Key(), RegistryPath)
		}
	}
	return location, nil
}

func registrationPath(registration Registration) (string, error) {
	if registration.ImagePath != "" {
		return registration.ImagePath, nil
	}
	return imagename.RepositoryPath(registration.URL)
}

func validateImageConfig(registry Registry) error {
	_, layout, err := registry.Images.resolve()
	if err != nil {
		return err
	}
	if _, err := registry.Images.arguments(); err != nil {
		return err
	}
	for _, registration := range registry.Repositories {
		if registration.ImagePath == "" {
			continue
		}
		if err := imagename.ValidatePath(registration.ImagePath); err != nil {
			return fmt.Errorf("image_path for %q: %w", registration.URL, err)
		}
		// A chosen name is rejected rather than rewritten.
		if layout != imagename.Nested && imagename.Part(registration.ImagePath) != registration.ImagePath {
			return fmt.Errorf("image_path for %q: the %s layout reserves \"_\" and repeated \"-\"", registration.URL, layout)
		}
	}
	return nil
}
