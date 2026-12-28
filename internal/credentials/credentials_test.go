package credentials

import (
	"fmt"
	"strings"
	"testing"

	"app/internal/product"
)

type fakeProvider map[string]string

func (f fakeProvider) Resolve(ref string) (string, error) {
	if v, ok := f[ref]; ok {
		return v, nil
	}
	return "", fmt.Errorf("no such ref %s", ref)
}

type recorder struct{ events []Event }

func (r *recorder) Record(e Event) { r.events = append(r.events, e) }

// testConfig has an internal store, a pipeline store, and one repo that names
// the pipeline store.
func testConfig() Config {
	return Config{
		Stores: []StoreDefinition{
			{Name: "internal", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{
				"webhook": {Type: TypeToken},
			}},
			{Name: "team", Type: StoreBuiltin, Use: UsePipelines, Credentials: map[string]Credential{
				"artifactory-publish": {Type: TypeBasic},
				"kube":                {Type: TypeFile},
			}},
		},
		RepoStores: func(repo string) []string {
			if repo == "repo-a" {
				return []string{"team"}
			}
			return nil
		},
	}
}

func fakeStores() ProviderFor {
	values := fakeProvider{
		"artifactory-publish/username": "alice",
		"artifactory-publish/password": "s3cret-pw",
		"webhook/token":                "hook-secret",
	}
	return func(StoreDefinition) (SecretProvider, error) { return values, nil }
}

func newTestResolver(t *testing.T, rec Recorder) *Resolver {
	t.Helper()
	r, err := NewResolver(testConfig(), fakeStores(), rec)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStageEnvInjectsCredentialFromAStoreTheRepoNames(t *testing.T) {
	r := newTestResolver(t, nil)
	env, err := r.StageEnv(Consumer{Repo: "repo-a", Stage: "publish"}, []string{"team/artifactory-publish"})
	if err != nil {
		t.Fatal(err)
	}
	if env["ARTIFACTORY_PUBLISH_USERNAME"] != "alice" || env["ARTIFACTORY_PUBLISH_PASSWORD"] != "s3cret-pw" || len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
}

func TestAPipelineCanNeverReachAnInternalStoreEvenIfItsRepoNamesIt(t *testing.T) {
	rec := &recorder{}
	cfg := testConfig()
	cfg.RepoStores = func(string) []string { return []string{"internal", "team"} }
	r, err := NewResolver(cfg, fakeStores(), rec)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{"internal/webhook"}); err == nil || !strings.Contains(err.Error(), "internal") {
		t.Fatalf("error = %v, want the internal store refused", err)
	}
	if len(rec.events) != 1 || rec.events[0].Outcome != OutcomeDenied || rec.events[0].Credential != "internal/webhook" {
		t.Fatalf("events = %+v", rec.events)
	}
}

func TestStageEnvDeniesAStoreTheRepoDoesNotName(t *testing.T) {
	rec := &recorder{}
	r := newTestResolver(t, rec)
	_, err := r.StageEnv(Consumer{Repo: "repo-b"}, []string{"team/artifactory-publish"})
	if err == nil || !strings.Contains(err.Error(), "credential_stores") {
		t.Fatalf("error = %v, want a pointer to the repo's credential_stores", err)
	}
	if len(rec.events) != 1 || rec.events[0].Outcome != OutcomeDenied {
		t.Fatalf("events = %+v", rec.events)
	}
}

