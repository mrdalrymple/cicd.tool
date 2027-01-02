package packagestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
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
	if err != nil || len(packages) != 1 || len(packages[0].Entries) != 3 ||
		!slices.Equal(packages[0].Labels, []Label{{Name: "1.0", Entry: newer.Name}}) {
		t.Fatalf("List = %#v, %v", packages, err)
	}
}

func TestProfilesKeepTheirOwnEntriesAndLabels(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	publishAs := func(profile, set, content string) Entry {
		t.Helper()
		var origin *Origin
		if set != OrdinaryLabels {
			origin = &Origin{Entry: "earlier"}
		}
		entry, err := store.Publish(ctx, Publication{
			Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: commitA, RunID: "run",
			Source: source(t, content), Profile: profile, LabelSet: set, Origin: origin,
		})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	// Promoting an unsigned package gives the same contents another profile.
	unsigned := publishAs("", OrdinaryLabels, "one")
	promoted := publishAs("production", "production", "one")
	signed := publishAs("preprod", OrdinaryLabels, "two")
	if unsigned.Profile != ProfileNone || promoted.Name == unsigned.Name || promoted.Digest != unsigned.Digest {
		t.Fatalf("unsigned = %+v, promoted = %+v; want separate entries with one digest", unsigned, promoted)
	}
	if want := EntryName(commitA, unsigned.Digest, ""); unsigned.Name != want {
		t.Fatalf("unsigned entry = %q, want the name used before profiles, %q", unsigned.Name, want)
	}
	if err := store.SetLabel(ctx, "acme/lib", "1.0", unsigned.Name); err != nil {
		t.Fatal(err)
	}
	if err := store.ReleaseLabel(ctx, "acme/lib", "1.0", promoted.Name); err != nil {
		t.Fatal(err)
	}
	// A package that starts being signed keeps moving the ordinary label.
	if err := store.SetLabel(ctx, "acme/lib", "1.0", signed.Name); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct{ set, selector, want string }{
		{OrdinaryLabels, "1.0", signed.Name},
		{OrdinaryLabels, "commit:" + commitA, signed.Name},
		{"production", "1.0", promoted.Name},
		{"production", "commit:" + commitA, promoted.Name},
		{"production", signed.Digest, signed.Name},
		// One digest in two sets: each finds its own.
		{OrdinaryLabels, unsigned.Digest, unsigned.Name},
		{"production", unsigned.Digest, promoted.Name},
	} {
		if got, err := store.ResolveIn(ctx, test.set, "acme/lib", test.selector); err != nil || got.Name != test.want {
			t.Errorf("ResolveIn(%q, %q) = %q, %v, want %q", test.set, test.selector, got.Name, err, test.want)
		}
	}
	if _, err := store.ResolveIn(ctx, "staging", "acme/lib", "1.0"); !errors.Is(err, ErrNotFound) {
		t.Errorf("label in an unused set = %v, want not found", err)
	}
	want := []Label{{Name: "1.0", Entry: signed.Name}, {Set: "production", Name: "1.0", Entry: promoted.Name}}
	if pkg, err := store.Load(ctx, "acme/lib"); err != nil || !slices.Equal(pkg.Labels, want) {
		t.Fatalf("labels = %+v, %v, want %+v", pkg.Labels, err, want)
	}
	for _, profile := range []string{"../x", "Production", ".hidden"} {
		if _, err := store.Publish(ctx, Publication{
			Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: commitA, Source: source(t, "x"), Profile: profile,
		}); err == nil {
			t.Errorf("published in profile %q", profile)
		}
		if _, err := store.ResolveIn(ctx, profile, "acme/lib", "1.0"); err == nil {
			t.Errorf("resolved in label set %q", profile)
		}
	}
}

func TestPackagesFromBeforeProfilesAreUnsigned(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	entry := publish(t, store, commitA, "one")
	path := filepath.Join(filepath.Dir(entry.Dir), manifestFile)
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	old := strings.Replace(string(data), `"profile": "none"`, `"unused": ""`, 1)
	if old == string(data) {
		t.Fatalf("manifest records no profile: %s", data)
	}
	if err := os.WriteFile(path, []byte(old), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := store.Resolve(ctx, "acme/lib", "commit:"+commitA)
	if err != nil || got.Profile != ProfileNone {
		t.Fatalf("earlier package = %+v, %v; want it unsigned", got.Manifest, err)
	}
	if again := publish(t, store, commitA, "one"); again.Name != entry.Name {
		t.Fatalf("republish = %q, want the earlier entry %q", again.Name, entry.Name)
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

func TestDeletingVersionsAndPackages(t *testing.T) {
	store := Local{Root: t.TempDir()}
	publish := func(content string) Entry {
		t.Helper()
		source := t.TempDir()
		if err := os.WriteFile(filepath.Join(source, "file"), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		entry, err := store.Publish(t.Context(), Publication{Package: "acme/tool", Repository: "https://example.com/acme/tool",
			Commit: strings.Repeat("a", 40), RunID: "run", Source: source, Local: true})
		if err != nil {
			t.Fatal(err)
		}
		return entry
	}
	old, kept := publish("old"), publish("new")
	for label, entry := range map[string]Entry{"1": old, "2": kept} {
		if err := store.SetLabel(t.Context(), "acme/tool", label, entry.Name); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.DeleteEntry(t.Context(), "acme/tool", old.Name); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.Load(t.Context(), "acme/tool")
	if err != nil || len(loaded.Entries) != 1 || loaded.Entries[0].Name != kept.Name || len(loaded.Labels) != 1 || loaded.Labels[0].Name != "2" {
		t.Fatalf("after deleting a version: %+v, %v", loaded, err)
	}
	for _, name := range []string{"..", "labels", old.Name} {
		if err := store.DeleteEntry(t.Context(), "acme/tool", name); err == nil {
			t.Errorf("deleting %q succeeded", name)
		}
	}
	if err := store.Delete(t.Context(), "acme/tool"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.Load(t.Context(), "acme/tool"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after deleting the package: %v", err)
	}
	if err := store.Delete(t.Context(), "acme/tool"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleting it again: %v", err)
	}
}
