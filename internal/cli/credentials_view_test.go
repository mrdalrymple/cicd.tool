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
	team := pipelineStore("team", map[string]credentials.Credential{"art": {Type: credentials.TypeBasic}})
	if err := builtinStore(workspace, team, env).Set("art/password", "builtin-secret-pass"); err != nil {
		t.Fatal(err)
	}
	db, err := localdata.OpenStore(ctx, filepath.Join(workspace, localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	settings := fakeSettings{cfg: credentials.Config{Stores: []credentials.StoreDefinition{
		team,
		{Name: "vars", Type: credentials.StoreEnv, Use: credentials.UseInternal, Credentials: map[string]credentials.Credential{
			"mixed": {Type: credentials.TypeBasic, Refs: map[string]string{"username": "ART_USER", "password": "MISSING_PASS"}},
		}},
	}}}
	info, err := newCredentialPage(workspace, settings, db, env).CredentialInfo(ctx)
	if err != nil {
		t.Fatal(err)
	}
	state := map[string]string{}
	use := map[string]string{}
	for _, item := range info {
		use[item.Store+"/"+item.Name] = item.Use
		for _, field := range item.Fields {
			state[item.Store+"/"+item.Name+"/"+field.Field] = field.State
		}
	}
	want := map[string]string{
		"team/art/username":   web.CredentialNotSet, // builtin, nothing stored
		"team/art/password":   web.CredentialSet,
		"vars/mixed/username": web.CredentialSet,
		"vars/mixed/password": web.CredentialNotSet,
	}
	for key, expected := range want {
		if state[key] != expected {
			t.Errorf("%s = %q, want %q (all: %v)", key, state[key], expected, state)
		}
	}
	if use["team/art"] != "pipelines" || use["vars/mixed"] != "internal" {
		t.Errorf("use = %v", use)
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

	// With no stores at all, the page shows the documented webhook default.
	none, err := newCredentialPage(workspace, fakeSettings{}, db, testEnv(map[string]string{product.EnvWebhookSecret: "x"})).CredentialInfo(ctx)
	if err != nil || len(none) != 1 || none[0].Store != defaultWebhookStore || none[0].Fields[0].Reference != product.EnvWebhookSecret || none[0].Fields[0].State != web.CredentialSet {
		t.Fatalf("default view = %+v, %v", none, err)
	}
}
