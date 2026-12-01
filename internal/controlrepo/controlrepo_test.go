package controlrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestSyncFastForwardsAndRejectsDirtyCheckout(t *testing.T) {
	remote, local := newControlRepo(t)
	external := filepath.Join(t.TempDir(), "external")
	runGit(t, "", "clone", "--quiet", remote, external)
	configureGitIdentity(t, external)
	if err := os.WriteFile(filepath.Join(external, "external.txt"), []byte("first update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, external, "add", "external.txt")
	runGit(t, external, "commit", "-m", "External update")
	runGit(t, external, "push")

	repo, err := Open(local)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Sync(context.Background()); err != nil {
		t.Fatalf("sync external update: %v", err)
	}
	if _, err := os.Stat(filepath.Join(local, "external.txt")); err != nil {
		t.Fatalf("external commit was not applied locally: %v", err)
	}

	if err := os.WriteFile(filepath.Join(local, "local.txt"), []byte("keep me\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(external, "second.txt"), []byte("second update\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, external, "add", "second.txt")
	runGit(t, external, "commit", "-m", "Second external update")
	runGit(t, external, "push")

	if err := repo.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "local changes") {
		t.Fatalf("sync with dirty checkout error = %v, want local-change error", err)
	}
	if _, err := os.Stat(filepath.Join(local, "local.txt")); err != nil {
		t.Fatalf("local change was discarded: %v", err)
	}
}

func TestSyncRejectsDivergentHistoryWithoutDiscardingLocalCommit(t *testing.T) {
	remote, local := newControlRepo(t)
	repo, err := Open(local)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(local, "local.txt"), []byte("local commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, local, "add", "local.txt")
	runGit(t, local, "commit", "-m", "Local control change")
	localHead := runGit(t, local, "rev-parse", "HEAD")

	external := filepath.Join(t.TempDir(), "external")
	runGit(t, "", "clone", "--quiet", remote, external)
	configureGitIdentity(t, external)
	if err := os.WriteFile(filepath.Join(external, "external.txt"), []byte("external commit\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, external, "add", "external.txt")
	runGit(t, external, "commit", "-m", "External control change")
	runGit(t, external, "push")

	if err := repo.Sync(context.Background()); err == nil || !strings.Contains(err.Error(), "fast-forward") {
		t.Fatalf("sync divergent history error = %v, want fast-forward error", err)
	}
	if head := runGit(t, local, "rev-parse", "HEAD"); head != localHead {
		t.Fatalf("local commit changed after rejected sync: %s != %s", head, localHead)
	}
	if _, err := os.Stat(filepath.Join(local, "local.txt")); err != nil {
		t.Fatalf("local commit was discarded: %v", err)
	}
}

func TestRegisterCommitsAndPushesControlRepoChange(t *testing.T) {
	remote, local := newControlRepo(t)
	repo, err := Open(local)
	if err != nil {
		t.Fatal(err)
	}
	targetURL := "https://github.com/acme/tool.git"
	changed, err := repo.Register(context.Background(), targetURL)
	if err != nil {
		t.Fatalf("register repository: %v", err)
	}
	if !changed {
		t.Fatal("first registration did not report a change")
	}
	headBeforeDuplicate := runGit(t, local, "rev-parse", "HEAD")
	changed, err = repo.Register(context.Background(), "HTTPS://GITHUB.COM/acme/tool")
	if err != nil {
		t.Fatalf("register duplicate repository: %v", err)
	}
	if changed {
		t.Fatal("duplicate registration reported a change")
	}
	headAfterDuplicate := runGit(t, local, "rev-parse", "HEAD")
	if headBeforeDuplicate != headAfterDuplicate {
		t.Fatalf("duplicate registration created another commit: %s != %s", headBeforeDuplicate, headAfterDuplicate)
	}

	observer := filepath.Join(t.TempDir(), "observer")
	runGit(t, "", "clone", "--quiet", remote, observer)
	registry, err := os.ReadFile(filepath.Join(observer, RegistryPath))
	if err != nil {
		t.Fatalf("read pushed registry: %v", err)
	}
	if strings.Count(string(registry), targetURL) != 1 {
		t.Fatalf("pushed registry = %q, want target URL exactly once", registry)
	}
}

func TestNormalizeRemoteMatchesHTTPSAndSSHForms(t *testing.T) {
	https := normalizeRemote("https://github.com/acme/tool.git")
	ssh := normalizeRemote("git@github.com:acme/tool")
	if https != ssh {
		t.Fatalf("normalized remotes differ: %q != %q", https, ssh)
	}
}

func TestUniqueRegistrationsDetectsGitSuffixDuplicates(t *testing.T) {
	registrations := []Registration{
		{URL: "https://github.com/acme/tool"},
		{URL: "https://github.com/acme/tool.git"},
		{URL: "https://github.com/acme/other"},
	}
	unique, duplicates := UniqueRegistrations(registrations)
	if len(unique) != 2 || unique[0].URL != registrations[0].URL || unique[1].URL != registrations[2].URL {
		t.Fatalf("unique registrations = %#v", unique)
	}
	if len(duplicates) != 1 || len(duplicates[0].URLs) != 2 ||
		duplicates[0].URLs[0] != registrations[0].URL || duplicates[0].URLs[1] != registrations[1].URL {
		t.Fatalf("duplicate registrations = %#v", duplicates)
	}
	warning := DuplicateRegistrationWarning(duplicates)
	if !strings.Contains(warning, registrations[0].URL) || !strings.Contains(warning, registrations[1].URL) ||
		strings.Count(warning, "Warning:") != 1 {
		t.Fatalf("duplicate warning = %q; want one message listing both URLs", warning)
	}
}

func newControlRepo(t *testing.T) (remote, local string) {
	t.Helper()
	root := t.TempDir()
	remote = filepath.Join(root, "control.git")
	local = filepath.Join(root, "control")
	runGit(t, "", "init", "--bare", "--quiet", remote)
	runGit(t, "", "clone", "--quiet", remote, local)
	configureGitIdentity(t, local)
	if err := os.WriteFile(filepath.Join(local, "README.md"), []byte("control repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, local, "add", "README.md")
	runGit(t, local, "commit", "-m", "Initial control repo")
	runGit(t, local, "push", "--set-upstream", "origin", "HEAD")
	return remote, local
}

func configureGitIdentity(t *testing.T, path string) {
	t.Helper()
	runGit(t, path, "config", "user.name", "Test User")
	runGit(t, path, "config", "user.email", "test@example.com")
}

func runGit(t *testing.T, path string, args ...string) string {
	t.Helper()
	commandArgs := args
	if path != "" {
		commandArgs = append([]string{"-C", path}, args...)
	}
	output, err := exec.Command("git", commandArgs...).CombinedOutput()
	if err != nil {
		t.Fatalf("git %s: %v: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return strings.TrimSpace(string(output))
}
