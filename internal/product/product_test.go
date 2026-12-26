package product

import (
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// The name is typed only in this package, so that a rename starts here.
func TestNameIsNotTypedElsewhere(t *testing.T) {
	literal := regexp.MustCompile(`(?i)(^|[^a-z0-9])(` +
		regexp.QuoteMeta(Name) + `|` + regexp.QuoteMeta(DisplayName) + `)([^a-z0-9]|$)`)
	for _, root := range []string{"../../cmd", "../../internal"} {
		err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.IsDir() {
				if entry.Name() == "product" {
					return filepath.SkipDir
				}
				return nil
			}
			content, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			for index, line := range strings.Split(string(content), "\n") {
				if literal.MatchString(line) {
					t.Errorf("%s:%d types the product name; use package product: %s",
						filepath.ToSlash(path), index+1, strings.TrimSpace(line))
				}
			}
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
}

func TestBuildDescriptionShortensTheCommit(t *testing.T) {
	version, commit := Version, Commit
	t.Cleanup(func() { Version, Commit = version, commit })

	Version, Commit = "0.1.0", ""
	if got := BuildDescription(); got != "0.1.0" {
		t.Fatalf("without a commit: %q", got)
	}
	Version, Commit = "0.1.0", "1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b"
	if got := BuildDescription(); got != "0.1.0 (commit 1a2b3c4d5e6f)" {
		t.Fatalf("with a commit: %q", got)
	}
}
