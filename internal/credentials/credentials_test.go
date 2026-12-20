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

func newTestResolver(t *testing.T, rec Recorder) *Resolver {
	t.Helper()
	r, err := NewResolver(
		map[string]SecretProvider{"fake": fakeProvider{
			"artifactory-publish/username": "alice",
			"artifactory-publish/password": "s3cret-pw",
			"webhook/token":                "hook-secret",
		}},
		[]Definition{
			{Name: "artifactory-publish", Type: TypeBasic, Provider: "fake", Allowed: []string{"repo-a"}},
			{Name: "webhook", Type: TypeToken, Provider: "fake"},
			{Name: "kube", Type: TypeFile, Provider: "fake", Allowed: []string{"repo-a"}},
		},
		rec,
	)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestStageEnvInjectsDeclaredCredentialForAllowedRepo(t *testing.T) {
	r := newTestResolver(t, nil)
	env, err := r.StageEnv(Consumer{Repo: "repo-a", Stage: "publish"}, []string{"artifactory-publish"})
	if err != nil {
		t.Fatal(err)
	}
	if env["ARTIFACTORY_PUBLISH_USERNAME"] != "alice" || env["ARTIFACTORY_PUBLISH_PASSWORD"] != "s3cret-pw" || len(env) != 2 {
		t.Fatalf("env = %v", env)
	}
}

func TestStageEnvDeniesByDefaultAndRecordsDenial(t *testing.T) {
	rec := &recorder{}
	r := newTestResolver(t, rec)
	for _, name := range []string{"artifactory-publish", "webhook"} {
		consumer := Consumer{Repo: "repo-b", Pipeline: "p"}
		if _, err := r.StageEnv(consumer, []string{name}); err == nil {
			t.Fatalf("repo-b got %s", name)
		}
	}
	if len(rec.events) != 2 || rec.events[0].Outcome != OutcomeDenied || rec.events[1].Outcome != OutcomeDenied {
		t.Fatalf("events = %+v", rec.events)
	}
}

func TestStageEnvFailsAsAWholeAndNeverLeaksValuesInErrorsOrEvents(t *testing.T) {
	rec := &recorder{}
	r := newTestResolver(t, rec)
	_, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{"artifactory-publish", "missing"})
	if err == nil || !strings.Contains(err.Error(), "missing") {
		t.Fatalf("error = %v", err)
	}
	for _, e := range rec.events {
		text := fmt.Sprintf("%+v", e)
		if strings.Contains(text, "s3cret-pw") || strings.Contains(text, "alice") {
			t.Fatalf("event leaks a value: %s", text)
		}
	}
	if _, err := r.StageEnv(Consumer{Repo: "repo-a"}, []string{"kube"}); err == nil {
		t.Fatal("file credential injected into a stage")
	}
}

func TestStageEnvRejectsClashingVariables(t *testing.T) {
	r, err := NewResolver(
		map[string]SecretProvider{"fake": fakeProvider{"a/token": "1", "b/token": "2"}},
		[]Definition{
			{Name: "a", Type: TypeToken, Provider: "fake", Allowed: []string{"r"}, Env: map[string]string{FieldToken: "TOKEN"}},
			{Name: "b", Type: TypeToken, Provider: "fake", Allowed: []string{"r"}, Env: map[string]string{FieldToken: "TOKEN"}},
		}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.StageEnv(Consumer{Repo: "r"}, []string{"a", "b"}); err == nil {
		t.Fatal("two credentials injected the same variable")
	}
}

func TestInternalChecksTypeAndIgnoresAllowedList(t *testing.T) {
	r := newTestResolver(t, nil)
	values, err := r.Internal("webhook", "webhook", TypeToken)
	if err != nil || values[FieldToken] != "hook-secret" {
		t.Fatalf("Internal = %v, %v", values, err)
	}
	if _, err := r.Internal("webhook", "webhook", TypeBasic); err == nil {
		t.Fatal("wrong type accepted")
	}
	if _, err := r.Internal("webhook", "absent", TypeToken); err == nil {
		t.Fatal("undefined credential accepted")
	}
}

func TestNewResolverRejectsBadDefinitions(t *testing.T) {
	providers := map[string]SecretProvider{"fake": fakeProvider{}}
	cases := map[string][]Definition{
		"unknown type":     {{Name: "x", Type: "pem", Provider: "fake"}},
		"unknown provider": {{Name: "x", Type: TypeToken, Provider: "nope"}},
		"no provider":      {{Name: "x", Type: TypeToken}},
		"bad field":        {{Name: "x", Type: TypeToken, Provider: "fake", Refs: map[string]string{"password": "p"}}},
		"duplicate":        {{Name: "x", Type: TypeToken, Provider: "fake"}, {Name: "x", Type: TypeToken, Provider: "fake"}},
	}
	for name, defs := range cases {
		if _, err := NewResolver(providers, defs, nil); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestEnvProviderRequiresExplicitRefs(t *testing.T) {
	t.Setenv("MY_TOKEN", "tok")
	good, err := NewResolver(map[string]SecretProvider{ProviderEnv: Environment{}},
		[]Definition{{Name: "t", Type: TypeToken, Provider: ProviderEnv, Refs: map[string]string{FieldToken: "MY_TOKEN"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if v, err := good.Internal("x", "t", TypeToken); err != nil || v[FieldToken] != "tok" {
		t.Fatalf("Internal = %v, %v", v, err)
	}
	bad, _ := NewResolver(map[string]SecretProvider{ProviderEnv: Environment{}},
		[]Definition{{Name: "t", Type: TypeToken, Provider: ProviderEnv}}, nil)
	if _, err := bad.Internal("x", "t", TypeToken); err == nil {
		t.Fatal("env credential without a reference resolved")
	}
}

func TestLiveRereadsDefinitionsOnEveryCall(t *testing.T) {
	defs := []Definition{}
	live := Live{
		Providers:   map[string]SecretProvider{"fake": fakeProvider{"webhook/token": "v1"}},
		Definitions: func() ([]Definition, error) { return defs, nil },
	}
	if _, err := live.Internal("webhook", "webhook", TypeToken); err == nil {
		t.Fatal("resolved a credential that is not defined yet")
	}
	defs = []Definition{{Name: "webhook", Type: TypeToken, Provider: "fake"}}
	if v, err := live.Internal("webhook", "webhook", TypeToken); err != nil || v[FieldToken] != "v1" {
		t.Fatalf("after the control repo changed: %v, %v", v, err)
	}
	live.Definitions = func() ([]Definition, error) { return nil, fmt.Errorf("unreadable") }
	if _, err := live.StageEnv(Consumer{Repo: "r"}, []string{"webhook"}); err == nil || !strings.Contains(err.Error(), "unreadable") {
		t.Fatalf("definition read failure = %v", err)
	}
}
