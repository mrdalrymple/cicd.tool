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

// ResolveSigning returns what each certificate ID stands for in ordinary builds
// of a repository. The signers' build contexts are copied to workspace. It holds
// the checkout's lock, so a sync never changes the files halfway.
func (r *Repository) ResolveSigning(_ context.Context, repositoryURL string, ids []string, workspace string) (map[string]signing.Resolved, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return nil, err
	}
	var own signing.RepositorySettings
	registrations, _ := UniqueRegistrations(registry.Repositories)
	for _, registration := range registrations {
		if normalizeRemote(registration.URL) == normalizeRemote(repositoryURL) {
			own = registration.Signing
			break
		}
	}
	resolved := make(map[string]signing.Resolved, len(ids))
	for _, id := range ids {
		if resolved[id], err = registry.Signing.Resolve(own, id, r.path, workspace); err != nil {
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
	prefix, layout, err := registry.Images.resolve()
	return imagename.Location{Prefix: prefix, Layout: layout, RepositoryPath: signerImages}, err
}
