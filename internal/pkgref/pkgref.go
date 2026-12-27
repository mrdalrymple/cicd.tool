// Package pkgref holds the rules for naming and selecting packages.
package pkgref

import (
	"fmt"
	"regexp"
	"strings"
)

const (
	commitPrefix = "commit:"
	digestPrefix = "sha256:"
	// minCommitPrefix is the shortest commit prefix a selector accepts.
	minCommitPrefix = 7
	maxPartLength   = 128
)

var (
	// Names are directory names in the store, so they are lowercase (Windows
	// ignores case) and never start or end with a dot.
	part      = regexp.MustCompile(`^[a-z0-9]([a-z0-9._+-]*[a-z0-9_+-])?$`)
	commitHex = regexp.MustCompile(`^[0-9a-f]+$`)
	// Windows cannot create a file with these names, whatever the extension.
	reserved = regexp.MustCompile(`^(con|prn|aux|nul|com[0-9]|lpt[0-9])(\..*)?$`)
)

func validPart(value string) bool {
	return len(value) <= maxPartLength && part.MatchString(value) && !reserved.MatchString(value)
}

// ValidateName checks a package name, "namespace/name".
func ValidateName(name string) error {
	namespace, short, found := strings.Cut(name, "/")
	if !found || !validPart(namespace) || !validPart(short) {
		return fmt.Errorf("package name %q must be namespace/name in lowercase letters, numbers, '.', '_', '+' or '-'", name)
	}
	return nil
}

// ValidateLabel checks a version label. Labels cannot contain ':', so they are
// never mistaken for a commit or digest selector.
func ValidateLabel(label string) error {
	if !validPart(label) {
		return fmt.Errorf("package label %q must be lowercase letters, numbers, '.', '_', '+' or '-'", label)
	}
	return nil
}

// ValidateProfile checks a signing profile's name, which is part of file names
// in the store.
func ValidateProfile(name string) error {
	if !validPart(name) {
		return fmt.Errorf("signing profile %q must be lowercase letters, numbers, '.', '_', '+' or '-'", name)
	}
	return nil
}

// Selector picks one published package. Exactly one field is set.
type Selector struct {
	Label string
	// Commit is a full commit SHA or a unique prefix of one.
	Commit string
	// Digest is a full content digest, including "sha256:".
	Digest string
}

// ParseSelector reads a label, "commit:<sha>" or "sha256:<digest>".
func ParseSelector(value string) (Selector, error) {
	if rest, ok := strings.CutPrefix(value, commitPrefix); ok {
		rest = strings.ToLower(rest)
		if len(rest) < minCommitPrefix || len(rest) > 64 || !commitHex.MatchString(rest) {
			return Selector{}, fmt.Errorf("selector %q needs at least %d hexadecimal characters of a commit SHA", value, minCommitPrefix)
		}
		return Selector{Commit: rest}, nil
	}
	if rest, ok := strings.CutPrefix(value, digestPrefix); ok {
		if len(rest) != 64 || !commitHex.MatchString(rest) {
			return Selector{}, fmt.Errorf("selector %q needs a full 64-character digest", value)
		}
		return Selector{Digest: value}, nil
	}
	if err := ValidateLabel(value); err != nil {
		return Selector{}, err
	}
	return Selector{Label: value}, nil
}
