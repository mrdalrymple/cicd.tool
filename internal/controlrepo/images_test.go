package controlrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"

	"cicd/internal/imagename"
	"cicd/internal/product"
)

func imageRepository(t *testing.T, registry string) *Repository {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RegistryPath), []byte(registry), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Repository{path: dir}
}

func TestImageLocation(t *testing.T) {
	repo := imageRepository(t, `images:
  prefix: ghcr.io/acme/ci
repositories:
  - url: https://github.com/acme/app
  - url: https://github.com/acme/app.git
  - url: https://github.com/acme/lib
    image_path: tools/greet
`)
	for url, want := range map[string]string{
		"https://github.com/acme/app":      "acme/app",
		"git@github.com:acme/lib.git":      "tools/greet",
		"https://github.com/acme/unlisted": "acme/unlisted",
	} {
		got, err := repo.ImageLocation(context.Background(), url)
		if err != nil || got != (imagename.Location{Prefix: "ghcr.io/acme/ci", Layout: imagename.Nested, RepositoryPath: want}) {
			t.Errorf("ImageLocation(%q) = %+v, %v; want path %q", url, got, err, want)
		}
	}
}

func TestImageLocationDefaultsAndRejectsSharedNames(t *testing.T) {
	repo := imageRepository(t, `repositories:
  - url: https://github.com/acme/app
  - url: https://gitlab.example/acme/app
  - url: https://github.com/acme/other
`)
	got, err := repo.ImageLocation(context.Background(), "https://github.com/acme/other")
	if err != nil || got != (imagename.Location{Prefix: product.ImagePrefix, Layout: imagename.Nested, RepositoryPath: "acme/other"}) {
		t.Fatalf("ImageLocation = %+v, %v", got, err)
	}
	_, err = repo.ImageLocation(context.Background(), "https://github.com/acme/app")
	if err == nil || !strings.Contains(err.Error(), "image_path") {
		t.Fatalf("expected a shared name error, got %v", err)
	}
}

// Paths that differ when nested can be written the same once "_" is reserved.
func TestImageLocationComparesNamesAsTheLayoutWritesThem(t *testing.T) {
	repo := imageRepository(t, `images:
  prefix: docker.io/me/ci
  layout: single
repositories:
  - url: https://github.com/acme/tools_app
  - url: https://github.com/acme/tools-app
`)
	if _, err := repo.ImageLocation(context.Background(), "https://github.com/acme/tools-app"); err == nil {
		t.Fatal("expected a shared name error")
	}
}

func TestImageConfigIsValidatedAndOmittedWhenUnset(t *testing.T) {
	for _, registry := range []string{
		"images:\n  prefix: Acme\nrepositories: []\n",
		"images:\n  layout: deep\nrepositories: []\n",
		"images:\n  layout: flat\nrepositories:\n  - url: https://github.com/acme/app\n    image_path: my_tools\n",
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
