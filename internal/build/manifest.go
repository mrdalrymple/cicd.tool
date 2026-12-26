package build

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"

	"app/internal/packagestore"
)

// ManifestVersion identifies the manifest layout. It is part of every
// fingerprint, so a layout change never makes an old and a new identity collide.
const ManifestVersion = 2

// Manifest is the immutable set of inputs that decide what a build does and
// produces. Two builds with equal manifests are the same build.
//
// It holds only non-secret values. Credential values and the names of the
// credentials a stage declares are not inputs. The control repository's
// revision is not an input either: control-repo changes never alter what a
// target pipeline does, so they stay out of the identity.
type Manifest struct {
	Version    int    `json:"version"`
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	// BuildVersion is the numeric version given to the build's steps, or ""
	// when the commit has no version file. It follows from the commit, so it
	// never makes one commit two builds; it is here because it is an input
	// the steps see.
	BuildVersion string               `json:"build_version,omitempty"`
	Packages     []ManifestDependency `json:"packages,omitempty"`
	// Rebuild is set only on a build someone asked for again although the
	// same inputs had built: it holds that run's own ID, so every rebuild is
	// a distinct build that deduplication never skips. Without it the field
	// is left out, so ordinary fingerprints are unchanged.
	Rebuild string `json:"rebuild,omitempty"`
}

// ManifestDependency is one package placed in a build's inbox, as resolved.
// The selector that asked for it is deliberately absent: the content digest is
// what the build consumed, and a moving label resolving to the same digest
// leaves the build unchanged.
type ManifestDependency struct {
	Alias   string `json:"alias"`
	Package string `json:"package"`
	Digest  string `json:"digest"`
}

// NewManifest assembles the manifest of a run from its resolved inputs.
func NewManifest(repository, commit, buildVersion string, dependencies map[string]packagestore.Entry) Manifest {
	manifest := Manifest{Version: ManifestVersion, Repository: repository, Commit: commit, BuildVersion: buildVersion}
	for _, alias := range sortedKeys(dependencies) {
		entry := dependencies[alias]
		manifest.Packages = append(manifest.Packages, ManifestDependency{Alias: alias, Package: entry.Package, Digest: entry.Digest})
	}
	return manifest
}

// Fingerprint is the SHA-256 of the manifest's canonical JSON form, as
// "sha256:<hex>". Equal manifests always give equal fingerprints.
func (m Manifest) Fingerprint() (string, error) {
	// Sorting here keeps the fingerprint independent of how the caller built
	// the list; struct field order fixes the rest of the encoding.
	packages := append([]ManifestDependency(nil), m.Packages...)
	sort.Slice(packages, func(i, j int) bool { return packages[i].Alias < packages[j].Alias })
	m.Packages = packages
	encoded, err := json.Marshal(m)
	if err != nil {
		return "", fmt.Errorf("encode build manifest: %w", err)
	}
	sum := sha256.Sum256(encoded)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}
