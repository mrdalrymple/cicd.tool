package cli

import (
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
