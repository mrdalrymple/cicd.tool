package controlrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestCommitURLFollowsRegistryChanges(t *testing.T) {
	repo := &Repository{path: t.TempDir()}
	path := filepath.Join(repo.path, RegistryPath)
	commitURL := func() string {
		t.Helper()
		url, err := repo.CommitURL("https://git.example.com/acme/tool.git", "abc")
		if err != nil {
			t.Fatal(err)
		}
		return url
	}
	if got := commitURL(); got != "https://git.example.com/acme/tool/commit/abc" {
		t.Fatalf("URL without a registry = %q", got)
	}
	config := "source_links:\n  - host: git.example.com\n    commit: https://git.example.com/{path}/c/{sha}\nrepositories: []\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	if got := commitURL(); got != "https://git.example.com/acme/tool/c/abc" {
		t.Fatalf("configured URL = %q", got)
	}
}

// Adding a repository rewrites the registry and must keep the patterns.
func TestRegistryRewriteKeepsSourceLinks(t *testing.T) {
	path := filepath.Join(t.TempDir(), RegistryPath)
	config := "source_links:\n  - host: git.example.com\n    commit: https://git.example.com/{sha}\nrepositories: []\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	registry, err := readRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(registry)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	again, err := readRegistry(path)
	if err != nil || len(again.SourceLinks) != 1 || again.SourceLinks[0] != registry.SourceLinks[0] {
		t.Fatalf("rewritten registry = %+v, %v", again.SourceLinks, err)
	}
}

// Pages must not wait behind a fetch or push, which hold the checkout's lock.
func TestCommitURLDoesNotWaitForGitOperations(t *testing.T) {
	repo := &Repository{path: t.TempDir()}
	repo.mu.Lock()
	defer repo.mu.Unlock()
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		repo.CommitURL("https://github.com/acme/tool", "abc")
	}()
	select {
	case <-answered:
	case <-time.After(5 * time.Second):
		t.Fatal("CommitURL waited for the checkout's lock")
	}
}

func TestPackagePolicyComesFromTheRegistry(t *testing.T) {
	repo := &Repository{path: t.TempDir()}
	path := filepath.Join(repo.path, RegistryPath)
	config := "package_storage:\n  max_conversions: 7\n  default:\n    method: zip\n  overrides:\n    - match: acme/*\n      method: tar.zst\n      download: zip-cached\nrepositories: []\n"
	if err := os.WriteFile(path, []byte(config), 0o600); err != nil {
		t.Fatal(err)
	}
	policy, err := repo.PackagePolicy("acme/lib")
	if err != nil || policy.Method != "tar.zst" || policy.Download != "zip-cached" {
		t.Fatalf("policy = %+v, %v", policy, err)
	}
	if limit, err := repo.ConversionLimit(); err != nil || limit != 7 {
		t.Fatalf("conversion limit = %d, %v", limit, err)
	}
	// Adding a repository rewrites the registry and must keep the settings.
	registry, err := readRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(registry)
	if err != nil || !strings.Contains(string(data), "match: acme/*") || !strings.Contains(string(data), "method: tar.zst") {
		t.Fatalf("rewritten registry = %s, %v", data, err)
	}
}
