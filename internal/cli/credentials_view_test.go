package cli

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/credentials"
	"app/internal/localdata"
	"app/internal/product"
	"app/internal/web"
)

func TestCredentialPageReportsStateWithoutValues(t *testing.T) {
	ctx := context.Background()
	workspace := t.TempDir()
	env := testEnv(map[string]string{"ART_USER": "env-secret-user"})
	if err := builtinStore(workspace, env).Set("art/password", "builtin-secret-pass"); err != nil {
		t.Fatal(err)
	}
	db, err := localdata.OpenStore(ctx, filepath.Join(workspace, localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	defs := fakeDefiner{
		{Name: "art", Type: credentials.TypeBasic, Provider: credentials.ProviderBuiltin,
			Refs: map[string]string{"password": "art/password"}, Allowed: []string{"acme/tool"}},
		{Name: "mixed", Type: credentials.TypeBasic, Provider: credentials.ProviderEnv,
			Refs: map[string]string{"username": "ART_USER", "password": "MISSING_PASS"}},
		{Name: "vault", Type: credentials.TypeToken, Provider: "cyberark"},
	}
	page := newCredentialPage(workspace, defs, db, env)
	info, err := page.CredentialInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]string{}
	for _, item := range info {
		for _, field := range item.Fields {
			state[item.Name+"/"+field.Field] = field.State
		}
	}
	want := map[string]string{
		"art/username":         web.CredentialNotSet, // builtin, nothing stored
		"art/password":         web.CredentialSet,
		"mixed/username":       web.CredentialSet,
		"mixed/password":       web.CredentialNotSet,
		"vault/token":          web.CredentialUnknown, // a provider this view cannot check
		"webhook-secret/token": web.CredentialNotSet,
	}
	for key, expected := range want {
		if state[key] != expected {
			t.Errorf("%s = %q, want %q (all: %v)", key, state[key], expected, state)
		}
	}
	encoded, err := json.Marshal(info)
	if err != nil {
		t.Fatal(err)
	}
	for _, secret := range []string{"env-secret-user", "builtin-secret-pass"} {
		if strings.Contains(string(encoded), secret) {
			t.Fatalf("the credentials view contains a value: %s", encoded)
		}
	}
	if !strings.Contains(string(encoded), product.EnvWebhookSecret) {
		t.Errorf("the default webhook secret should be listed with its variable: %s", encoded)
	}
}
