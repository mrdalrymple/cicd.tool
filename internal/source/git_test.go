package source

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/build"
	"app/internal/product"
	"app/internal/release"
)

func TestGitRefreshesMirrorAndChecksOutExactCommit(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	working := filepath.Join(root, "working")
	runGit(t, "", "init", "--bare", "-b", "main", remote)
	runGit(t, "", "init", "-b", "main", working)
	runGit(t, working, "config", "user.email", "test@example.com")
	runGit(t, working, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(working, "version.txt"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "add", "version.txt")
	runGit(t, working, "commit", "-m", "first")
	firstCommit := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "remote", "add", "origin", remote)
	runGit(t, working, "push", "-u", "origin", "main")

	git := &Git{Root: filepath.Join(root, "cache")}
	repository, err := git.Refresh(context.Background(), remote)
	if err != nil {
		t.Fatal(err)
	}
	if repository.FullName != "remote" || len(repository.Branches) != 1 ||
		repository.Branches[0].Name != "main" || repository.Branches[0].Head != firstCommit {
		t.Fatalf("refreshed repository = %#v", repository)
	}
	if repository.DefaultBranch != "main" {
		t.Fatalf("default branch = %q, want main", repository.DefaultBranch)
	}
	if err := git.EnsureCommit(context.Background(), remote, firstCommit); err != nil {
		t.Fatalf("ensure first commit: %v", err)
	}

	if err := os.WriteFile(filepath.Join(working, "version.txt"), []byte("second"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "commit", "-am", "second")
	secondCommit := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "push", "origin", "main")

	repository, err = git.Refresh(context.Background(), remote)
	if err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "push", "origin", firstCommit+":refs/heads/release/1.0")
	if _, err := git.Refresh(context.Background(), remote); err != nil {
		t.Fatal(err)
	}
	for commit, want := range map[string]string{firstCommit: "main release/1.0", secondCommit: "main"} {
		if branches, err := git.BranchesContaining(context.Background(), remote, commit); err != nil || strings.Join(branches, " ") != want {
			t.Errorf("branches containing %s = %v, %v; want %s", commit, branches, err, want)
		}
	}
	tags := func() map[string]release.GitTag {
		t.Helper()
		if _, err := git.Refresh(context.Background(), remote); err != nil {
			t.Fatal(err)
		}
		listed, err := git.Tags(context.Background(), remote)
		if err != nil {
			t.Fatal(err)
		}
		byName := map[string]release.GitTag{}
		for _, tag := range listed {
			byName[tag.Name] = tag
		}
		return byName
	}
	runGit(t, working, "tag", "light", firstCommit)
	runGit(t, working, "tag", "-a", "noted", "-m", "note", firstCommit)
	runGit(t, working, "tag", "tree", firstCommit+"^{tree}")
	runGit(t, working, "push", "origin", "--tags")
	before := tags()
	if len(before) != 2 || before["light"].Commit != firstCommit || before["light"].Object != firstCommit ||
		before["noted"].Commit != firstCommit || before["noted"].Object == firstCommit {
		t.Errorf("tags = %+v", before)
	}
	runGit(t, working, "push", "--force", "origin", secondCommit+":refs/tags/noted", ":refs/tags/light")
	if after := tags(); len(after) != 1 || after["noted"].Commit != secondCommit {
		t.Errorf("after moving and deleting: %+v", after)
	}
	if len(repository.Branches) != 1 || repository.Branches[0].Head != secondCommit {
		t.Fatalf("refreshed branch = %#v, want head %s", repository.Branches, secondCommit)
	}
	commits, err := git.Commits(context.Background(), remote, "main")
	if err != nil {
		t.Fatal(err)
	}
	if len(commits) != 2 || commits[0].SHA != secondCommit || commits[0].Message != "second" ||
		commits[1].SHA != firstCommit || commits[1].Author != "Test" || commits[0].AuthoredAt.IsZero() {
		t.Fatalf("main branch commits = %#v", commits)
	}
	for range 2 { // From Git, then from memory.
		if message, found, err := git.CommitMessage(context.Background(), remote, firstCommit); message != "first" || !found || err != nil {
			t.Fatalf("commit message = %q, %v, %v", message, found, err)
		}
	}
	for _, unknown := range []struct{ remote, commit string }{{remote, strings.Repeat("0", 40)}, {remote + "-never-cloned", strings.Repeat("1", 40)}} {
		if message, found, err := git.CommitMessage(context.Background(), unknown.remote, unknown.commit); message != "" || found || err != nil {
			t.Fatalf("message of unknown commit = %q, %v, %v", message, found, err)
		}
	}
	if err := git.EnsureCommit(context.Background(), remote, firstCommit); err != nil {
		t.Fatalf("ensure event commit after branch advanced: %v", err)
	}

	checkout := filepath.Join(root, "checkout")
	if err := git.Checkout(context.Background(), remote, firstCommit, checkout); err != nil {
		t.Fatal(err)
	}
	if checkedOut := strings.TrimSpace(runGit(t, checkout, "rev-parse", "HEAD")); checkedOut != firstCommit {
		t.Fatalf("checkout HEAD = %s, want exact event commit %s", checkedOut, firstCommit)
	}
	content, err := os.ReadFile(filepath.Join(checkout, "version.txt"))
	if err != nil {
		t.Fatal(err)
	}
	if string(content) != "first" {
		t.Fatalf("checked-out content = %q, want event commit content", content)
	}
}

