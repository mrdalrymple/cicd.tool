package cli

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func runSecretCmd(t *testing.T, workspace, stdin string, args ...string) (string, error) {
	t.Helper()
	var out bytes.Buffer
	err := Run(append([]string{"-w", workspace, "secret"}, args...), strings.NewReader(stdin), &out, func(string) (string, bool) { return "", false })
	return out.String(), err
}

func TestSecretSetListDeleteNeverPrintValues(t *testing.T) {
	ws := t.TempDir()
	if out, err := runSecretCmd(t, ws, "hunter2-value\n", "set", "artifactory/password"); err != nil || strings.Contains(out, "hunter2") {
		t.Fatalf("set = %q, %v", out, err)
	}
	if _, err := runSecretCmd(t, ws, "tok\n", "set", "webhook"); err != nil {
		t.Fatal(err)
	}
	out, err := runSecretCmd(t, ws, "", "list")
	if err != nil || !strings.Contains(out, "artifactory/password  set") || !strings.Contains(out, "webhook/token  set") {
		t.Fatalf("list = %q, %v", out, err)
	}
	if strings.Contains(out, "hunter2") || strings.Contains(out, "tok\n") {
		t.Fatalf("list leaked a value: %q", out)
	}
	raw, _ := os.ReadFile(filepath.Join(ws, "credentials.json"))
	if strings.Contains(string(raw), "hunter2") {
		t.Fatal("value is in the store file in plaintext")
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "webhook"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "webhook"); err == nil {
		t.Fatal("deleting an unset value succeeded")
	}
}

func TestSecretRejectsEmptyValueAndBadReference(t *testing.T) {
	ws := t.TempDir()
	if _, err := runSecretCmd(t, ws, "\n", "set", "a"); err == nil {
		t.Fatal("empty value accepted")
	}
	if _, err := runSecretCmd(t, ws, "x", "set", "a/"); err == nil {
		t.Fatal("empty field accepted")
	}
	if _, err := runSecretCmd(t, ws, "x", "bogus"); err == nil {
		t.Fatal("unknown subcommand accepted")
	}
}

func TestSecretSetAndDeleteRecordChangeEventsWithoutTheValue(t *testing.T) {
	ws := t.TempDir()
	if _, err := runSecretCmd(t, ws, "never-in-audit\n", "set", "pub/token"); err != nil {
		t.Fatal(err)
	}
	if _, err := runSecretCmd(t, ws, "", "delete", "pub/token"); err != nil {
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
	if len(events) != 2 || events[1].Credential != "pub" || events[1].Outcome != "set" || events[0].Outcome != "deleted" {
		t.Fatalf("events = %+v", events)
	}
	for _, event := range events {
		if strings.Contains(fmt.Sprintf("%+v", event), "never-in-audit") {
			t.Fatalf("an audit event holds the value: %+v", event)
		}
	}
}
