package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/packagestore"
	"app/internal/product"
)

func TestPackageCommandsListLabelAndTransfer(t *testing.T) {
	workspace, shared := t.TempDir(), t.TempDir()
	lookup := func(name string) (string, bool) {
		if name == product.EnvPackageStore {
			return shared, true
		}
		return "", false
	}
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "lib.a"), []byte("lib"), 0o600); err != nil {
		t.Fatal(err)
	}
	store := packagestore.Local{Root: shared}
	commit := strings.Repeat("c", 40)
	entry, err := store.Publish(context.Background(), packagestore.Publication{
		Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: commit, RunID: "run", Source: source,
	})
	if err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) string {
		t.Helper()
		var out bytes.Buffer
		if err := Run(append([]string{"-w", workspace, "package"}, args...), strings.NewReader(""), &out, lookup); err != nil {
			t.Fatalf("package %v: %v", args, err)
		}
		return out.String()
	}
	run("label", "acme/lib@commit:"+commit[:8], "stable")
	if got, err := store.Resolve(context.Background(), "acme/lib", "stable"); err != nil || got.Name != entry.Name {
		t.Fatalf("labelled entry = %q, %v", got.Name, err)
	}
	run("transfer", "acme/lib", "https://example.com/acme/moved")
	list := run("list")
	for _, want := range []string{"acme/lib\thttps://example.com/acme/moved", entry.Digest, "stable", commit, "signing profile none"} {
		if !strings.Contains(list, want) {
			t.Errorf("list output lacks %q:\n%s", want, list)
		}
	}
	if err := Run([]string{"-w", workspace, "package", "label", "acme/lib", "x"}, strings.NewReader(""), &bytes.Buffer{}, lookup); err == nil {
		t.Fatal("label without a selector succeeded")
	}
}
