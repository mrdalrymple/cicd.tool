package cli

import (
	"context"
	"strings"
	"testing"

	"app/internal/controlrepo"
	"app/internal/credentials"
	"app/internal/product"
)

// fakeSettings is a control repo's credential configuration.
type fakeSettings struct {
	cfg      credentials.Config
	internal controlrepo.InternalCredentials
}

func (f fakeSettings) CredentialConfig() (credentials.Config, error) { return f.cfg, nil }
func (f fakeSettings) InternalCredentials() (controlrepo.InternalCredentials, error) {
	return f.internal, nil
}

func internalStore(name string, creds map[string]credentials.Credential) credentials.StoreDefinition {
	return credentials.StoreDefinition{Name: name, Type: credentials.StoreBuiltin, Use: credentials.UseInternal, Credentials: creds}
}

func pipelineStore(name string, creds map[string]credentials.Credential) credentials.StoreDefinition {
	return credentials.StoreDefinition{Name: name, Type: credentials.StoreBuiltin, Use: credentials.UsePipelines, Credentials: creds}
}

func ref(store, id string) *credentials.Ref { return &credentials.Ref{Store: store, Credential: id} }

func TestWebhookSecretDefaultsToTheEnvironmentVariableOnlyWithoutStores(t *testing.T) {
	live := liveCredentials(t.TempDir(), nil, testEnv(map[string]string{product.EnvWebhookSecret: "from-env"}), nil)
	if got, err := webhookSecret(live, nil); err != nil || got != "from-env" {
		t.Fatalf("webhookSecret = %q, %v", got, err)
	}
	missing := liveCredentials(t.TempDir(), nil, testEnv(nil), nil)
	if _, err := webhookSecret(missing, nil); err == nil || !strings.Contains(err.Error(), product.EnvWebhookSecret) {
		t.Fatalf("error %v should name the variable that was consulted", err)
	}
	// Once stores exist, nothing is implicit: the control repo must say.
	settings := fakeSettings{cfg: credentials.Config{Stores: []credentials.StoreDefinition{pipelineStore("team", nil)}}}
	live = liveCredentials(t.TempDir(), settings, testEnv(map[string]string{product.EnvWebhookSecret: "ignored"}), nil)
	if _, err := webhookSecret(live, settings); err == nil || !strings.Contains(err.Error(), "internal_credentials.webhook_secret") {
		t.Fatalf("error = %v, want the control repo asked to name the webhook secret", err)
	}
}

func TestWebhookSecretComesFromTheInternalStoreTheControlRepoNames(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(nil)
	internal := internalStore("internal", map[string]credentials.Credential{"hook": {Type: credentials.TypeToken}})
	if err := builtinStore(workspace, internal, env).Set("hook/token", "from-store"); err != nil {
		t.Fatal(err)
	}
	settings := fakeSettings{
		cfg:      credentials.Config{Stores: []credentials.StoreDefinition{internal}},
		internal: controlrepo.InternalCredentials{WebhookSecret: ref("internal", "hook")},
	}
	if got, err := webhookSecret(liveCredentials(workspace, settings, env, nil), settings); err != nil || got != "from-store" {
		t.Fatalf("webhookSecret = %q, %v", got, err)
	}
}

func TestStageCredentialsComeFromAStoreTheRepoNames(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(nil)
	team := pipelineStore("team", map[string]credentials.Credential{"pub": {Type: credentials.TypeToken}})
	if err := builtinStore(workspace, team, env).Set("pub/token", "stage-secret"); err != nil {
		t.Fatal(err)
	}
	settings := fakeSettings{cfg: credentials.Config{
		Stores: []credentials.StoreDefinition{team},
		RepoStores: func(url string) []string {
			if url == "https://example.test/acme/tool" {
				return []string{"team"}
			}
			return nil
		},
	}}
	live := liveCredentials(workspace, settings, env, nil)
	got, err := live.StageEnv(credentials.Consumer{Repo: "https://example.test/acme/tool"}, []string{"team/pub"})
	if err != nil || got["PUB_TOKEN"] != "stage-secret" {
		t.Fatalf("StageEnv = %v, %v", got, err)
	}
	if _, err := live.StageEnv(credentials.Consumer{Repo: "https://example.test/acme/other"}, []string{"team/pub"}); err == nil {
		t.Fatal("a repository that does not name the store received the credential")
	}
}

