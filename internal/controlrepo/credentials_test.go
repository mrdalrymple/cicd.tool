package controlrepo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/credentials"
)

func TestCredentialDefinitionsComeFromTheRegistryWithNames(t *testing.T) {
	dir := t.TempDir()
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, RegistryPath), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(`credentials:
  zeta:
    type: token
    provider: env
    refs: {token: ZETA_TOKEN}
  artifactory-publish:
    type: basic
    provider: builtin
    allowed: [acme/tool]
    env: {username: ART_USER}
repositories: []
`)
	repo := &Repository{path: dir}
	definitions, err := repo.CredentialDefinitions()
	if err != nil {
		t.Fatal(err)
	}
	if len(definitions) != 2 || definitions[0].Name != "artifactory-publish" || definitions[1].Name != "zeta" {
		t.Fatalf("definitions = %+v", definitions)
	}
	if got := definitions[0]; got.Type != credentials.TypeBasic || got.Allowed[0] != "acme/tool" || got.EnvName(credentials.FieldUsername) != "ART_USER" {
		t.Fatalf("definition = %+v", got)
	}
}

func TestRegistryRejectsAMalformedCredentialAndAnyValueField(t *testing.T) {
	for name, text := range map[string]string{
		"unknown type":   "credentials:\n  a: {type: pem, provider: builtin}\nrepositories: []\n",
		"no provider":    "credentials:\n  a: {type: token}\nrepositories: []\n",
		"a value field":  "credentials:\n  a: {type: token, provider: builtin, value: hunter2}\nrepositories: []\n",
		"wrong ref name": "credentials:\n  a: {type: token, provider: env, refs: {password: X}}\nrepositories: []\n",
	} {
		path := filepath.Join(t.TempDir(), RegistryPath)
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, err := readRegistry(path); err == nil {
			t.Errorf("%s: accepted", name)
		} else if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error repeats the value: %v", name, err)
		}
	}
}
