package cli

import (
	"context"
	"strings"
	"testing"

	"app/internal/credentials"
	"app/internal/product"
)

type fakeDefiner []credentials.Definition

func (f fakeDefiner) CredentialDefinitions() ([]credentials.Definition, error) { return f, nil }

func TestWebhookSecretDefaultsToTheEnvironmentVariable(t *testing.T) {
	live := liveCredentials(t.TempDir(), fakeDefiner{}, testEnv(map[string]string{product.EnvWebhookSecret: "from-env"}), nil)
	if got, err := webhookSecret(live); err != nil || got != "from-env" {
		t.Fatalf("webhookSecret = %q, %v", got, err)
	}
	missing := liveCredentials(t.TempDir(), nil, testEnv(nil), nil)
	if _, err := webhookSecret(missing); err == nil || !strings.Contains(err.Error(), product.EnvWebhookSecret) {
		t.Fatalf("error %v should name the variable that was consulted", err)
	}
}

func TestControlRepoDefinitionOfTheWebhookSecretReplacesTheDefault(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(map[string]string{product.EnvWebhookSecret: "ignored-env-value"})
	if err := builtinStore(workspace, env).Set(webhookSecretCredential+"/token", "from-store"); err != nil {
		t.Fatal(err)
	}
	live := liveCredentials(workspace, fakeDefiner{{
		Name: webhookSecretCredential, Type: credentials.TypeToken, Provider: credentials.ProviderBuiltin,
	}}, env, nil)
	if got, err := webhookSecret(live); err != nil || got != "from-store" {
		t.Fatalf("webhookSecret = %q, %v; the control repo definition should win", got, err)
	}
}

func TestStageCredentialsComeFromBuiltinStoreOnlyForAllowedRepos(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(nil)
	if err := builtinStore(workspace, env).Set("pub/token", "stage-secret"); err != nil {
		t.Fatal(err)
	}
	live := liveCredentials(workspace, fakeDefiner{{
		Name: "pub", Type: credentials.TypeToken, Provider: credentials.ProviderBuiltin, Allowed: []string{"acme/tool"},
	}}, env, nil)
	got, err := live.StageEnv(credentials.Consumer{RepoName: "acme/tool"}, []string{"pub"})
	if err != nil || got["PUB_TOKEN"] != "stage-secret" {
		t.Fatalf("StageEnv = %v, %v", got, err)
	}
	if _, err := live.StageEnv(credentials.Consumer{RepoName: "acme/other"}, []string{"pub"}); err == nil {
		t.Fatal("a repository outside the allowed list received the credential")
	}
}

func TestGitReadCredentialComesFromTheControlRepo(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(map[string]string{"GIT_PAT": "pat-value"})
	ask := func(defs fakeDefiner) (string, string, bool, error) {
		return gitAuthorization(liveCredentials(workspace, defs, env, nil))("https://git.example.com/acme/tool")
	}
	if _, _, ok, err := ask(nil); ok || err != nil {
		t.Fatalf("no definition: ok = %v, %v; Git should be left to the host", ok, err)
	}
	user, secret, ok, err := ask(fakeDefiner{{Name: "git-read", Type: credentials.TypeToken, Provider: credentials.ProviderEnv,
		Refs: map[string]string{"token": "GIT_PAT"}}})
	if err != nil || !ok || user != gitTokenUser || secret != "pat-value" {
		t.Fatalf("token = %q %q %v %v", user, secret, ok, err)
	}
	user, secret, ok, err = ask(fakeDefiner{{Name: "git-read", Type: credentials.TypeBasic, Provider: credentials.ProviderEnv,
		Refs: map[string]string{"username": "GIT_PAT", "password": "GIT_PAT"}}})
	if err != nil || !ok || user != "pat-value" || secret != "pat-value" {
		t.Fatalf("basic = %q %q %v %v", user, secret, ok, err)
	}
	if _, _, _, err := ask(fakeDefiner{{Name: "git-read", Type: credentials.TypeFile, Provider: credentials.ProviderBuiltin}}); err == nil {
		t.Error("a file credential was accepted as the Git read credential")
	}
	if _, _, _, err := ask(fakeDefiner{{Name: "git-read", Type: credentials.TypeToken, Provider: credentials.ProviderEnv,
		Refs: map[string]string{"token": "UNSET_VAR"}}}); err == nil || !strings.Contains(err.Error(), "UNSET_VAR") {
		t.Errorf("an unset source should be an error naming it, got %v", err)
	}
}

func TestRegistryLoginNeedsABasicCredential(t *testing.T) {
	env := testEnv(map[string]string{"REG_USER": "robot", "REG_PASS": "pw"})
	login := func(def credentials.Definition) (string, string, error) {
		return registryLogins{liveCredentials(t.TempDir(), fakeDefiner{def}, env, nil)}.RegistryLogin(context.Background(), def.Name)
	}
	user, pass, err := login(credentials.Definition{Name: "reg", Type: credentials.TypeBasic, Provider: credentials.ProviderEnv,
		Refs: map[string]string{"username": "REG_USER", "password": "REG_PASS"}})
	if err != nil || user != "robot" || pass != "pw" {
		t.Fatalf("login = %q %q %v", user, pass, err)
	}
	if _, _, err := login(credentials.Definition{Name: "reg", Type: credentials.TypeToken, Provider: credentials.ProviderEnv,
		Refs: map[string]string{"token": "REG_PASS"}}); err == nil {
		t.Error("a token credential was accepted as a registry login")
	}
}
