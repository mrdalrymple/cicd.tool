package controlrepo

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

const signingYAML = `credential_stores:
  signing:
    type: builtin
    use: internal
    credentials:
      token: {type: token}
      pfx: {type: file}
  team:
    type: builtin
    use: pipelines
    credentials:
      token: {type: token}
signing:
  signers:
    linux:
      container: {dockerfile: signers/linux/Dockerfile}
      platform: linux/amd64
      command: sh /signer/sign.sh
      credentials:
        preprod: [signing/token]
  profiles: [preprod, production]
  promotions:
    production: {profile: production, eligible: {reachable_from: [main]}}
  default_profile: preprod
repositories:
  - url: https://github.com/acme/tool
    signing:
      certificates:
        release: {signer: linux, profiles: {preprod: {name: Acme Tool}}}
  - url: https://github.com/acme/other
`

func signingRepository(t *testing.T, config string) *Repository {
	t.Helper()
	repo := &Repository{path: t.TempDir()}
	folder := filepath.Join(repo.path, "signers", "linux")
	if err := os.MkdirAll(folder, 0o700); err != nil {
		t.Fatal(err)
	}
	for path, content := range map[string]string{
		filepath.Join(repo.path, RegistryPath): config, filepath.Join(folder, "Dockerfile"): "FROM x",
	} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return repo
}

func TestResolveSigningUsesTheRegistrationOfTheRepository(t *testing.T) {
	repo := signingRepository(t, signingYAML)
	resolved, err := repo.ResolveSigning(context.Background(), "https://github.com/Acme/tool.git", []string{"release"}, "", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if got := resolved["release"]; got.Certificate != "Acme Tool" || got.Hash == "" || got.Credentials[0] != "signing/token" {
		t.Errorf("resolved = %+v", got)
	}
	if _, err := repo.ResolveSigning(context.Background(), "https://github.com/acme/tool", []string{"release"}, "production", t.TempDir()); err == nil || !strings.Contains(err.Error(), `no entry for profile "production"`) {
		t.Errorf("a promotion's profile the certificate lacks: %v", err)
	}
	if promotions, err := repo.Promotions(); err != nil || promotions["production"].Profile != "production" {
		t.Errorf("promotions = %+v, %v", promotions, err)
	}
	if _, err := repo.ResolveSigning(context.Background(), "https://github.com/acme/other", []string{"release"}, "", t.TempDir()); err == nil {
		t.Error("a repository could sign with another one's certificate")
	}
}

func TestSigningCredentialsMustBeInternalAndUsable(t *testing.T) {
	for reference, want := range map[string]string{
		"team/token": "is for pipelines", "signing/pfx": "file credential", "signing/none": "declares no credential",
	} {
		repo := signingRepository(t, strings.Replace(signingYAML, "[signing/token]", "["+reference+"]", 1))
		if _, err := repo.CredentialConfig(); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: error = %v, want %q", reference, err, want)
		}
	}
}

// Adding a repository rewrites the registry and must keep the signing settings.
func TestRegistryRewriteKeepsSigning(t *testing.T) {
	path := filepath.Join(signingRepository(t, signingYAML).path, RegistryPath)
	before, err := readRegistry(path)
	if err != nil {
		t.Fatal(err)
	}
	data, err := yaml.Marshal(before)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	after, err := readRegistry(path)
	if err != nil || !reflect.DeepEqual(after.Signing, before.Signing) || !reflect.DeepEqual(after.Repositories, before.Repositories) {
		t.Fatalf("rewritten registry = %+v, %v", after, err)
	}
	if strings.Count(string(data), "signing: {}") != 0 {
		t.Errorf("a repository without signing got an empty section:\n%s", data)
	}
}
