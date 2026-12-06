package artifact

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestStoreCopiesFilesAndReturnsStableDigest(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "bin", "app"), "binary")
	writeFile(t, filepath.Join(source, "README"), "readme")
	store := Local{Root: t.TempDir()}

	digest, location, err := store.Store(context.Background(), "run-1/pkg", source)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(store.Root, "run-1", "pkg"); location != want {
		t.Fatalf("location = %q, want %q", location, want)
	}
	got, err := os.ReadFile(filepath.Join(location, "bin", "app"))
	if err != nil || string(got) != "binary" {
		t.Fatalf("stored file = %q, %v", got, err)
	}

	again, _, err := store.Store(context.Background(), "run-2/pkg", source)
	if err != nil {
		t.Fatal(err)
	}
	if again != digest {
		t.Fatalf("identical contents produced different digests: %s vs %s", again, digest)
	}
}

func TestStoreDigestChangesWithContent(t *testing.T) {
	store := Local{Root: t.TempDir()}
	first, second := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(first, "app"), "one")
	writeFile(t, filepath.Join(second, "app"), "two")

	a, _, err := store.Store(context.Background(), "a", first)
	if err != nil {
		t.Fatal(err)
	}
	b, _, err := store.Store(context.Background(), "b", second)
	if err != nil {
		t.Fatal(err)
	}
	if a == b {
		t.Fatal("different contents produced the same digest")
	}
}

func TestStoreDigestIncludesFileNames(t *testing.T) {
	store := Local{Root: t.TempDir()}
	first, second := t.TempDir(), t.TempDir()
	writeFile(t, filepath.Join(first, "a"), "same")
	writeFile(t, filepath.Join(second, "b"), "same")

	a, _, _ := store.Store(context.Background(), "a", first)
	b, _, _ := store.Store(context.Background(), "b", second)
	if a == b {
		t.Fatal("renaming a file did not change the digest")
	}
}

func TestStoreRejectsKeysOutsideRoot(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "f"), "x")
	root := t.TempDir()
	store := Local{Root: root}

	for _, key := range []string{"..", "../escape", filepath.Join("a", "..", "..", "escape"), filepath.Join(root, "abs")} {
		if _, _, err := store.Store(context.Background(), key, source); err == nil ||
			!strings.Contains(err.Error(), "escapes storage root") {
			t.Errorf("key %q: err = %v, want an escape error", key, err)
		}
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(root), "escape")); err == nil {
		t.Fatal("a rejected key still created a directory outside the root")
	}
}

func TestStoreRequiresRoot(t *testing.T) {
	if _, _, err := (Local{Root: "  "}).Store(context.Background(), "k", t.TempDir()); err == nil {
		t.Fatal("expected an error for an unconfigured root")
	}
}

func TestStoreHonoursCancelledContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	root := t.TempDir()
	if _, _, err := (Local{Root: root}).Store(ctx, "k", t.TempDir()); err == nil {
		t.Fatal("expected a context error")
	}
	if entries, _ := os.ReadDir(root); len(entries) != 0 {
		t.Fatalf("cancelled store wrote %d entries", len(entries))
	}
}

func TestStoreReportsMissingSource(t *testing.T) {
	_, _, err := (Local{Root: t.TempDir()}).Store(context.Background(), "k", filepath.Join(t.TempDir(), "absent"))
	if err == nil || !strings.Contains(err.Error(), "read artifact source") {
		t.Fatalf("err = %v, want a read-source error", err)
	}
}

func TestStoreRejectsSymbolicLinks(t *testing.T) {
	source := t.TempDir()
	writeFile(t, filepath.Join(source, "target"), "x")
	if err := os.Symlink(filepath.Join(source, "target"), filepath.Join(source, "link")); err != nil {
		t.Skipf("symlinks are unavailable here: %v", err)
	}
	_, _, err := (Local{Root: t.TempDir()}).Store(context.Background(), "k", source)
	if err == nil || !strings.Contains(err.Error(), "symbolic link") {
		t.Fatalf("err = %v, want a symbolic link error", err)
	}
}
