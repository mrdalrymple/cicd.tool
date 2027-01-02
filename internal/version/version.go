// Package version works out a build's version from its commit.
//
// A target repository states its intended version, major.minor.hotfix, in a
// version file. The build number appended to it is the version height: how
// many first-parent commits since the version last changed. Everything here
// depends only on the commit, never on the branch, tags, the clock or the
// database, so a commit has one version on every branch and the result can
// always be worked out again.
package version

import (
	"bytes"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

// DefaultFile is where the version file is looked for when the pipeline does
// not name one: a plain VERSION file at the repository root, a common
// convention that is not tied to this tool.
const DefaultFile = "VERSION"

// commitDigits is how much of the commit the full form carries. It is fixed,
// not Git's variable abbreviation, so the full form never changes as the
// repository grows.
const commitDigits = 12

// ErrNone means that a commit states no version.
var ErrNone = errors.New("the commit states no version")

// Number is the intended version a version file states.
type Number struct {
	Major, Minor, Hotfix int
}

func (n Number) String() string {
	return fmt.Sprintf("%d.%d.%d", n.Major, n.Minor, n.Hotfix)
}

// Parse reads a version file: one line holding three non-negative whole
// numbers separated by dots, such as "1.4.12". Surrounding whitespace, a
// trailing line break of either kind and a UTF-8 byte-order mark are ignored.
func Parse(content []byte) (Number, error) {
	text := strings.TrimSpace(string(bytes.TrimPrefix(content, []byte("\xef\xbb\xbf"))))
	if text == "" {
		return Number{}, fmt.Errorf("the version file is empty; write the version as major.minor.hotfix, such as 1.0.0")
	}
	parts := strings.Split(text, ".")
	if len(parts) != 3 {
		return Number{}, fmt.Errorf("version %q must be major.minor.hotfix, such as 1.0.0", firstLine(text))
	}
	var values [3]int
	for i, part := range parts {
		value, err := parsePart(part)
		if err != nil {
			return Number{}, fmt.Errorf("version %q must be major.minor.hotfix, such as 1.0.0: %w", firstLine(text), err)
		}
		values[i] = value
	}
	return Number{Major: values[0], Minor: values[1], Hotfix: values[2]}, nil
}

func parsePart(part string) (int, error) {
	if part == "" {
		return 0, fmt.Errorf("a part is empty")
	}
	for _, char := range part {
		if char < '0' || char > '9' {
			return 0, fmt.Errorf("%q is not a whole number", part)
		}
	}
	if len(part) > 1 && part[0] == '0' {
		// "1.04.0" and "1.4.0" would be two spellings of one version.
		return 0, fmt.Errorf("%q has a leading zero", part)
	}
	value, err := strconv.Atoi(part)
	if err != nil {
		return 0, fmt.Errorf("%q is too large", part)
	}
	return value, nil
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(text, "\n")
	return strings.TrimSpace(line)
}

// Build is a build's resolved version.
type Build struct {
	Number Number
	// Height counts the first-parent commits since the version last changed;
	// the commit that changes it has height 0.
	Height int
	Commit string
	// Local says that the build is of the files in a folder that are based on
	// Commit, which may have changed since.
	Local bool
}

// String is the numeric form, such as "1.4.12.7", for tools that accept only
// numbers. Two branches can reach the same height, so it can repeat across
// commits.
func (b Build) String() string {
	return fmt.Sprintf("%s.%d", b.Number, b.Height)
}

// Full is the unique form, such as "1.4.12.7+3f2a1bc04d9e". That of a local
// build, which ends in ".local", is not unique.
func (b Build) Full() string {
	commit := b.Commit
	if len(commit) > commitDigits {
		commit = commit[:commitDigits]
	}
	full := b.String() + "+" + commit
	if b.Local {
		full += ".local"
	}
	return full
}

// FileFromPipeline returns the version file a pipeline names under
// versioning.file, or DefaultFile when it names none. It reads only that key
// and tolerates anything else, because it is used on old commits whose
// pipelines need not pass today's validation; ok is false when the document is
// not readable at all.
func FileFromPipeline(content []byte) (path string, ok bool) {
	var doc struct {
		Versioning struct {
			File string `yaml:"file"`
		} `yaml:"versioning"`
	}
	if err := yaml.Unmarshal(content, &doc); err != nil {
		return "", false
	}
	if file := strings.TrimSpace(doc.Versioning.File); file != "" {
		return file, true
	}
	return DefaultFile, true
}

// Resolve works out the version of commits[0], the build's commit, from
// commits, which run from it back along first parents. The height counts how
// many of the later commits state the same version, stopping at the first that
// states another or none. at returns the version a commit states, with ok
// false when it states none (no pipeline, no version file, or one that does not
// parse); the build's commit must state one.
func Resolve(commits []string, at func(commit string) (Number, bool, error)) (Build, error) {
	if len(commits) == 0 {
		return Build{}, fmt.Errorf("no commits to count")
	}
	current, ok, err := at(commits[0])
	if err != nil {
		return Build{}, err
	}
	if !ok {
		return Build{}, fmt.Errorf("%w: %s", ErrNone, commits[0])
	}
	build := Build{Number: current, Commit: commits[0]}
	for _, commit := range commits[1:] {
		previous, ok, err := at(commit)
		if err != nil {
			return Build{}, err
		}
		if !ok || previous != current {
			break
		}
		build.Height++
	}
	return build, nil
}
