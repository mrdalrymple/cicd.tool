package controlrepo

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
)

const pushStores = `credential_stores:
  internal:
    type: builtin
    use: internal
    credentials:
      registry-push: {type: basic}
      a-token: {type: token}
  team: {type: builtin, use: pipelines, credentials: {t: {type: basic}}}
`

func TestImagesAreNotPushedUnlessConfigured(t *testing.T) {
	for _, text := range []string{
		"repositories: []\n",
		"images: {prefix: registry.example.com/acme}\nrepositories: []\n",
	} {
		if _, enabled, err := writeRegistry(t, text).ImagePush(context.Background()); err != nil || enabled {
			t.Errorf("%q: enabled = %v, %v; pushing must be opt-in", text, enabled, err)
		}
	}
}

func TestImagePushNamesTheRegistryFromThePrefix(t *testing.T) {
	repo := writeRegistry(t, pushStores+`images:
  prefix: registry.example.com:5000/acme/ci
  push: {store: internal, credential: registry-push}
repositories: []
`)
	push, enabled, err := repo.ImagePush(context.Background())
	if err != nil || !enabled || push.Registry != "registry.example.com:5000" || push.Store != "internal" || push.Credential != "registry-push" {
		t.Fatalf("push = %+v, %v, %v", push, enabled, err)
	}
	local := writeRegistry(t, "images:\n  prefix: localhost:5000/ci\n  push: {}\nrepositories: []\n")
	if push, enabled, err := local.ImagePush(context.Background()); err != nil || !enabled || push.Registry != "localhost:5000" || push.Store != "" {
		t.Fatalf("local registry without a login = %+v, %v, %v", push, enabled, err)
	}
}

func TestImagePushRejectsConfigurationThatCouldPushSomewhereUnnamed(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"default prefix has no registry": {"images: {push: {}}\nrepositories: []\n", "registry host"},
		"implicit Docker Hub":            {"images: {prefix: acme/ci, push: {}}\nrepositories: []\n", "registry host"},
		"only a store":                   {pushStores + "images: {prefix: r.example.com/a, push: {store: internal}}\nrepositories: []\n", "both store and credential"},
		"undefined store":                {"images: {prefix: r.example.com/a, push: {store: nope, credential: x}}\nrepositories: []\n", "not defined"},
		"undeclared credential":          {pushStores + "images: {prefix: r.example.com/a, push: {store: internal, credential: nope}}\nrepositories: []\n", "declares no credential"},
		"token credential":               {pushStores + "images: {prefix: r.example.com/a, push: {store: internal, credential: a-token}}\nrepositories: []\n", "cannot use"},
		"pipeline store":                 {pushStores + "images: {prefix: r.example.com/a, push: {store: team, credential: t}}\nrepositories: []\n", "internal store"},
	} {
		_, err := readRegistry(filepath.Join(writeRegistry(t, tc.text).path, RegistryPath))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want mention of %q", name, err, tc.want)
		}
	}
	explicitHub := writeRegistry(t, "images: {prefix: docker.io/acme, push: {}}\nrepositories: []\n")
	if push, enabled, err := explicitHub.ImagePush(context.Background()); err != nil || !enabled || push.Registry != "docker.io" {
		t.Errorf("explicit Docker Hub = %+v, %v, %v", push, enabled, err)
	}
}
