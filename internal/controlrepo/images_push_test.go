package controlrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func pushRepo(t *testing.T, text string) *Repository {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RegistryPath), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Repository{path: dir}
}

func TestImagesAreNotPushedUnlessConfigured(t *testing.T) {
	for _, text := range []string{
		"repositories: []\n",
		"images: {prefix: registry.example.com/acme}\nrepositories: []\n",
	} {
		if _, enabled, err := pushRepo(t, text).ImagePush(context.Background()); err != nil || enabled {
			t.Errorf("%q: enabled = %v, %v; pushing must be opt-in", text, enabled, err)
		}
	}
}

func TestImagePushNamesTheRegistryFromThePrefix(t *testing.T) {
	repo := pushRepo(t, `images:
  prefix: registry.example.com:5000/acme/ci
  push: {credential: registry-push}
credentials:
  registry-push: {type: basic, provider: builtin}
repositories: []
`)
	push, enabled, err := repo.ImagePush(context.Background())
	if err != nil || !enabled || push.Registry != "registry.example.com:5000" || push.Credential != "registry-push" {
		t.Fatalf("push = %+v, %v, %v", push, enabled, err)
	}
	local := pushRepo(t, "images:\n  prefix: localhost:5000/ci\n  push: {}\nrepositories: []\n")
	if push, enabled, err := local.ImagePush(context.Background()); err != nil || !enabled || push.Registry != "localhost:5000" || push.Credential != "" {
		t.Fatalf("local registry without a login = %+v, %v, %v", push, enabled, err)
	}
}

func TestImagePushRejectsConfigurationThatCouldPushSomewhereUnnamed(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"default prefix has no registry": {"images: {push: {}}\nrepositories: []\n", "registry host"},
		"implicit Docker Hub":            {"images: {prefix: acme/ci, push: {}}\nrepositories: []\n", "registry host"},
		"undefined credential":           {"images: {prefix: r.example.com/a, push: {credential: nope}}\nrepositories: []\n", "not defined"},
		"token credential":               {"images: {prefix: r.example.com/a, push: {credential: t}}\ncredentials:\n  t: {type: token, provider: builtin}\nrepositories: []\n", "basic credential"},
	} {
		_, err := readRegistry(filepath.Join(pushRepo(t, tc.text).path, RegistryPath))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want mention of %q", name, err, tc.want)
		}
	}
	explicitHub := pushRepo(t, "images: {prefix: docker.io/acme, push: {}}\nrepositories: []\n")
	if push, enabled, err := explicitHub.ImagePush(context.Background()); err != nil || !enabled || push.Registry != "docker.io" {
		t.Errorf("explicit Docker Hub = %+v, %v, %v", push, enabled, err)
	}
}
