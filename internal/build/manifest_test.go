package build

import (
	"strings"
	"testing"

	"app/internal/packagestore"
)

func fingerprintOf(t *testing.T, manifest Manifest) string {
	t.Helper()
	fingerprint, err := manifest.Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint
}

func entry(pkg, digest, commit, runID string) packagestore.Entry {
	return packagestore.Entry{Manifest: packagestore.Manifest{Package: pkg, Digest: digest, Commit: commit, RunID: runID}}
}

func inboxOf(alias, pkg, digest string) map[string]packagestore.Entry {
	return map[string]packagestore.Entry{alias: entry(pkg, digest, "", "")}
}

func TestFingerprintFollowsEveryInput(t *testing.T) {
	commit := strings.Repeat("a", 40)
	inbox := inboxOf("lib", "acme/lib", "sha256:1")
	base := fingerprintOf(t, NewManifest("git:1", commit, "", inbox))

	if got := fingerprintOf(t, NewManifest("git:1", commit, "", inbox)); got != base {
		t.Fatalf("same inputs gave %s and %s", base, got)
	}
	changed := map[string]Manifest{
		"commit":     NewManifest("git:1", strings.Repeat("b", 40), "", inbox),
		"repository": NewManifest("git:2", commit, "", inbox),
		"digest":     NewManifest("git:1", commit, "", inboxOf("lib", "acme/lib", "sha256:2")),
		"alias":      NewManifest("git:1", commit, "", inboxOf("other", "acme/lib", "sha256:1")),
		"package":    NewManifest("git:1", commit, "", inboxOf("lib", "acme/other", "sha256:1")),
		"no inbox":   NewManifest("git:1", commit, "", nil),
		"version":    NewManifest("git:1", commit, "1.4.12.7", inbox),
	}
	for name, manifest := range changed {
		if got := fingerprintOf(t, manifest); got == base {
			t.Errorf("changing the %s left the fingerprint unchanged", name)
		}
	}
}

func TestFingerprintIgnoresProvenanceAndOrder(t *testing.T) {
	commit := strings.Repeat("a", 40)
	one := map[string]packagestore.Entry{
		"a": entry("acme/a", "sha256:1", "x", "run-1"),
		"b": entry("acme/b", "sha256:2", "", ""),
	}
	two := map[string]packagestore.Entry{
		"a": entry("acme/a", "sha256:1", "y", "run-9"),
		"b": entry("acme/b", "sha256:2", "", ""),
	}
	if fingerprintOf(t, NewManifest("git:1", commit, "", one)) != fingerprintOf(t, NewManifest("git:1", commit, "", two)) {
		t.Error("the producer's commit or run changed the identity of identical package content")
	}

	manifest := NewManifest("git:1", commit, "", one)
	reversed := manifest
	reversed.Packages = []ManifestDependency{manifest.Packages[1], manifest.Packages[0]}
	if fingerprintOf(t, manifest) != fingerprintOf(t, reversed) {
		t.Error("the order of the inbox list changed the identity")
	}
}
