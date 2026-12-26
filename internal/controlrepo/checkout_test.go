package controlrepo

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEnsureCheckoutClonesIntoAMissingOrEmptyPath(t *testing.T) {
	remote, _ := newControlRepo(t)
	for _, name := range []string{"missing", "empty"} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "control")
			if name == "empty" {
				if err := os.Mkdir(path, 0o755); err != nil {
					t.Fatal(err)
				}
			}
			replaced, err := EnsureCheckout(context.Background(), path, remote)
			if err != nil || replaced != "" {
				t.Fatalf("EnsureCheckout = %q, %v", replaced, err)
			}
			if _, err := os.Stat(filepath.Join(path, "README.md")); err != nil {
				t.Fatalf("the clone is missing its files: %v", err)
			}
			assertNoStagingLeft(t, path)
		})
	}
}

func TestEnsureCheckoutKeepsACheckoutOfTheSameRemote(t *testing.T) {
	remote, local := newControlRepo(t)
	marker := filepath.Join(local, ".git", "kept")
	if err := os.WriteFile(marker, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if replaced, err := EnsureCheckout(context.Background(), local, remote+"/"); err != nil || replaced != "" {
		t.Fatalf("EnsureCheckout = %q, %v", replaced, err)
	}
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("the existing checkout was replaced")
	}
}

func TestEnsureCheckoutReplacesACleanCheckoutOfAnotherRemote(t *testing.T) {
	oldRemote, local := newControlRepo(t)
	newRemote, newLocal := newControlRepo(t)
	if err := os.WriteFile(filepath.Join(newLocal, "NEW.md"), []byte("new\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, newLocal, "add", "NEW.md")
	runGit(t, newLocal, "commit", "-m", "New control repo")
	runGit(t, newLocal, "push")

	replaced, err := EnsureCheckout(context.Background(), local, newRemote)
	if err != nil {
		t.Fatal(err)
	}
	if replaced != oldRemote {
		t.Fatalf("replaced = %q, want %q", replaced, oldRemote)
	}
	if origin := runGit(t, local, "remote", "get-url", "origin"); origin != newRemote {
		t.Fatalf("origin = %q, want %q", origin, newRemote)
	}
	if _, err := os.Stat(filepath.Join(local, "NEW.md")); err != nil {
		t.Fatal("the checkout does not hold the new remote's files")
	}
	assertNoStagingLeft(t, local)
}

func TestEnsureCheckoutRefusesToReplaceLocalWork(t *testing.T) {
	newRemote, _ := newControlRepo(t)
	for _, work := range []string{"uncommitted", "unpushed"} {
		t.Run(work, func(t *testing.T) {
			_, local := newControlRepo(t)
			if err := os.WriteFile(filepath.Join(local, "work.txt"), []byte("work\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if work == "unpushed" {
				runGit(t, local, "add", "work.txt")
				runGit(t, local, "commit", "-m", "Local work")
			}
			_, err := EnsureCheckout(context.Background(), local, newRemote)
			if err == nil || !strings.Contains(err.Error(), local) || !strings.Contains(err.Error(), work) {
				t.Fatalf("EnsureCheckout error = %v; want one naming the path and the %s work", err, work)
			}
			if _, err := os.Stat(filepath.Join(local, "work.txt")); err != nil {
				t.Fatal("the local work was removed")
			}
		})
	}
}

func TestEnsureCheckoutNeverTouchesADirectoryThatIsNotACheckout(t *testing.T) {
	remote, _ := newControlRepo(t)
	path := t.TempDir()
	keep := filepath.Join(path, "keep.txt")
	if err := os.WriteFile(keep, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := EnsureCheckout(context.Background(), path, remote); err == nil || !strings.Contains(err.Error(), "not a Git checkout") {
		t.Fatalf("EnsureCheckout error = %v", err)
	}
	if _, err := os.Stat(keep); err != nil {
		t.Fatal("the directory's files were removed")
	}
}

func TestEnsureCheckoutLeavesThePathAloneWhenTheCloneIsInvalid(t *testing.T) {
	remote, local := newControlRepo(t)
	if err := os.WriteFile(filepath.Join(local, RegistryPath), []byte("unknown_key: true\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	runGit(t, local, "add", RegistryPath)
	runGit(t, local, "commit", "-m", "Break the registry")
	runGit(t, local, "push")

	path := filepath.Join(t.TempDir(), "control")
	_, err := EnsureCheckout(context.Background(), path, remote)
	if err == nil || !strings.Contains(err.Error(), "not a usable control repo") {
		t.Fatalf("EnsureCheckout error = %v", err)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("an invalid clone was left at the path: %v", statErr)
	}
	assertNoStagingLeft(t, path)

	missing := filepath.Join(t.TempDir(), "absent.git")
	if _, err := EnsureCheckout(context.Background(), path, missing); err == nil || !strings.Contains(err.Error(), "clone control repo") {
		t.Fatalf("EnsureCheckout of a missing remote = %v", err)
	}
	assertNoStagingLeft(t, path)
}

func TestValidateRemoteURL(t *testing.T) {
	for _, valid := range []string{
		"https://github.com/owner/control.git", "http://git.internal/control",
		"ssh://git@github.com/owner/control.git", "git://example.com/control.git",
		"git@github.com:owner/control.git",
	} {
		if err := ValidateRemoteURL(valid); err != nil {
			t.Errorf("ValidateRemoteURL(%q) = %v", valid, err)
		}
	}
	for _, invalid := range []string{
		"", "/srv/control", `C:\control`, "file:///srv/control", "../control",
		"ext::sh -c touch% /tmp/x", "-uhelp", "https://user:token@github.com/owner/control.git",
		"https://token@github.com/owner/control.git", "ftp://example.com/control",
	} {
		if err := ValidateRemoteURL(invalid); err == nil {
			t.Errorf("ValidateRemoteURL(%q) accepted it", invalid)
		}
	}
}

func assertNoStagingLeft(t *testing.T, path string) {
	t.Helper()
	matches, err := filepath.Glob(path + ".clone-*")
	if err != nil {
		t.Fatal(err)
	}
	if len(matches) != 0 {
		t.Fatalf("temporary clones were left behind: %v", matches)
	}
}