func TestEachBuiltinStoreIsItsOwnFile(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(nil)
	a := internalStore("a", map[string]credentials.Credential{"x": {Type: credentials.TypeToken}})
	b := pipelineStore("b", map[string]credentials.Credential{"x": {Type: credentials.TypeToken}})
	if err := builtinStore(workspace, a, env).Set("x/token", "only-in-a"); err != nil {
		t.Fatal(err)
	}
	if _, err := builtinStore(workspace, b, env).Resolve("x/token"); err == nil {
		t.Fatal("a value set in one store was readable from another")
	}
}

func TestGitReadCredentialComesFromAnInternalStore(t *testing.T) {
	env := testEnv(map[string]string{"GIT_PAT": "pat-value", "GIT_USER": "reader"})
	vars := credentials.StoreDefinition{Name: "vars", Type: credentials.StoreEnv, Use: credentials.UseInternal, Credentials: map[string]credentials.Credential{
		"tok":   {Type: credentials.TypeToken, Refs: map[string]string{"token": "GIT_PAT"}},
		"login": {Type: credentials.TypeBasic, Refs: map[string]string{"username": "GIT_USER", "password": "GIT_PAT"}},
		"cert":  {Type: credentials.TypeFile, Refs: map[string]string{"content": "GIT_PAT"}},
		"unset": {Type: credentials.TypeToken, Refs: map[string]string{"token": "UNSET_VAR"}},
	}}
	ask := func(use *credentials.Ref) (string, string, bool, error) {
		settings := fakeSettings{
			cfg:      credentials.Config{Stores: []credentials.StoreDefinition{vars}},
			internal: controlrepo.InternalCredentials{GitRead: use},
		}
		return gitAuthorization(liveCredentials(t.TempDir(), settings, env, nil), settings)("https://git.example.com/acme/tool")
	}
	if _, _, ok, err := ask(nil); ok || err != nil {
		t.Fatalf("no git_read: ok = %v, %v; Git should be left to the host", ok, err)
	}
	if user, secret, ok, err := ask(ref("vars", "tok")); err != nil || !ok || user != gitTokenUser || secret != "pat-value" {
		t.Fatalf("token = %q %q %v %v", user, secret, ok, err)
	}
	if user, secret, ok, err := ask(ref("vars", "login")); err != nil || !ok || user != "reader" || secret != "pat-value" {
		t.Fatalf("basic = %q %q %v %v", user, secret, ok, err)
	}
	if _, _, _, err := ask(ref("vars", "cert")); err == nil {
		t.Error("a file credential was accepted as the Git read credential")
	}
	if _, _, _, err := ask(ref("vars", "unset")); err == nil || !strings.Contains(err.Error(), "UNSET_VAR") {
		t.Errorf("an unset source should be an error naming it, got %v", err)
	}
}

func TestRegistryLoginNeedsABasicCredentialInAnInternalStore(t *testing.T) {
	env := testEnv(map[string]string{"REG_USER": "robot", "REG_PASS": "pw"})
	login := func(use credentials.Use, def credentials.Credential, name string) (string, string, error) {
		store := credentials.StoreDefinition{Name: "s", Type: credentials.StoreEnv, Use: use, Credentials: map[string]credentials.Credential{"reg": def}}
		settings := fakeSettings{cfg: credentials.Config{Stores: []credentials.StoreDefinition{store}}}
		return registryLogins{liveCredentials(t.TempDir(), settings, env, nil)}.RegistryLogin(context.Background(), "s", name)
	}
	basic := credentials.Credential{Type: credentials.TypeBasic, Refs: map[string]string{"username": "REG_USER", "password": "REG_PASS"}}
	if user, pass, err := login(credentials.UseInternal, basic, "reg"); err != nil || user != "robot" || pass != "pw" {
		t.Fatalf("login = %q %q %v", user, pass, err)
	}
	if _, _, err := login(credentials.UseInternal, credentials.Credential{Type: credentials.TypeToken, Refs: map[string]string{"token": "REG_PASS"}}, "reg"); err == nil {
		t.Error("a token credential was accepted as a registry login")
	}
	if _, _, err := login(credentials.UsePipelines, basic, "reg"); err == nil {
		t.Error("a pipeline store served a registry login")
	}
}
