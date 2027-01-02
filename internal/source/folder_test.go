package source

import (
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/product"
	"app/internal/version"
)

func newFolderRepo(t *testing.T) (top string, write func(name, content string)) {
	t.Helper()
	top = filepath.Join(t.TempDir(), "my project #1")
	runGit(t, "", "init", "-q", "-b", "main", top)
	runGit(t, top, "config", "user.email", "test@example.com")
	runGit(t, top, "config", "user.name", "Test")
	runGit(t, top, "config", "core.autocrlf", "false")
	return top, func(name, content string) {
		t.Helper()
		file := filepath.Join(top, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func openFolder(t *testing.T, path string) *Folder {
	t.Helper()
	folder, err := OpenFolder(t.Context(), path)
	if err != nil {
		t.Fatal(err)
	}
	return folder
}

func TestAFolderIsCopiedAsItIs(t *testing.T) {
	top, write := newFolderRepo(t)
	for name, content := range map[string]string{
		".gitignore": "*.log\n", "kept": "kept", "changed": "old", "staged": "old", "deleted": "gone", "forced.log": "tracked",
		product.PipelineFile: "stages: {}\n", version.DefaultFile: "1.2.3\n",
	} {
		write(name, content)
	}
	runGit(t, top, "add", "-A", "-f")
	runGit(t, top, "commit", "-q", "-m", "first")
	runGit(t, top, "commit", "-q", "--allow-empty", "-m", "second")
	folder := openFolder(t, filepath.Join(top, product.RepoDir))
	if changed, err := folder.Uncommitted(t.Context()); err != nil || changed {
		t.Fatalf("a clean folder has uncommitted changes: %v, %v", changed, err)
	}
	write("changed", "new")
	write("staged", "new")
	runGit(t, top, "add", "staged")
	write("sub/new file ü", "new")
	write("ignored.log", "ignored")
	write("data/database", "the tool's own")
	if err := os.Remove(filepath.Join(top, "deleted")); err != nil {
		t.Fatal(err)
	}
	runGit(t, "", "init", "-q", filepath.Join(top, "nested"))
	write("nested/file", "another repository's")
	before := runGit(t, top, "status", "--porcelain")
	index, err := os.ReadFile(filepath.Join(top, ".git", "index"))
	if err != nil {
		t.Fatal(err)
	}

	// Git sets these for a hook, and they name another repository.
	t.Setenv("GIT_DIR", filepath.Join(top, "nested", ".git"))
	t.Setenv("GIT_INDEX_FILE", filepath.Join(top, "nested", "index"))
	folder = openFolder(t, top)
	folder.Exclude = []string{filepath.Join(top, "data")}
	if changed, err := folder.Uncommitted(t.Context()); err != nil || !changed {
		t.Fatalf("uncommitted = %v, %v", changed, err)
	}
	destination := filepath.Join(t.TempDir(), "copy")
	if err := folder.Copy(t.Context(), destination); err != nil {
		t.Fatal(err)
	}
	if base, err := folder.BaseVersion(t.Context()); err != nil || base.String() != "1.2.3.1" {
		t.Errorf("base version = %v, %v, want 1.2.3.1", base, err)
	}
	for _, variable := range []string{"GIT_DIR", "GIT_INDEX_FILE"} {
		if err := os.Unsetenv(variable); err != nil {
			t.Fatal(err)
		}
	}

	got := map[string]string{}
	err = filepath.WalkDir(destination, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.Name() == ".git" {
			return filepath.SkipDir
		}
		if entry.IsDir() {
			return nil
		}
		content, err := os.ReadFile(path)
		name, _ := filepath.Rel(destination, path)
		got[filepath.ToSlash(name)] = string(content)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		".gitignore": "*.log\n", "kept": "kept", "changed": "new", "staged": "new", "forced.log": "tracked",
		"sub/new file ü": "new", product.PipelineFile: "stages: {}\n", version.DefaultFile: "1.2.3\n",
	}
	if len(got) != len(want) {
		t.Errorf("copied %q, want %q", got, want)
	}
	for name, content := range want {
		if got[name] != content {
			t.Errorf("%s = %q, want %q", name, got[name], content)
		}
	}
	if head := strings.TrimSpace(runGit(t, destination, "rev-parse", "HEAD")); head != folder.Commit {
		t.Errorf("the copy is at %s, want %s", head, folder.Commit)
	}
	if status := runGit(t, destination, "status", "--porcelain"); !strings.Contains(status, " M changed") || !strings.Contains(status, " D deleted") {
		t.Errorf("status of the copy:\n%s", status)
	}
	if after, err := os.ReadFile(filepath.Join(top, ".git", "index")); err != nil || !slices.Equal(index, after) {
		t.Errorf("the repository's index changed (%v)", err)
	}
	if after := runGit(t, top, "status", "--porcelain"); after != before {
		t.Errorf("the repository's status changed from\n%s\nto\n%s", before, after)
	}
}

func TestAFolderIsKnownByItsRemoteOrItsPath(t *testing.T) {
	t.Parallel()
	top, write := newFolderRepo(t)
	if _, err := OpenFolder(t.Context(), top); err == nil || !strings.Contains(err.Error(), "no commit yet") {
		t.Fatalf("a repository without a commit: %v", err)
	}
	write("file", "1")
	runGit(t, top, "add", "-A")
	runGit(t, top, "commit", "-q", "-m", "first")
	folder := openFolder(t, top)
	if folder.Repository.URL != folder.Top || folder.Repository.FullName != "my project #1" || !strings.HasPrefix(folder.Repository.ID, "folder:") {
		t.Errorf("without a remote: %+v", folder.Repository)
	}
	if _, err := folder.BaseVersion(t.Context()); !errors.Is(err, version.ErrNone) {
		t.Errorf("version without a version file: %v, want none", err)
	}
	runGit(t, top, "remote", "add", "upstream", "https://example.com/other/tool")
	runGit(t, top, "remote", "add", "origin", "https://example.com/acme/tool")
	want := openFolder(t, top).Repository
	if want.FullName != "acme/tool" || !strings.HasPrefix(want.ID, "git:") {
		t.Errorf("with a remote: %+v", want)
	}
	for _, address := range []string{"https://Example.com/acme/tool.git", "https://someone:hunter2@example.com/acme/tool.git"} {
		runGit(t, top, "remote", "set-url", "origin", address)
		if got := openFolder(t, top).Repository; got.ID != want.ID || got.URL != want.URL {
			t.Errorf("%s is %+v, want %+v", address, got, want)
		}
	}
	runGit(t, top, "remote", "set-url", "origin", "git@example.com:acme/tool.git")
	if got := openFolder(t, top).Repository; got.URL != "git@example.com:acme/tool" || got.FullName != "acme/tool" {
		t.Errorf("an SSH remote: %+v", got)
	}
	runGit(t, top, "remote", "set-url", "origin", "../remote.git")
	if got := openFolder(t, top).Repository; !filepath.IsAbs(got.URL) {
		t.Errorf("a relative remote: %+v", got)
	}
	if _, err := OpenFolder(t.Context(), t.TempDir()); err == nil || !strings.Contains(err.Error(), "not in a Git repository") {
		t.Errorf("a folder outside a repository: %v", err)
	}
}

func TestInsideAndIgnored(t *testing.T) {
	t.Parallel()
	top, write := newFolderRepo(t)
	write(".gitignore", "data/\n")
	runGit(t, top, "add", "-A")
	runGit(t, top, "commit", "-q", "-m", "first")
	folder := openFolder(t, top)
	if name, inside, err := folder.Inside(filepath.Join(top, "data", "not", "there")); err != nil || !inside || name != "data/not/there" {
		t.Errorf("inside = %q, %v, %v", name, inside, err)
	}
	for _, path := range []string{filepath.Dir(top), top + "-other"} {
		if name, inside, err := folder.Inside(path); err != nil || inside {
			t.Errorf("%s is inside as %q (%v)", path, name, err)
		}
	}
	top2, names, err := Unignored(t.Context(), top, filepath.Join(top, "data", "key"), filepath.Join(top, "other", "key"))
	if err != nil || top2 != folder.Top || !slices.Equal(names, []string{"other/key"}) {
		t.Errorf("unignored = %q in %q, %v", names, top2, err)
	}
	outside := t.TempDir()
	if top, names, err := Unignored(t.Context(), outside, filepath.Join(outside, "key")); err != nil || top != "" || names != nil {
		t.Errorf("unignored outside a repository = %q in %q, %v", names, top, err)
	}
	for name, want := range map[string]bool{"data/key": true, "other/key": false} {
		if ignored, err := folder.Ignored(t.Context(), name); err != nil || ignored != want {
			t.Errorf("%s ignored = %v, %v; want %v", name, ignored, err, want)
		}
	}
}
