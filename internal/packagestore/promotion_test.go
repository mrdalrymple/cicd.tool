package packagestore

import (
	"context"
	"errors"
	"testing"
)

func promote(t *testing.T, store Local, commit, set, content string, from Entry) Entry {
	t.Helper()
	entry, err := store.Publish(context.Background(), Publication{
		Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: commit, RunID: "promotion",
		Source: source(t, content), Profile: set, LabelSet: set, Origin: &Origin{Entry: from.Name, RunID: from.RunID},
	})
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestPromotedFindsWhatAPackageBecame(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	first, rebuilt := publish(t, store, commitA, "one"), publish(t, store, commitA, "two")
	if _, err := store.Promoted(ctx, "production", "acme/lib", first.Name); !errors.Is(err, ErrNotFound) {
		t.Fatalf("before any promotion: %v", err)
	}
	old := promote(t, store, commitA, "production", "signed", first)
	staged := promote(t, store, commitA, "staging", "staged", first)
	renewed := promote(t, store, commitA, "production", "signed again", first)
	// Both builds of the commit became the same package.
	if again := promote(t, store, commitA, "production", "signed again", rebuilt); again.Name != renewed.Name || len(again.PromotedFrom) != 2 {
		t.Fatalf("second origin = %+v", again)
	}
	for _, from := range []Entry{first, rebuilt, staged, renewed} {
		if got, err := store.Promoted(ctx, "production", "acme/lib", from.Name); err != nil || got.Name != renewed.Name {
			t.Errorf("Promoted(%s) = %s, %v; want the newest, %s", from.Name, got.Name, err, renewed.Name)
		}
	}
	if got, err := store.Promoted(ctx, "production", "acme/lib", old.Name); err != nil || got.Name != old.Name {
		t.Errorf("a package of the set itself = %s, %v; want it unchanged", got.Name, err)
	}
	if _, err := store.Promoted(ctx, "staging", "acme/lib", rebuilt.Name); !errors.Is(err, ErrNotFound) {
		t.Errorf("a package never promoted to staging: %v", err)
	}
}

func TestReleasedVersionsAreLocked(t *testing.T) {
	ctx := context.Background()
	store := newStore(t)
	ordinary, other := publish(t, store, commitA, "one"), publish(t, store, commitB, "two")
	released := promote(t, store, commitA, "production", "signed", ordinary)
	renewed := promote(t, store, commitA, "production", "signed again", ordinary)
	rival := promote(t, store, commitB, "production", "rival", other)
	for _, entry := range []Entry{released, renewed} {
		if err := store.ReleaseLabel(ctx, "acme/lib", "1.0", entry.Name); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.ReleaseLabel(ctx, "acme/lib", "1.0", rival.Name); !errors.Is(err, ErrReleased) {
		t.Errorf("another commit took the version: %v", err)
	}
	if err := store.SetLabel(ctx, "acme/lib", "1.0", released.Name); err == nil {
		t.Error("an ordinary label command moved a locked label")
	}
	if err := store.ReleaseLabel(ctx, "acme/lib", "1.0", ordinary.Name); err == nil {
		t.Error("released a package that was not promoted")
	}
	if got, err := store.ResolveIn(ctx, "production", "acme/lib", "1.0"); err != nil || got.Name != renewed.Name {
		t.Errorf("released version = %s, %v, want %s", got.Name, err, renewed.Name)
	}
}