func TestGitRejectsEmbeddedRepositoryCredentials(t *testing.T) {
	git := &Git{Root: t.TempDir()}
	for _, repositoryURL := range []string{
		"https://user:secret@example.com/repo.git",
		"https://example.com/repo.git?token=secret",
		"ssh://git:secret@example.com/repo.git",
	} {
		if _, err := git.Refresh(context.Background(), repositoryURL); err == nil {
			t.Errorf("Refresh accepted credentials embedded in repository URL %q", repositoryURL)
		}
	}
	if _, err := git.mirrorPath("ssh://git@example.com/owner/repo.git"); err != nil {
		t.Fatalf("standard SSH Git URL rejected: %v", err)
	}
}

func TestValidatePipelineChecksTheRequestedCommit(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	working := filepath.Join(root, "working")
	runGit(t, "", "init", "--bare", remote)
	runGit(t, "", "init", "-b", "main", working)
	runGit(t, working, "config", "user.email", "test@example.com")
	runGit(t, working, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(working, "version.txt"), []byte("first"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "add", "version.txt")
	runGit(t, working, "commit", "-m", "missing pipeline")
	missingPipelineCommit := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "remote", "add", "origin", remote)
	runGit(t, working, "push", "-u", "origin", "main")

	git := &Git{Root: filepath.Join(root, "cache")}
	if _, err := git.Refresh(context.Background(), remote); err != nil {
		t.Fatal(err)
	}
	err := git.ValidatePipeline(context.Background(), remote, missingPipelineCommit)
	var validationErr *build.PipelineValidationError
	if !errors.As(err, &validationErr) || !strings.Contains(err.Error(), "required file "+product.PipelineFile+" is missing") {
		t.Fatalf("ValidatePipeline error = %v, want actionable missing-file validation error", err)
	}

	if err := os.MkdirAll(filepath.Join(working, product.RepoDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(working, product.RepoDir, "pipeline.yaml"), []byte(`stages:
  build:
    container:
      dockerfile: Dockerfile
    steps:
      - echo ok
`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(working, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "add", product.PipelineFile, "Dockerfile")
	runGit(t, working, "commit", "-m", "add valid pipeline")
	validPipelineCommit := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "push", "origin", "main")

	if err := git.ValidatePipeline(context.Background(), remote, validPipelineCommit); err != nil {
		t.Fatalf("ValidatePipeline for valid commit = %v", err)
	}
}

func runGit(t *testing.T, directory string, args ...string) string {
	t.Helper()
	commandArgs := args
	if directory != "" {
		commandArgs = append([]string{"-C", directory}, args...)
	}
	output, err := exec.Command("git", commandArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", commandArgs, err, output)
	}
	return string(output)
}

func TestResolveRefAcceptsBranchTagHeadAndAbbreviatedSHA(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote.git")
	working := filepath.Join(root, "working")
	runGit(t, "", "init", "--bare", "-b", "main", remote)
	runGit(t, "", "init", "-b", "main", working)
	runGit(t, working, "config", "user.email", "test@example.com")
	runGit(t, working, "config", "user.name", "Test")
	if err := os.WriteFile(filepath.Join(working, "f"), []byte("1"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "add", "f")
	runGit(t, working, "commit", "-m", "first")
	first := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "tag", "v1")
	if err := os.WriteFile(filepath.Join(working, "f"), []byte("2"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, working, "commit", "-am", "second")
	second := strings.TrimSpace(runGit(t, working, "rev-parse", "HEAD"))
	runGit(t, working, "remote", "add", "origin", remote)
	runGit(t, working, "push", "origin", "main", "--tags")

	git := &Git{Root: filepath.Join(root, "cache")}
	for ref, want := range map[string]string{
		"main":     second,
		"HEAD":     second,
		"v1":       first,
		first[:10]: first,
		second:     second,
	} {
		got, err := git.ResolveRef(context.Background(), remote, ref)
		if err != nil || got != want {
			t.Errorf("ResolveRef(%q) = %q, %v; want %q", ref, got, err, want)
		}
	}
	for _, ref := range []string{"missing", "", "--upload-pack=x", "two words"} {
		if got, err := git.ResolveRef(context.Background(), remote, ref); err == nil {
			t.Errorf("ResolveRef(%q) = %q, want an error", ref, got)
		}
	}
}

func TestUpdateFetchesOnlyWhatChanged(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	remote, working := filepath.Join(root, "remote.git"), filepath.Join(root, "working")
	runGit(t, root, "init", "--bare", "--quiet", "-b", "main", remote)
	runGit(t, root, "clone", "--quiet", remote, working)
	runGit(t, working, "config", "user.name", "Test")
	runGit(t, working, "config", "user.email", "test@example.com")
	push := func(refs ...string) {
		t.Helper()
		runGit(t, working, "commit", "--allow-empty", "--quiet", "-m", "change")
		runGit(t, working, append([]string{"push", "--quiet", "origin"}, refs...)...)
	}
	push("HEAD:refs/heads/main")
	git := &Git{Root: filepath.Join(root, "mirrors")}
	mirror, err := git.mirrorPath(remote)
	if err != nil {
		t.Fatal(err)
	}
	// FETCH_HEAD tells whether Git fetched.
	update := func(wantFetch bool, wantBranches int) {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(mirror, "FETCH_HEAD")); err != nil {
			t.Fatal(err)
		}
		repository, err := git.Update(ctx, remote)
		if err != nil || len(repository.Branches) != wantBranches || repository.ID == "" {
			t.Fatalf("repository = %+v, %v; want %d branches", repository, err, wantBranches)
		}
		if _, err := os.Stat(filepath.Join(mirror, "FETCH_HEAD")); (err == nil) != wantFetch {
			t.Errorf("fetched = %v, want %v", err == nil, wantFetch)
		}
	}
	update(false, 1) // cloned
	update(false, 1)
	push("HEAD:refs/heads/main", "HEAD:refs/heads/side")
	update(true, 2)
	update(false, 2)
	runGit(t, working, "tag", "-a", "v1", "-m", "note")
	runGit(t, working, "push", "--quiet", "origin", "v1")
	update(true, 2)
	update(false, 2) // an annotated tag is not a difference every time
	runGit(t, working, "push", "--quiet", "origin", ":side", ":v1")
	update(true, 1)
	update(false, 1)

	// A clone that failed leaves nothing that looks like a repository.
	if _, err := git.Update(ctx, filepath.Join(root, "missing.git")); err == nil {
		t.Error("a missing repository was cloned")
	}
	if entries, err := os.ReadDir(git.Root); err != nil || len(entries) != 1 {
		t.Errorf("mirrors = %v, %v; want one", entries, err)
	}
}

func TestEnsureCommitClonesWhatNothingFetchedYet(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote")
	runGit(t, root, "init", "--quiet", "-b", "main", remote)
	runGit(t, remote, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "--allow-empty", "--quiet", "-m", "one")
	commit := strings.TrimSpace(runGit(t, remote, "rev-parse", "HEAD"))
	git := &Git{Root: filepath.Join(root, "mirrors")}
	if err := git.EnsureCommit(context.Background(), remote, commit); err != nil {
		t.Fatal(err)
	}
}
