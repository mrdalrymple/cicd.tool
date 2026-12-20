package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/credentials"
)

func secretSettings() fakeSettings {
	return fakeSettings{cfg: credentials.Config{Stores: []credentials.StoreDefinition{
		internalStore("internal", map[string]credentials.Credential{"webhook": {Type: credentials.TypeToken}}),
		pipelineStore("team", map[string]credentials.Credential{
			"artifactory": {Type: credentials.TypeBasic},
			"pub":         {Type: credentials.TypeToken},
		}),
		{Name: "vars", Type: credentials.StoreEnv, Use: credentials.UsePipelines, Credentials: map[string]credentials.Credential{
			"deploy": {Type: credentials.TypeToken, Refs: map[string]string{"token": "DEPLOY_TOKEN"}},
		}},
	}}}
}

func runSecretCmd(t *testing.T, workspace, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := secretCommand(args, workspace, secretSettings(), strings.NewReader(stdin), &out, func(string) (string, bool) { return "", false })
	return out.String(), err
}

func TestSecretSetListDeleteNeverPrintValues(t *testing.T) {
	ws := t.TempDir()
	if out, err := runSecretCmd(t, ws, "hunter2-value\n", "set", "team/artifactory/password"); err != nil || strings.Contains(out, "hunter2") {
		t.Fatalf("set = %q, %v", out, err)
	}
	if _, err := runSecretCmd(t, ws, "tok\n", "set", "internal/webhook"); err != nil {
		t.Fatal(err)
	}
	out, err := runSecretCmd(t, ws, "", "list")
	for _, want := range []string{
		"team/artifactory/password  set", "team/artifactory/username  not set",
		"internal/webhook/token  set", "team/pub/token  not set",
	} {
		if err != nil || !strings.Contains(out, want) {
			t.Fatalf("list lacks %q: %q, %v", want, out, err)
		}
	}
	if strings.Contains(out, "vars/") || strings.Contains(out, "hunter2") {
		t.Fatalf("list shows an env store or leaked a value: %q", out)
	}
	if raw, _ := os.ReadFile(filepath.Join(ws, "credentials-team.json")); len(raw) == 0 || strings.Contains(string(raw), "hunter2") {
		t.Fatal("the team store file is missing or holds the value in plaintext")
	}
	if _, err := os.Stat(filepath.Join(ws, "credentials-internal.json")); err != nil {
		t.Fatalf("the internal store should be its own file: %v", err)
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "internal/webhook"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "internal/webhook"); err == nil {
		t.Fatal("deleting an unset value succeeded")
	}
}

func TestSecretOnlyTouchesWhatTheControlRepoDeclares(t *testing.T) {
	ws := t.TempDir()
	for name, args := range map[string][]string{
		"no store":              {"set", "pub"},
		"undefined store":       {"set", "nope/pub"},
		"undeclared credential": {"set", "team/nope"},
		"basic without a field": {"set", "team/artifactory"},
		"wrong field":           {"set", "team/pub/password"},
		"env store":             {"set", "vars/deploy"},
		"empty field":           {"set", "team/pub/"},
		"too many parts":        {"set", "team/pub/token/x"},
		"unknown subcommand":    {"bogus"},
	} {
		if _, err := runSecretCmd(t, ws, "x\n", args...); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := runSecretCmd(t, ws, "\n", "set", "team/pub"); err == nil {
		t.Error("an empty value was accepted")
	}
	if entries, _ := os.ReadDir(ws); len(entries) != 0 {
		t.Errorf("rejected commands created files: %v", entries)
	}
}

func TestSecretSetAndDeleteRecordChangeEventsWithoutTheValue(t *testing.T) {
	ws := t.TempDir()
	if _, err := runSecretCmd(t, ws, "never-in-audit\n", "set", "team/pub"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "team/pub"); err != nil {
		t.Fatal(err)
	}
	db, _, err := openStore(ws)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	events, err := db.CredentialEvents(context.Background(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 2 || events[1].Credential != "team/pub" || events[1].Outcome != "set" || events[0].Outcome != "deleted" {
		t.Fatalf("events = %+v", events)
	}
	for _, event := range events {
		if strings.Contains(fmt.Sprintf("%+v", event), "never-in-audit") {
			t.Fatalf("an audit event holds the value: %+v", event)
		}
	}
}
