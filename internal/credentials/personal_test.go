package credentials

import (
	"errors"
	"maps"
	"os"
	"strings"
	"testing"

	"app/internal/product"
)

func TestPersonalCredentials(t *testing.T) {
	const variable = product.EnvCredentialNamespace + "TEAM_NPM_TOKEN"
	environment := map[string]string{}
	lookup := func(name string) (string, bool) { value, ok := environment[name]; return value, ok }
	dir := t.TempDir()
	events := &recorder{}
	personal := Personal{Lookup: lookup, Recorder: events,
		Saved: OpenStore(dir, "git-1", KeySource{KeyFile: dir + "/master.key", Strict: true, Lookup: lookup})}
	check := func(what string, want map[string]string) {
		t.Helper()
		got, err := personal.StageEnv(Consumer{Repo: "r", Stage: "s"}, []string{"team/npm-token"})
		if want == nil {
			if !errors.Is(err, ErrNotSet) {
				t.Errorf("%s: %v, want it not to be set", what, err)
			}
			return
		}
		if err != nil || !maps.Equal(got, want) {
			t.Errorf("%s: %v, %v; want %v", what, got, err, want)
		}
	}
	// Anything outside the credential namespace stays out of reach.
	environment["TEAM_NPM_TOKEN"] = "outside"
	check("nothing set", nil)
	if err := personal.Save("team/npm-token", TypeToken, map[string]string{FieldToken: "saved"}); err != nil {
		t.Fatal(err)
	}
	check("a saved token", map[string]string{"NPM_TOKEN": "saved"})
	environment[variable] = "given"
	check("a variable wins", map[string]string{"NPM_TOKEN": "given"})
	delete(environment, variable)
	environment[variable+"_USERNAME"] = "someone"
	check("half a login", nil)
	environment[variable+"_PASSWORD"] = "hunter2"
	check("a login in variables", map[string]string{"NPM_TOKEN_USERNAME": "someone", "NPM_TOKEN_PASSWORD": "hunter2"})
	clear(environment)
	if err := personal.Save("team/npm-token", TypeBasic, map[string]string{FieldUsername: "me", FieldPassword: "secret"}); err != nil {
		t.Fatal(err)
	}
	check("a saved login replaces the token", map[string]string{"NPM_TOKEN_USERNAME": "me", "NPM_TOKEN_PASSWORD": "secret"})

	other := personal
	other.Saved = OpenStore(dir, "git-2", KeySource{KeyFile: dir + "/master.key", Strict: true, Lookup: lookup})
	if _, _, err := other.Find("team/npm-token"); !errors.Is(err, ErrNotSet) {
		t.Errorf("another repository found the credential: %v", err)
	}
	data, err := os.ReadFile(personal.Saved.storePath())
	if err != nil || strings.Contains(string(data), "secret") {
		t.Errorf("the saved value is readable (%v)", err)
	}
	if len(events.events) == 0 {
		t.Error("nothing was recorded for the audit")
	}
	if _, err := personal.StageEnv(Consumer{}, []string{"no-slash"}); err == nil {
		t.Error("a malformed name was accepted")
	}
}
