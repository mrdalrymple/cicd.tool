package source

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/product"
	"app/internal/version"
)

func TestBuildVersionCountsFirstParentCommitsSinceTheVersionChanged(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	working := filepath.Join(root, "working")
	runGit(t, "", "init", "--bare", "-b", "main", remote)
	runGit(t, "", "init", "-b", "main", working)
	runGit(t, working, "config", "user.email", "test@example.com")
	runGit(t, working, "config", "user.name", "Test")
	runGit(t, working, "config", "core.autocrlf", "false")
	write := func(name, content string) {
		t.Helper()
		file := filepath.Join(working, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	commit := func(message string) string {
		t.Helper()
		runGit(t, working, "add", "-A")
		runGit(t, working, "commit", "--allow-empty", "-m", message)
		return strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	}
	const pipeline = "stages:\n  build:\n    container: {dockerfile: Dockerfile}\n"

	write(product.PipelineFile, pipeline)
	write(version.DefaultFile, "1.4.11\n")
	commit("older version")
	write(version.DefaultFile, "1.4.12\n")
	bump := commit("bump to 1.4.12")
	unrelated := commit("unrelated change")
	write(version.DefaultFile, "1.4.12\r\n")
	sameValue := commit("rewrite the file without changing the version")
	runGit(t, working, "rm", "-q", version.DefaultFile)
	write("build/VERSION", "1.4.12\n")
	write(product.PipelineFile, "versioning:\n  file: build/VERSION\n"+pipeline)
	moved := commit("move the version file")
	runGit(t, working, "checkout", "-q", "-b", "feature")
	commit("feature one")
	feature := commit("feature two")
	runGit(t, working, "checkout", "-q", "main")
	runGit(t, working, "merge", "-q", "--no-ff", "-m", "merge feature", "feature")
	merge := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	write("build/VERSION", "1.5.0\n")
	nextBump := commit("bump to 1.5.0")
	runGit(t, working, "remote", "add", "origin", remote)
	runGit(t, working, "push", "-q", "origin", "main", "feature")

	git := &Git{Root: filepath.Join(root, "cache")}
	if _, err := git.Refresh(context.Background(), remote); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		name, commit, want string
	}{
		{"the commit that bumps the version", bump, "1.4.12.0"},
		{"a later commit", unrelated, "1.4.12.1"},
		{"an edit that keeps the version", sameValue, "1.4.12.2"},
		{"moving the file with the pipeline", moved, "1.4.12.3"},
		{"a merge counts only the first-parent line", merge, "1.4.12.4"},
		{"a branch counts its own line", feature, "1.4.12.5"},
		{"the next bump", nextBump, "1.5.0.0"},
	} {
		resolved, err := git.BuildVersion(context.Background(), remote, test.commit)
		if err != nil {
			t.Fatalf("%s: %v", test.name, err)
		}
		if got := resolved.String(); got != test.want {
			t.Errorf("%s: version = %s, want %s", test.name, got, test.want)
		}
		if resolved.Commit != test.commit {
			t.Errorf("%s: commit = %s, want %s", test.name, resolved.Commit, test.commit)
		}
	}
}

func TestBuildVersionStopsAtACommitWhoseNamedFileIsMissing(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	working := filepath.Join(root, "working")
	runGit(t, "", "init", "--bare", "-b", "main", remote)
	runGit(t, "", "init", "-b", "main", working)
	runGit(t, working, "config", "user.email", "test@example.com")
	runGit(t, working, "config", "user.name", "Test")
	write := func(name, content string) {
		t.Helper()
		file := filepath.Join(working, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// The pipeline names a path with a space before the file exists, as an
	// earlier commit's pipeline may; Git echoes the request in its reply.
	write(product.PipelineFile, "versioning:\n  file: build/my version.txt\nstages:\n  build:\n    container: {dockerfile: Dockerfile}\n")
	runGit(t, working, "add", "-A")
	runGit(t, working, "commit", "-m", "name the file first")
	write("build/my version.txt", "2.0.0\n")
	runGit(t, working, "add", "-A")
	runGit(t, working, "commit", "-m", "add the file")
	runGit(t, working, "commit", "--allow-empty", "-m", "later")
	head := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "remote", "add", "origin", remote)
	runGit(t, working, "push", "-q", "origin", "main")

	git := &Git{Root: filepath.Join(root, "cache")}
	if _, err := git.Refresh(context.Background(), remote); err != nil {
		t.Fatal(err)
	}
	resolved, err := git.BuildVersion(context.Background(), remote, head)
	if err != nil {
		t.Fatal(err)
	}
	if got := resolved.String(); got != "2.0.0.1" {
		t.Fatalf("version = %s, want 2.0.0.1", got)
	}
}