func TestStageEnvFailsAsAWholeAndNeverLeaksValuesInErrorsOrEvents(t *testing.T) {
	rec := &recorder{}
	r := newTestResolver(t, rec)
	_, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{"team/artifactory-publish", "team/missing"})
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("error = %v", err)
	}
	for _, e := range rec.events {
		text := fmt.Sprintf("%+v", e)
		if strings.Contains(text, "s3cret-pw") || strings.Contains(text, "alice") {
			t.Fatalf("event leaks a value: %s", text)
		}
	}
	if _, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{"team/kube"}); err == nil {
		t.Fatal("file credential injected into a stage")
	}
	for _, bad := range []string{"artifactory-publish", "nope/x", "team/", "a/b/c"} {
		if _, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{bad}); err == nil {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestStageEnvRejectsClashingVariables(t *testing.T) {
	cfg := Config{
		Stores: []StoreDefinition{
			{Name: "one", Type: StoreBuiltin, Use: UsePipelines, Credentials: map[string]Credential{"a": {Type: TypeToken, Env: map[string]string{FieldToken: "TOKEN"}}}},
			{Name: "two", Type: StoreBuiltin, Use: UsePipelines, Credentials: map[string]Credential{"a": {Type: TypeToken, Env: map[string]string{FieldToken: "TOKEN"}}}},
		},
		RepoStores: func(string) []string { return []string{"one", "two"} },
	}
	r, err := NewResolver(cfg, func(StoreDefinition) (SecretProvider, error) { return fakeProvider{"a/token": "1"}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StageEnv(Consumer{Repo: "r"}, []string{"one/a", "two/a"}); err == nil {
		t.Fatal("two credentials injected the same variable")
	}
	// The same id in two stores is fine when they inject different names.
	cfg.Stores[1].Credentials["a"] = Credential{Type: TypeToken, Env: map[string]string{FieldToken: "OTHER"}}
	r, _ = NewResolver(cfg, func(StoreDefinition) (SecretProvider, error) { return fakeProvider{"a/token": "1"}, nil }, nil)
	if env, err := r.StageEnv(Consumer{Repo: "r"}, []string{"one/a", "two/a"}); err != nil || len(env) != 2 {
		t.Fatalf("env = %v, %v", env, err)
	}
}

func TestInternalNeedsAnInternalStoreAndTheRightType(t *testing.T) {
	r := newTestResolver(t, nil)
	values, err := r.Internal("webhook", Ref{"internal", "webhook"}, TypeToken)
	if err != nil || values[FieldToken] != "hook-secret" {
		t.Fatalf("Internal = %v, %v", values, err)
	}
	if _, err := r.Internal("webhook", Ref{"internal", "webhook"}, TypeBasic); err == nil {
		t.Fatal("wrong type accepted")
	}
	if _, err := r.Internal("webhook", Ref{"internal", "absent"}, TypeToken); err == nil {
		t.Fatal("undeclared credential accepted")
	}
	if _, err := r.Internal("webhook", Ref{"nope", "webhook"}, TypeToken); err == nil {
		t.Fatal("undefined store accepted")
	}
	if _, err := r.Internal("git-read", Ref{"team", "artifactory-publish"}, TypeBasic); err == nil || !strings.Contains(err.Error(), "internal store") {
		t.Fatalf("a controller flow read a pipeline store: %v", err)
	}
}

func TestStoreValidation(t *testing.T) {
	cred := map[string]Credential{"x": {Type: TypeToken, Refs: map[string]string{FieldToken: "VAR"}}}
	cases := map[string]StoreDefinition{
		"no type":           {Name: "s", Use: UseInternal},
		"unknown type":      {Name: "s", Type: "cyberark", Use: UseInternal},
		"no use":            {Name: "s", Type: StoreEnv},
		"bad use":           {Name: "s", Type: StoreEnv, Use: "everyone", Credentials: cred},
		"bad name":          {Name: "a/b", Type: StoreEnv, Use: UseInternal},
		"key on env":        {Name: "s", Type: StoreEnv, Use: UseInternal, Key: &KeyConfig{Env: "K"}},
		"empty key":         {Name: "s", Type: StoreBuiltin, Use: UseInternal, Key: &KeyConfig{}},
		"unknown cred type": {Name: "s", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{"x": {Type: "pem"}}},
		"bad field":         {Name: "s", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{"x": {Type: TypeToken, Env: map[string]string{"password": "P"}}}},
		"env store no ref":  {Name: "s", Type: StoreEnv, Use: UseInternal, Credentials: map[string]Credential{"x": {Type: TypeToken}}},
		"builtin refs":      {Name: "s", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{"x": {Type: TypeToken, Refs: map[string]string{FieldToken: "k"}}}},
		"bad id":            {Name: "s", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{"a/b": {Type: TypeToken}}},
	}
	for name, def := range cases {
		if _, err := NewResolver(Config{Stores: []StoreDefinition{def}}, nil, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	dup := StoreDefinition{Name: "s", Type: StoreBuiltin, Use: UseInternal}
	if _, err := NewResolver(Config{Stores: []StoreDefinition{dup, dup}}, nil, nil); err == nil {
		t.Error("a store defined twice was accepted")
	}
	good := StoreDefinition{Name: "s", Type: StoreEnv, Use: UseInternal, Credentials: cred}
	if _, err := NewResolver(Config{Stores: []StoreDefinition{good}}, nil, nil); err != nil {
		t.Errorf("a valid store was rejected: %v", err)
	}
}

func TestEnvStoreReadsTheVariableTheCredentialNames(t *testing.T) {
	t.Setenv("MY_TOKEN", "tok")
	cfg := Config{Stores: []StoreDefinition{{Name: "e", Type: StoreEnv, Use: UseInternal,
		Credentials: map[string]Credential{"t": {Type: TypeToken, Refs: map[string]string{FieldToken: "MY_TOKEN"}}}}}}
	r, err := NewResolver(cfg, func(StoreDefinition) (SecretProvider, error) { return Environment{}, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := r.Internal("x", Ref{"e", "t"}, TypeToken); err != nil || v[FieldToken] != "tok" {
		t.Fatalf("Internal = %v, %v", v, err)
	}
}

func envStore(use Use, prefix string, creds map[string]Credential) StoreDefinition {
	return StoreDefinition{Name: "e", Type: StoreEnv, Use: use, Prefix: prefix, Credentials: creds}
}

func TestEnvStorePrefixDerivesTheVariablesItReads(t *testing.T) {
	creds := map[string]Credential{
		"deploy-token": {Type: TypeToken},
		"artifactory":  {Type: TypeBasic},
		"legacy":       {Type: TypeToken, Refs: map[string]string{FieldToken: "OLD_KEY"}, Env: map[string]string{FieldToken: "DEPLOY_KEY"}},
	}
	ci := envStore(UsePipelines, "CI_", creds)
	internal := envStore(UseInternal, "CTL_", creds)
	for _, tc := range []struct {
		store      StoreDefinition
		id, field  string
		wantSource string
		wantInject string
	}{
		// A token is just the id, in the source and as it is injected.
		{ci, "deploy-token", FieldToken, product.EnvCredentialNamespace + "CI_DEPLOY_TOKEN", "DEPLOY_TOKEN"},
		{ci, "artifactory", "username", product.EnvCredentialNamespace + "CI_ARTIFACTORY_USERNAME", "ARTIFACTORY_USERNAME"},
		// An explicit ref is prefixed too, and an env override only changes what the stage receives.
		{ci, "legacy", FieldToken, product.EnvCredentialNamespace + "CI_OLD_KEY", "DEPLOY_KEY"},
		// An internal store reads <prefix><name>, outside the namespace.
		{internal, "deploy-token", FieldToken, "CTL_DEPLOY_TOKEN", "DEPLOY_TOKEN"},
	} {
		c, _ := tc.store.Declared(tc.id)
		if got := tc.store.RefFor(c, tc.field); got != tc.wantSource {
			t.Errorf("%s %s/%s reads %q, want %q", tc.store.Use, tc.id, tc.field, got, tc.wantSource)
		}
		if got := c.EnvName(tc.field); got != tc.wantInject {
			t.Errorf("%s/%s is injected as %q, want %q", tc.id, tc.field, got, tc.wantInject)
		}
	}
	if err := ci.Validate(); err != nil {
		t.Fatal(err)
	}
}

// A pipelines env store can only read inside the credential namespace, whatever
// its prefix, ids and refs say, so no spelling reaches the tool's own variables.
func TestPipelineEnvStoreCannotReadOutsideTheCredentialNamespace(t *testing.T) {
	attempts := map[string]StoreDefinition{
		"short prefix plus a long id": envStore(UsePipelines, "C", map[string]Credential{"icd-master-key": {Type: TypeToken}}),
		"the tool's prefix":           envStore(UsePipelines, product.EnvPrefix+"MASTER_", map[string]Credential{"key": {Type: TypeToken}}),
		"a ref naming the key":        envStore(UsePipelines, product.EnvPrefix, map[string]Credential{"x": {Type: TypeToken, Refs: map[string]string{FieldToken: "MASTER_KEY"}}}),
		"an unrelated variable":       envStore(UsePipelines, "AWS_", map[string]Credential{"x": {Type: TypeToken, Refs: map[string]string{FieldToken: "SECRET_ACCESS_KEY"}}}),
	}
	for name, store := range attempts {
		if err := store.Validate(); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		for id, c := range store.Credentials {
			c.ID = id
			fields, _ := c.Type.Fields()
			for _, field := range fields {
				source := store.RefFor(c, field)
				if !strings.HasPrefix(source, product.EnvCredentialNamespace) {
					t.Errorf("%s: reads %q, outside %s", name, source, product.EnvCredentialNamespace)
				}
				if source == product.EnvMasterKey || source == product.EnvMasterKeyFile || source == product.EnvAuthToken {
					t.Errorf("%s: reads %q", name, source)
				}
			}
		}
	}
}

func TestEnvStorePrefixValidation(t *testing.T) {
	token := map[string]Credential{"t": {Type: TypeToken}}
	for name, store := range map[string]StoreDefinition{
		"pipelines store without a prefix": envStore(UsePipelines, "", token),
		"a prefix with a bad character":    envStore(UseInternal, "A-", token),
		"internal, no prefix, no ref":      envStore(UseInternal, "", token),
		"a prefix on a builtin store":      {Name: "b", Type: StoreBuiltin, Use: UseInternal, Prefix: "X_"},
		"builtin key inside the namespace": {Name: "b", Type: StoreBuiltin, Use: UseInternal, Key: &KeyConfig{Env: product.EnvCredentialNamespace + "KEY"}},
	} {
		if err := store.Validate(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := envStore(UseInternal, "", map[string]Credential{"t": {Type: TypeToken, Refs: map[string]string{FieldToken: "WHOLE_NAME"}}}).Validate(); err != nil {
		t.Errorf("an internal store with explicit refs and no prefix: %v", err)
	}
}

func TestLiveRereadsTheConfigurationOnEveryCall(t *testing.T) {
	cfg := Config{}
	live := Live{
		Config:   func() (Config, error) { return cfg, nil },
		Provider: func(StoreDefinition) (SecretProvider, error) { return fakeProvider{"webhook/token": "v1"}, nil },
	}
	ref := Ref{"internal", "webhook"}
	if _, err := live.Internal("webhook", ref, TypeToken); err == nil {
		t.Fatal("resolved a credential that is not defined yet")
	}
	cfg = testConfig()
	if v, err := live.Internal("webhook", ref, TypeToken); err != nil || v[FieldToken] != "v1" {
		t.Fatalf("after the control repo changed: %v, %v", v, err)
	}
	live.Config = func() (Config, error) { return Config{}, fmt.Errorf("unreadable") }
	if _, err := live.StageEnv(Consumer{Repo: "r"}, []string{"team/webhook"}); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("configuration read failure = %v", err)
	}
}

func TestSignerEnvReadsOnlyInternalStores(t *testing.T) {
	stores := []StoreDefinition{
		{Name: "signing", Type: StoreBuiltin, Use: UseInternal, Credentials: map[string]Credential{"service": {Type: TypeToken}}},
		{Name: "team", Type: StoreBuiltin, Use: UsePipelines, Credentials: map[string]Credential{"service": {Type: TypeToken}}},
	}
	events := &recorder{}
	resolver, err := NewResolver(Config{Stores: stores, RepoStores: func(string) []string { return []string{"team"} }},
		func(StoreDefinition) (SecretProvider, error) { return fakeProvider{"service/token": "value"}, nil }, events)
	if err != nil {
		t.Fatal(err)
	}
	consumer := Consumer{Repo: "https://github.com/acme/tool", Stage: "signed"}
	if env, err := resolver.SignerEnv(consumer, []string{"signing/service"}); err != nil || env["SERVICE"] != "value" {
		t.Fatalf("env = %v, %v", env, err)
	}
	if env, err := resolver.SignerEnv(consumer, []string{"signing/service", "team/service"}); err == nil || env != nil {
		t.Fatalf("a pipeline store: %v, %v", env, err)
	}
	if last := events.events[len(events.events)-1]; last.Outcome != OutcomeDenied || last.Consumer.Stage != "signed" {
		t.Errorf("last audit event = %+v", last)
	}
}
