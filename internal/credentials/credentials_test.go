package credentials

import (
	"fmt"
	"strings"
	"testing"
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
