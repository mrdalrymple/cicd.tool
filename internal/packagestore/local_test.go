package packagestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

const (
	commitA = "aaaaaaaa11111111111111111111111111111111"
	commitB = "aaaaaaaa22222222222222222222222222222222"
)

func source(t *testing.T, content string) string {
	t.Helper()
	directory := t.TempDir()
	if err := os.MkdirAll(filepath.Join(directory, "linux"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "linux", "lib.a"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return directory
}

func newStore(t *testing.T) Local {
	t.Helper()
	clock := time.Unix(0, 0)
	return Local{Root: t.TempDir(), Now: func() time.Time { clock = clock.Add(time.Second); return clock }}
}

func publish(t *testing.T, store Local, commit, content string) Entry {
	t.Helper()
	entry, err := store.Publish(context.Background(), Publication{
		Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: commit, RunID: "run", Source: source(t, content),
	})
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestPublishIsAddressedByContentAndCommit(t *testing.T) {
	store := newStore(t)
	first := publish(t, store, commitA, "one")
	again := publish(t, store, commitA, "one")
	if again.Name != first.Name || !again.PublishedAt.Equal(first.PublishedAt) {
		t.Fatalf("republish = %s at %v, want unchanged %s at %v", again.Name, again.PublishedAt, first.Name, first.PublishedAt)
	}
	other := publish(t, store, commitB, "one")
	if other.Digest != first.Digest || other.Name == first.Name {
		t.Fatalf("same content from another commit = %s %s, want equal digest and a new entry", other.Name, other.Digest)
	}
	if !strings.HasPrefix(first.Name, commitA[:12]+"-") {
		t.Fatalf("entry %q does not show the commit", first.Name)
	}
	if data, err := os.ReadFile(filepath.Join(first.Dir, "linux", "lib.a")); err != nil || string(data) != "one" {
		t.Fatalf("stored file = %q, %v", data, err)
	}
	digest, _, err := Digest(first.Dir)
	if err != nil || digest != first.Digest {
		t.Fatalf("stored digest = %q, %v, want %q", digest, err, first.Digest)
	}
}

func TestResolveByLabelCommitAndDigest(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	older := publish(t, store, commitA, "one")
	newer := publish(t, store, commitA, "two")
	other := publish(t, store, commitB, "three")

	if _, err := store.Resolve(ctx, "acme/lib", "1.0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown label error = %v", err)
	}
	for _, label := range []string{"1.0", "1.0"} {
		if err := store.SetLabel(ctx, "acme/lib", label, older.Name); err != nil {
			t.Fatal(err)
		}
	}
	for selector, want := range map[string]string{
		"1.0":               older.Name,
		"commit:" + commitA: newer.Name,
		"commit:aaaaaaaa2":  other.Name,
		older.Digest:        older.Name,
	} {
		got, err := store.Resolve(ctx, "acme/lib", selector)
		if err != nil || got.Name != want {
			t.Errorf("Resolve(%q) = %q, %v, want %q", selector, got.Name, err, want)
		}
	}
	if err := store.SetLabel(ctx, "acme/lib", "1.0", newer.Name); err != nil {
		t.Fatal(err)
	}
	if got, err := store.Resolve(ctx, "acme/lib", "1.0"); err != nil || got.Name != newer.Name {
		t.Fatalf("moved label = %q, %v", got.Name, err)
	}
	if _, err := store.Resolve(ctx, "acme/lib", "commit:aaaaaaaa"); err == nil || errors.Is(err, ErrNotFound) {
		t.Fatalf("ambiguous commit prefix error = %v", err)
	}
	if _, err := store.Resolve(ctx, "acme/none", "1.0"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown package error = %v", err)
	}
	packages, err := store.List(ctx)
	if err != nil || len(packages) != 1 || len(packages[0].Entries) != 3 || packages[0].Labels["1.0"] != newer.Name {
		t.Fatalf("List = %#v, %v", packages, err)
	}
}

func TestOnlyTheOwnerPublishesUntilTransferred(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	if err := store.Claim(ctx, "acme/lib", "https://user:token@Example.com/acme/lib.git"); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(store.Root, "acme", "lib", "owner.json"))
	if err != nil || strings.Contains(string(data), "token") {
		t.Fatalf("owner record = %s, %v; must not hold credentials", data, err)
	}
	if err := store.Claim(ctx, "acme/lib", "https://example.com/acme/lib"); err != nil {
		t.Fatalf("same repository rejected: %v", err)
	}
	const moved = "https://example.com/acme/moved"
	if err := store.Claim(ctx, "acme/lib", moved); err == nil {
		t.Fatal("another repository claimed an owned package")
	}
	if err := store.Transfer(ctx, "acme/lib", moved); err != nil {
		t.Fatal(err)
	}
	if err := store.Claim(ctx, "acme/lib", moved); err != nil {
		t.Fatalf("new owner rejected: %v", err)
	}
	if err := store.Transfer(ctx, "acme/none", moved); !errors.Is(err, ErrNotFound) {
		t.Fatalf("transfer of unknown package = %v", err)
	}
}

func TestNamesCannotEscapeTheStore(t *testing.T) {
	store := newStore(t)
	for _, name := range []string{"lib", "../lib", "acme/..", "Acme/lib", "acme/lib/x", "acme/con", ""} {
		if err := store.Claim(context.Background(), name, "https://example.com/a"); err == nil {
			t.Errorf("Claim(%q) succeeded", name)
		}
	}
}
