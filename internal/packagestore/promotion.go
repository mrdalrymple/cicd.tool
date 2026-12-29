package packagestore

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"app/internal/pkgref"
)

// ErrReleased means a version was already promoted from another commit.
var ErrReleased = errors.New("the version has already been released from another commit")

// Origin is the package that a promoted package was promoted from, and the
// promotion that did it. The store keeps it, because it decides which released
// package stands in for an ordinary one.
type Origin struct {
	// Entry is the name of the entry it was promoted from.
	Entry string `json:"entry"`
	// RunID is the build that published that entry, and Promotion the run that
	// promoted it.
	RunID     string `json:"run_id"`
	Promotion string `json:"promotion_run_id"`
	// Trigger says where the promotion was asked for, such as "web".
	Trigger string `json:"trigger,omitempty"`
	// Tag is the Git tag that asked for it, if one did. The tag may have been
	// moved or deleted since.
	Tag        string    `json:"tag,omitempty"`
	PromotedAt time.Time `json:"promoted_at"`
}

// lineage returns the names an entry goes by when looking for what was promoted
// from the same package: its own, and those of what it was promoted from.
func (e Entry) lineage() []string {
	names := []string{e.Name}
	for _, origin := range e.PromotedFrom {
		names = append(names, origin.Entry)
	}
	return names
}

// Promoted returns the newest package of a label set that was promoted from an
// entry, or the entry itself when it is in that set already. For an entry of
// another promotion's set it looks for one promoted from the same package.
func (l Local) Promoted(ctx context.Context, set, name, entry string) (Entry, error) {
	pkg, err := l.Load(ctx, name)
	if err != nil {
		return Entry{}, err
	}
	wanted := []string{entry}
	for _, candidate := range pkg.Entries {
		if candidate.Name != entry {
			continue
		}
		if candidate.LabelSet == set {
			return candidate, nil
		}
		wanted = candidate.lineage()
	}
	for _, candidate := range pkg.Entries { // newest first
		if candidate.LabelSet == set && slices.ContainsFunc(candidate.lineage(), func(name string) bool {
			return slices.Contains(wanted, name)
		}) {
			return candidate, nil
		}
	}
	return Entry{}, fmt.Errorf("%w: nothing in %q was promoted from %s %s", ErrNotFound, set, name, entry)
}

// addOrigin records another package that an existing entry was promoted from:
// two builds of a commit can give the same contents once promoted.
func addOrigin(directory string, entry Entry, origin Origin) (Entry, error) {
	if slices.ContainsFunc(entry.PromotedFrom, func(known Origin) bool { return known.Entry == origin.Entry }) {
		return entry, nil
	}
	entry.PromotedFrom = append(slices.Clone(entry.PromotedFrom), origin)
	encoded, err := json.MarshalIndent(entry.Manifest, "", "  ")
	if err != nil {
		return Entry{}, fmt.Errorf("encode manifest: %w", err)
	}
	if err := replaceFile(filepath.Join(directory, entry.Name, manifestFile), encoded); err != nil {
		return Entry{}, fmt.Errorf("record what entry %s was promoted from: %w", entry.Name, err)
	}
	return entry, nil
}

// CheckRelease fails with ErrReleased when a promotion set's version label
// already names a package of another commit.
func (l Local) CheckRelease(ctx context.Context, set, name, version, commit string) error {
	current, err := l.ResolveIn(ctx, set, name, version)
	if errors.Is(err, ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if !strings.EqualFold(current.Commit, commit) {
		return fmt.Errorf("%w: %s@%s in %q came from commit %s, not %s", ErrReleased, name, version, set, current.Commit, commit)
	}
	return nil
}

// ReleaseLabel points a promotion set's version label at a promoted entry. The
// label is locked: it only ever moves to another package of the same commit, as
// when a build is promoted again with a renewed certificate.
func (l Local) ReleaseLabel(ctx context.Context, name, version, entry string) error {
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	if err := pkgref.ValidateLabel(version); err != nil {
		return err
	}
	target, err := readEntry(directory, entry)
	if err != nil {
		return fmt.Errorf("label package %q: %w", name, err)
	}
	if target.LabelSet == OrdinaryLabels {
		return fmt.Errorf("label package %q: entry %s was not promoted", name, entry)
	}
	labels := labelDir(directory, target.LabelSet)
	if err := os.MkdirAll(labels, 0o755); err != nil {
		return fmt.Errorf("create label directory: %w", err)
	}
	path := filepath.Join(labels, version)
	// O_EXCL makes one of two commits releasing the same version at once win.
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_, writeErr := file.WriteString(entry)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return fmt.Errorf("label package %q as %q: %w", name, version, err)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("label package %q as %q: %w", name, version, err)
	}
	if err := l.CheckRelease(ctx, target.LabelSet, name, version, target.Commit); err != nil {
		return err
	}
	if err := replaceFile(path, []byte(entry)); err != nil {
		return fmt.Errorf("label package %q as %q: %w", name, version, err)
	}
	return nil
}
