package controlrepo

import (
	"context"
	"path/filepath"

	"app/internal/imagename"
	"app/internal/signing"
)

// signerImages is the image path that signer images have in place of a
// repository's. No build of a repository looks one up or moves it.
const signerImages = "signers"

// Promotions returns the promotions the control repo defines, by name.
func (r *Repository) Promotions() (map[string]signing.Promotion, error) {
	registry, _, err := r.cachedRegistry()
	return registry.Signing.Promotions, err
}

// ReleaseTags returns the tag pattern of each promotion that a tag of the
// repository starts.
func (r *Repository) ReleaseTags(repositoryURL string) (map[string]signing.TagPattern, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return nil, err
	}
	return registry.Signing.ReleaseTags(registry.signingOf(repositoryURL)), nil
}

// signingOf returns the signing section of a repository's registration.
func (r Registry) signingOf(repositoryURL string) signing.RepositorySettings {
	if r.signingByRemote != nil {
		return r.signingByRemote[normalizeRemote(repositoryURL)]
	}
	registrations, _ := UniqueRegistrations(r.Repositories)
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == normalizeRemote(repositoryURL) {
			return registration.Signing
		}
	}
	return signing.RepositorySettings{}
}

// indexSigning makes signingOf a lookup, because release tags ask about every
// repository every few seconds.
func (r *Registry) indexSigning() {
	registrations, _ := UniqueRegistrations(r.Repositories)
	r.signingByRemote = make(map[string]signing.RepositorySettings, len(registrations))
	for _, registration := range registrations {
		r.signingByRemote[normalizeRemote(registration.URL)] = registration.Signing
	}
}

// ResolveSigning returns what each certificate ID stands for in builds of a
// repository that sign with a profile; empty is that of ordinary builds.
// The signers' build contexts are copied to workspace. It holds the checkout's
// lock, so a sync never changes the files halfway.
func (r *Repository) ResolveSigning(_ context.Context, repositoryURL string, ids []string, profile, workspace string) (map[string]signing.Resolved, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return nil, err
	}
	own := registry.signingOf(repositoryURL)
	args, err := registry.Images.arguments()
	if err != nil {
		return nil, err
	}
	resolved := make(map[string]signing.Resolved, len(ids))
	for _, id := range ids {
		if resolved[id], err = registry.Signing.Resolve(own, id, profile, r.path, workspace, args); err != nil {
			return nil, err
		}
	}
	return resolved, nil
}

// SignerImageLocation returns where signer images are named. Repositories share
// them, because a signer belongs to the control repo.
func (r *Repository) SignerImageLocation(context.Context) (imagename.Location, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return imagename.Location{}, err
	}
	prefix, layout, err := r.imageNames(registry.Images)
	return imagename.Location{Prefix: prefix, Layout: layout, RepositoryPath: signerImages}, err
}
