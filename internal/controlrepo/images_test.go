package controlrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

func imageRepository(t *testing.T, registry string) *Repository {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RegistryPath), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Repository{path: dir}
}

func TestImagePath(t *testing.T) {
	repo := imageRepository(t, `images:
  prefix: ghcr.io/acme/ci
repositories:
  - url: https://github.com/acme/app
  - url: https://github.com/acme/app.git
  - url: https://github.com/acme/lib
    image_path: tools/greet
`)
	for url, want := range map[string]string{
		"https://github.com/acme/app":      "ghcr.io/acme/ci/acme/app",
		"git@github.com:acme/lib.git":      "ghcr.io/acme/ci/tools/greet",
		"https://github.com/acme/unlisted": "ghcr.io/acme/ci/acme/unlisted",
	} {
		got, err := repo.ImagePath(context.Background(), url)
		if err != nil || got != want {
			t.Errorf("ImagePath(%q) = %q, %v; want %q", url, got, err, want)
		}
	}
}

func TestImagePathDefaultsAndRejectsSharedPaths(t *testing.T) {
	repo := imageRepository(t, `repositories:
  - url: https://github.com/acme/app
  - url: https://gitlab.example/acme/app
  - url: https://github.com/acme/other
`)
	got, err := repo.ImagePath(context.Background(), "https://github.com/acme/other")
	if err != nil || got != "cicd/acme/other" {
		t.Fatalf("ImagePath = %q, %v", got, err)
	}
	_, err = repo.ImagePath(context.Background(), "https://github.com/acme/app")
	if err == nil || !strings.Contains(err.Error(), "image_path") {
		t.Fatalf("expected a shared path error, got %v", err)
	}
}

func TestImageConfigIsValidatedAndOmittedWhenUnset(t *testing.T) {
	for _, registry := range []string{
		"images:\n  prefix: Acme\nrepositories: []\n",
		"repositories:\n  - url: https://github.com/acme/app\n    image_path: ../app\n",
	} {
		if _, err := imageRepository(t, registry).Repositories(context.Background()); err == nil {
			t.Errorf("registry %q was accepted", registry)
		}
	}
	data, err := yaml.Marshal(Registry{Repositories: []Registration{{URL: "u"}}})
	if err != nil || strings.Contains(string(data), "image") {
		t.Fatalf("unset image settings were written: %s, %v", data, err)
	}
}
