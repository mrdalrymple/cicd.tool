package controlrepo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDefinitionURLPointsAtThePublishedLine(t *testing.T) {
	path, origin := t.TempDir(), t.TempDir()
	git := func(args ...string) string {
		t.Helper()
		output, err := exec.Command("git", append([]string{"-C", path, "-c", "user.name=t", "-c", "user.email=t@example.com"}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("git %v: %v: %s", args, err, output)
		}
		return strings.TrimSpace(string(output))
	}
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(path, RegistryPath), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	const file = `# The repositories.
source_links:
  - host: git.example.com
    commit: https://git.example.com/{path}/c/{sha}
    file: https://git.example.com/{path}/f/{sha}/{file}#L{line}
repositories:
  # The first one.
  - url: https://github.com/Acme/Tool.git

  - url: git@github.com:acme/lib.git
`
	git("init", "-q", "-b", "main")
	write(file)
	git("add", "-A")
	git("commit", "-qm", "one")
	if output, err := exec.Command("git", "init", "-q", "--bare", origin).CombinedOutput(); err != nil {
		t.Fatal(err, string(output))
	}
	git("remote", "add", "origin", origin)

	ctx := context.Background()
	repo := &Repository{path: path}
	expect := func(repository, want string) {
		t.Helper()
		repo.definitions.checked = time.Time{}
		if got, err := repo.DefinitionURL(ctx, repository); err != nil || got != want {
			t.Errorf("DefinitionURL(%q) = %q, %v, want %q", repository, got, err, want)
		}
	}
	// Nothing was pushed, so nothing can be linked to.
	expect("https://github.com/acme/tool", "")

	git("push", "-qu", "origin", "main")
	git("remote", "set-url", "origin", "https://me:secret@git.example.com/ci/control.git")
	page := "https://git.example.com/ci/control/f/" + git("rev-parse", "HEAD") + "/" + RegistryPath
	expect("https://github.com/acme/tool", page+"#L8")
	expect("https://github.com/acme/lib", page+"#L10")
	expect("https://github.com/acme/stranger", "")
	expect("https://git.example.com/ci/control", page)

	// A change that is not on the host yet would point at the wrong line.
	write("# One more line.\n" + file)
	expect("https://github.com/acme/tool", page+"#L8")
	git("commit", "-qam", "two")
	expect("https://github.com/acme/tool", page+"#L8")
}
