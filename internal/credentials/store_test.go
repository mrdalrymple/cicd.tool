package credentials

import (
	"encoding/base64"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func testSource(env map[string]string) KeySource {
	return KeySource{
		EnvKey: "TEST_MASTER_KEY", EnvKeyFile: "TEST_MASTER_KEY_FILE",
		Lookup: func(k string) (string, bool) { v, ok := env[k]; return v, ok },
	}
}

func TestStoreRoundTripEncryptsAtRest(t *testing.T) {
	dir := t.TempDir()
	s := OpenStore(dir, "t", testSource(nil))
	if err := s.Set("artifactory/password", "plain-secret-value"); err != nil {
		t.Fatal(err)
	}
	got, err := s.Resolve("artifactory/password")
	if err != nil || got != "plain-secret-value" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	raw, _ := os.ReadFile(s.storePath())
	if strings.Contains(string(raw), "plain-secret-value") {
		t.Fatal("store file holds the value in plaintext")
	}
	if _, err := os.Stat(filepath.Join(dir, keyFile)); err != nil {
		t.Fatalf("key file was not generated: %v", err)
	}
	refs, _ := s.Refs()
	if len(refs) != 1 || refs[0] != "artifactory/password" {
		t.Fatalf("Refs = %v", refs)
	}
}

func TestStoreReadNeverCreatesKeyOrStore(t *testing.T) {
	dir := t.TempDir()
	s := OpenStore(dir, "t", testSource(nil))
	if _, err := s.Resolve("x"); !errors.Is(err, ErrNotSet) {
		t.Fatalf("error = %v, want ErrNotSet", err)
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 0 {
		t.Fatalf("reading created files: %v", entries)
	}
}

func TestStoreRefusesNewKeyOverExistingStore(t *testing.T) {
	dir := t.TempDir()
	s := OpenStore(dir, "t", testSource(nil))
	if err := s.Set("a", "1"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(dir, keyFile)); err != nil {
		t.Fatal(err)
	}
	if err := s.Set("b", "2"); err == nil || !strings.Contains(err.Error(), "cannot be recovered") {
		t.Fatalf("Set without key = %v", err)
	}
	if _, err := s.Resolve("a"); err == nil || !strings.Contains(err.Error(), "cannot be recovered") {
		t.Fatalf("Resolve without key = %v", err)
	}
	if _, err := os.Stat(filepath.Join(dir, keyFile)); err == nil {
		t.Fatal("a new key was generated over an existing store")
	}
}

func TestStoreUsesEnvironmentKeyAndDetectsWrongKey(t *testing.T) {
	dir := t.TempDir()
	key := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", keyBytes)))
	s := OpenStore(dir, "t", testSource(map[string]string{"TEST_MASTER_KEY": key}))
	if err := s.Set("a", "1"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, keyFile)); err == nil {
		t.Fatal("a key file was written although a key was supplied")
	}
	other := base64.StdEncoding.EncodeToString([]byte(strings.Repeat("z", keyBytes)))
	wrong := OpenStore(dir, "t", testSource(map[string]string{"TEST_MASTER_KEY": other}))
	if _, err := wrong.Resolve("a"); err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Fatalf("wrong key = %v", err)
	}
	bad := OpenStore(dir, "t", testSource(map[string]string{"TEST_MASTER_KEY": "short"}))
	if _, err := bad.Resolve("a"); err == nil {
		t.Fatal("malformed key accepted")
	}
}

func TestStoreBindsEntriesToTheirReference(t *testing.T) {
	dir := t.TempDir()
	s := OpenStore(dir, "t", testSource(nil))
	_ = s.Set("a", "value-a")
	_ = s.Set("b", "value-b")
	doc, _, _ := s.readDoc()
	doc.Entries["a"] = doc.Entries["b"]
	if err := s.writeDoc(doc); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Resolve("a"); err == nil {
		t.Fatal("an entry swapped under another reference decrypted")
	}
}

func TestStoreDeleteAndEmptyValues(t *testing.T) {
	s := OpenStore(t.TempDir(), "t", testSource(nil))
	if err := s.Set("a", ""); err == nil {
		t.Fatal("empty value stored")
	}
	_ = s.Set("a", "1")
	if err := s.Delete("a"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete("a"); !errors.Is(err, ErrNotSet) {
		t.Fatalf("second delete = %v", err)
	}
}

func TestBuiltinStoreWorksThroughResolver(t *testing.T) {
	s := OpenStore(t.TempDir(), "team", testSource(nil))
	_ = s.Set("tok/token", "built-in-value")
	r, err := NewResolver(Config{
		Stores:     []StoreDefinition{{Name: "team", Type: StoreBuiltin, Use: UsePipelines, Credentials: map[string]Credential{"tok": {Type: TypeToken}}}},
		RepoStores: func(string) []string { return []string{"team"} },
	}, func(StoreDefinition) (SecretProvider, error) { return s, nil }, nil)
	if err != nil {
		t.Fatal(err)
	}
	env, err := r.StageEnv(Consumer{Repo: "r"}, []string{"team/tok"})
	if err != nil || env["TOK_TOKEN"] != "built-in-value" {
		t.Fatalf("StageEnv = %v, %v", env, err)
	}
}

func TestEachStoreHasItsOwnFileAndMayHaveItsOwnKey(t *testing.T) {
	dir := t.TempDir()
	a := OpenStore(dir, "a", testSource(nil))
	b := OpenStore(dir, "b", testSource(nil))
	_ = a.Set("x/token", "in-a")
	if _, err := b.Resolve("x/token"); !errors.Is(err, ErrNotSet) {
		t.Fatalf("a value set in store a is visible in store b: %v", err)
	}
	if a.storePath() == b.storePath() {
		t.Fatal("stores share a file")
	}

	// A store with its own key never reads or creates the shared master.key.
	own := OpenStore(dir, "own", KeySource{KeyFile: filepath.Join(dir, "own.key"), Strict: true, Lookup: testSource(nil).Lookup})
	if err := own.Set("x/token", "own-secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(dir, "own.key")); err != nil {
		t.Fatalf("the store's own key file was not created: %v", err)
	}
	if got, err := own.Resolve("x/token"); err != nil || got != "own-secret" {
		t.Fatalf("Resolve = %q, %v", got, err)
	}
	// With only an env key that is unset, there is nowhere to put a key.
	envOnly := OpenStore(t.TempDir(), "envonly", KeySource{EnvKey: "OWN_KEY", Strict: true, Lookup: testSource(nil).Lookup})
	if err := envOnly.Set("x/token", "v"); err == nil || !strings.Contains(err.Error(), "its own key") {
		t.Fatalf("Set without the store's key = %v", err)
	}
}
