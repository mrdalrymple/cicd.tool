package packagestore

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"app/internal/pkgref"
)

// Summary is what is known about a package without reading its versions, so
// that listing many packages stays cheap.
type Summary struct {
	Name     string
	Owner    string
	Labels   []Label
	Versions int
}

// Names returns the name of every package in the store, in order.
func (l Local) Names(ctx context.Context) ([]string, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if strings.TrimSpace(l.Root) == "" {
		return nil, fmt.Errorf("package store directory is not configured")
	}
	owners, err := filepath.Glob(filepath.Join(l.Root, "*", "*", ownerFile))
	if err != nil {
		return nil, fmt.Errorf("list packages in %q: %w", l.Root, err)
	}
	// Glob reads "[" in the root as a pattern, which would hide every package.
	if len(owners) == 0 && strings.ContainsAny(l.Root, "*?[") {
		return nil, fmt.Errorf("package store directory %q must not contain '*', '?' or '['", l.Root)
	}
	names := make([]string, 0, len(owners))
	for _, path := range owners {
		directory := filepath.Dir(path)
		names = append(names, filepath.Base(filepath.Dir(directory))+"/"+filepath.Base(directory))
	}
	sort.Strings(names)
	return names, nil
}

// Summarize returns one package without reading its manifests.
func (l Local) Summarize(ctx context.Context, name string) (Summary, error) {
	if err := ctx.Err(); err != nil {
		return Summary{}, err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return Summary{}, err
	}
	current, err := readOwner(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return Summary{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err != nil {
		return Summary{}, fmt.Errorf("package %q: %w", name, err)
	}
	result := Summary{Name: name, Owner: current}
	if result.Labels, err = readLabels(directory, name); err != nil {
		return Summary{}, err
	}
	children, err := os.ReadDir(directory)
	if err != nil {
		return Summary{}, fmt.Errorf("list versions of %q: %w", name, err)
	}
	for _, child := range children {
		if isEntry(child) {
			result.Versions++
		}
	}
	return result, nil
}

// Entry returns one published version of a package by its entry name.
func (l Local) Entry(ctx context.Context, name, entry string) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	if err := pkgref.ValidateName(name); err != nil {
		return Entry{}, fmt.Errorf("%w: %w", ErrNotFound, err)
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return Entry{}, err
	}
	if !isEntryName(entry) {
		return Entry{}, fmt.Errorf("%w: %s version %q", ErrNotFound, name, entry)
	}
	found, err := readEntry(directory, entry)
	if errors.Is(err, fs.ErrNotExist) {
		return Entry{}, fmt.Errorf("%w: %s version %s", ErrNotFound, name, entry)
	}
	return found, err
}

// isEntryName reports whether a name can be a directory inside a package.
func isEntryName(name string) bool {
	return name != "" && name == filepath.Base(name) && !strings.HasPrefix(name, ".")
}

func isEntry(child fs.DirEntry) bool {
	return child.IsDir() && child.Name() != labelsDir && !strings.HasPrefix(child.Name(), ".")
}

// readLabels returns a package's labels in every set, the ordinary set first.
func readLabels(directory, name string) ([]Label, error) {
	children, err := os.ReadDir(filepath.Join(directory, labelsDir))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return nil, fmt.Errorf("list labels of %q: %w", name, err)
	}
	sets := []string{OrdinaryLabels}
	for _, child := range children {
		// Files with a leading dot are labels still being written.
		if set, hidden := strings.CutPrefix(child.Name(), "."); hidden && child.IsDir() {
			sets = append(sets, set)
		}
	}
	var result []Label
	for _, set := range sets {
		labels, err := os.ReadDir(labelDir(directory, set))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return nil, fmt.Errorf("list labels of %q: %w", name, err)
		}
		for _, label := range labels {
			if strings.HasPrefix(label.Name(), ".") {
				continue
			}
			data, err := os.ReadFile(filepath.Join(labelDir(directory, set), label.Name()))
			if err != nil {
				return nil, fmt.Errorf("read label %s@%s: %w", name, label.Name(), err)
			}
			result = append(result, Label{Set: set, Name: label.Name(), Entry: strings.TrimSpace(string(data))})
		}
	}
	return result, nil
}
