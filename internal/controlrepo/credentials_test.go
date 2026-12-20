package controlrepo

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/credentials"
)

const storesYAML = `credential_stores:
  internal:
    type: builtin
    use: internal
    credentials:
      webhook-secret: {type: token}
      git-read: {type: basic}
      registry-push: {type: basic}
  team:
    type: builtin
    use: pipelines
    credentials:
      artifactory-publish: {type: basic, env: {username: ART_USER}}
  vars:
    type: env
    use: pipelines
    credentials:
      deploy: {type: token, refs: {token: DEPLOY_TOKEN}}
internal_credentials:
  webhook_secret: {store: internal, credential: webhook-secret}
  git_read: {store: internal, credential: git-read}
repositories:
  - url: https://github.com/acme/tool
    credential_stores: [team, vars]
  - url: https://github.com/acme/site
    credential_stores: [team]
  - url: https://github.com/acme/none
`

func writeRegistry(t *testing.T, text string) *Repository {
	t.Helper()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, RegistryPath), []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	return &Repository{path: dir}
}

func TestCredentialConfigComesFromTheRegistryWithRepoGrants(t *testing.T) {
	repo := writeRegistry(t, storesYAML)
	cfg, err := repo.CredentialConfig()
	if err != nil {
		t.Fatal(err)
	}
	if len(cfg.Stores) != 3 || cfg.Stores[0].Name != "internal" || cfg.Stores[1].Name != "team" || cfg.Stores[2].Name != "vars" {
		t.Fatalf("stores = %+v", cfg.Stores)
	}
	team, _ := cfg.Store("team")
	credential, ok := team.Declared("artifactory-publish")
	if !ok || team.Use != credentials.UsePipelines || credential.Type != credentials.TypeBasic || credential.EnvName(credentials.FieldUsername) != "ART_USER" {
		t.Fatalf("team store = %+v", team)
	}
	for url, want := range map[string][]string{
		"https://github.com/acme/tool":     {"team", "vars"},
		"https://github.com/acme/site.git": {"team"},
		"https://github.com/acme/none":     nil,
		"https://github.com/acme/unknown":  nil,
	} {
		if got := cfg.RepoStores(url); !slices.Equal(got, want) {
			t.Errorf("%s may use %v, want %v", url, got, want)
		}
	}
	internal, err := repo.InternalCredentials()
	if err != nil || internal.WebhookSecret == nil || internal.WebhookSecret.String() != "internal/webhook-secret" || internal.GitRead == nil {
		t.Fatalf("internal credentials = %+v, %v", internal, err)
	}
}

func TestRegistryRejectsCredentialConfigurationThatCouldLeakOrDangle(t *testing.T) {
	for name, tc := range map[string]struct{ text, want string }{
		"a value field":            {"credential_stores:\n  s: {type: builtin, use: internal, value: hunter2}\nrepositories: []\n", "value"},
		"unknown store type":       {"credential_stores:\n  s: {type: cyberark, use: internal}\nrepositories: []\n", "unknown type"},
		"no use":                   {"credential_stores:\n  s: {type: builtin}\nrepositories: []\n", "use must be"},
		"repo names undefined":     {"repositories:\n  - {url: https://h/a/b, credential_stores: [nope]}\n", "not defined"},
		"repo names internal":      {"credential_stores:\n  s: {type: builtin, use: internal}\nrepositories:\n  - {url: https://h/a/b, credential_stores: [s]}\n", "internal"},
		"webhook from pipelines":   {"credential_stores:\n  s: {type: builtin, use: pipelines, credentials: {w: {type: token}}}\ninternal_credentials:\n  webhook_secret: {store: s, credential: w}\nrepositories: []\n", "internal store"},
		"webhook undeclared":       {"credential_stores:\n  s: {type: builtin, use: internal}\ninternal_credentials:\n  webhook_secret: {store: s, credential: w}\nrepositories: []\n", "declares no credential"},
		"webhook wrong type":       {"credential_stores:\n  s: {type: builtin, use: internal, credentials: {w: {type: basic}}}\ninternal_credentials:\n  webhook_secret: {store: s, credential: w}\nrepositories: []\n", "cannot use"},
		"git_read undefined store": {"internal_credentials:\n  git_read: {store: s, credential: g}\nrepositories: []\n", "not defined"},
	} {
		_, err := readRegistry(filepath.Join(writeRegistry(t, tc.text).path, RegistryPath))
		if err == nil || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: error = %v, want mention of %q", name, err, tc.want)
		}
	}
}
