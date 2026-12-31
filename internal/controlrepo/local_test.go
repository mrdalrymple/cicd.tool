package controlrepo

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"app/internal/imagename"
)

// limited reads the same registry with options. writeRegistry's folder is not a
// Git checkout, so it cannot be opened again.
func limited(repo *Repository, options Options) *Repository {
	return &Repository{path: repo.path, options: options}
}

func TestLocalModePushesNoImages(t *testing.T) {
	repo := writeRegistry(t, "images:\n  prefix: localhost:5000/ci\n  push: {}\n  build_args: {A: b}\nrepositories: []\n")
	local := limited(repo, Options{Local: true})
	if push, enabled, err := local.ImagePush(context.Background()); enabled || err != nil {
		t.Fatalf("push = %+v, %v, %v", push, enabled, err)
	}
	if settings, err := local.ImageArguments(context.Background()); err != nil || len(settings.For([]byte("FROM x\nARG A\n")).All()) != 1 {
		t.Errorf("local mode lost the build arguments: %v", err)
	}
}

func TestLocalModeNamesImagesWithoutTheRegistry(t *testing.T) {
	const url = "https://github.com/acme/app"
	for _, test := range []struct{ images, shared, local, signer string }{
		{"prefix: homebase:5000/ci", "homebase:5000/ci/acme/app/linux:latest", "ci/acme/app/linux:latest", "ci/signers/linux:latest"},
		{"prefix: homebase:5000", "homebase:5000/acme/app/linux:latest", imagename.DefaultPrefix + "/acme/app/linux:latest", imagename.DefaultPrefix + "/signers/linux:latest"},
		{"prefix: acme/ci", "acme/ci/acme/app/linux:latest", "acme/ci/acme/app/linux:latest", "acme/ci/signers/linux:latest"},
		// The layout stays the one that suits Docker Hub.
		{"prefix: docker.io/team", "team/acme_app_linux:latest", "team/acme_app_linux:latest", "team/signers_linux:latest"},
		{"prefix: ghcr.io/acme/ci, layout: single", "ghcr.io/acme/ci:acme_app_linux-latest", "acme/ci:acme_app_linux-latest", "acme/ci:signers_linux-latest"},
	} {
		repo := writeRegistry(t, "images: {"+test.images+"}\nrepositories:\n  - url: "+url+"\n")
		local := limited(repo, Options{Local: true})
		check := func(location imagename.Location, err error, want string) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s: %v", test.images, err)
			}
			if got, err := location.Latest("linux", ""); err != nil || got != want {
				t.Errorf("%s: image = %q, %v; want %q", test.images, got, err, want)
			}
		}
		location, err := repo.ImageLocation(context.Background(), url)
		check(location, err, test.shared)
		location, err = local.ImageLocation(context.Background(), url)
		check(location, err, test.local)
		location, err = local.SignerImageLocation(context.Background())
		check(location, err, test.signer)
	}
}

func TestLocalModeNeverChangesTheControlRepo(t *testing.T) {
	_, path := newControlRepo(t)
	repo, err := OpenWith(path, Options{Local: true})
	if err != nil {
		t.Fatal(err)
	}
	before := runGit(t, path, "rev-parse", "HEAD")
	if _, err := repo.Register(context.Background(), "https://example.com/a/b"); !errors.Is(err, ErrLocalRegister) {
		t.Fatalf("Register = %v", err)
	}
	if runGit(t, path, "rev-parse", "HEAD") != before || runGit(t, path, "status", "--porcelain") != "" {
		t.Error("the control repo was changed")
	}
}

func TestAFolderReadAsIsKeepsItsChangesAndIsNotSynced(t *testing.T) {
	_, path := newControlRepo(t)
	const text = "repositories:\n  - url: https://example.com/not/committed\n"
	if err := os.WriteFile(filepath.Join(path, RegistryPath), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := OpenWith(path, Options{Local: true, AsIs: true})
	if err != nil {
		t.Fatal(err)
	}
	reported := false
	repo.OnSync = func(_ context.Context, err error) { reported = err == nil }
	if err := repo.Sync(context.Background()); err != nil || !reported {
		t.Fatalf("Sync = %v, reported %v", err, reported)
	}
	listed, err := repo.Repositories(context.Background())
	if err != nil || len(listed) != 1 || listed[0].URL != "https://example.com/not/committed" {
		t.Fatalf("repositories = %+v, %v", listed, err)
	}
	if data, err := os.ReadFile(filepath.Join(path, RegistryPath)); err != nil || string(data) != text {
		t.Errorf("the file changed: %q, %v", data, err)
	}
}

func TestIgnoredImageSettingsAreLeftOut(t *testing.T) {
	repo := writeRegistry(t, "images:\n  base_registries: {R: registry.example.com}\n  proxy: {http: 'http://proxy:3128'}\nrepositories: []\n")
	count := func(options Options) int {
		settings, err := limited(repo, options).ImageArguments(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		return len(settings.For([]byte("ARG R\nFROM ${R}/x\n")).All())
	}
	all, noBase, neither := count(Options{}), count(Options{IgnoreBaseRegistries: true}), count(Options{IgnoreBaseRegistries: true, IgnoreProxy: true})
	if !(all > noBase && noBase > neither && neither == 0) {
		t.Errorf("arguments: all %d, without registries %d, without both %d", all, noBase, neither)
	}
}

func TestAFolderOnABranchThatIsNotPushedHasNoDefinitionPages(t *testing.T) {
	_, path := newControlRepo(t)
	runGit(t, path, "checkout", "-q", "-b", "try-it")
	const url = "https://example.com/a/b"
	if err := os.WriteFile(filepath.Join(path, RegistryPath), []byte("repositories: [{url: '"+url+"'}]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	repo, err := OpenWith(path, Options{Local: true, AsIs: true})
	if err != nil {
		t.Fatal(err)
	}
	if link, err := repo.DefinitionURL(context.Background(), url); link != "" || err != nil {
		t.Errorf("DefinitionURL = %q, %v", link, err)
	}
}
