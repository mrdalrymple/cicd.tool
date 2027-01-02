// Package packagestore keeps published packages in a directory shared by every
// repository's builds. The directory is the source of truth for packages, their
// labels and their owners.
//
//	<root>/<namespace>/<name>/
//	  owner.json
//	  labels/<label>                 names the entry the label points to
//	  labels/.<set>/<label>          the same, in another label set
//	  <commit12>-<digest12>/         or <commit12>-<digest12>-<profile>/ if signed
//	    manifest.json
//	    files/                       the package contents, or instead
//	    archive.zip, archive.tar.zst them in one archive
//	    download.zip                 a zip kept for downloads, if asked for
package packagestore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"app/internal/pkgref"
)

// ErrNotFound means no published package matches a name and selector.
var ErrNotFound = errors.New("package not found")

const (
	ownerFile    = "owner.json"
	labelsDir    = "labels"
	manifestFile = "manifest.json"
	filesDir     = "files"
	// tempPrefix starts names being written; no package part or label may.
	tempPrefix = ".tmp-"
)

// ProfileNone is the signing profile of a package that no profile signed.
const ProfileNone = "none"

// OrdinaryLabels is the label set of every ordinary build, whichever profile
// signed its packages. Promotions to a profile use the set of that name.
const OrdinaryLabels = ""

// File is one file of a published package.
type File struct {
	Path   string `json:"path"`
	SHA256 string `json:"sha256"`
	Size   int64  `json:"size"`
}

// Manifest describes one published package.
type Manifest struct {
	Package     string    `json:"package"`
	Digest      string    `json:"digest"`
	Commit      string    `json:"commit"`
	Repository  string    `json:"repository"`
	RunID       string    `json:"run_id"`
	PublishedAt time.Time `json:"published_at"`
	Files       []File    `json:"files"`
	// Archive is the method the files are stored with; empty for loose files.
	Archive string `json:"archive,omitempty"`
	// Profile is the signing profile the package was made with, or ProfileNone.
	Profile string `json:"profile"`
	// LabelSet is the set of labels that may point at this package, and the one
	// in which a commit selector finds it.
	LabelSet string `json:"label_set,omitempty"`
	// PromotedFrom is what a promoted package came from; empty for the package
	// of an ordinary build.
	PromotedFrom []Origin `json:"promoted_from,omitempty"`
	// Local says that the package comes from a build of a folder on someone's
	// machine, and Uncommitted that its files were not those of Commit.
	Local       bool `json:"local,omitempty"`
	Uncommitted bool `json:"uncommitted,omitempty"`
}

// Entry is one published package and where it is stored.
type Entry struct {
	Manifest
	// Name is the entry's directory name, which labels refer to.
	Name string
	// Dir holds the contents of a version stored as loose files. Use Extract
	// or ReadFile, which work however it is stored.
	Dir string
}

// Package is everything the store knows about one package name.
type Package struct {
	Name  string
	Owner string
	// Entries is ordered newest first.
	Entries []Entry
	Labels  []Label
}

// Label is a name for one entry. Each label set has its own names.
type Label struct {
	Set  string
	Name string
	// Entry is the name of the entry the label points to.
	Entry string
}

// Publication is a package ready to be stored.
type Publication struct {
	Package    string
	Repository string
	Commit     string
	RunID      string
	// Source is a directory holding exactly the package contents.
	Source string
	// Storage says how to store them; the zero value keeps loose files.
	Storage Policy
	// Profile is the signing profile used; empty means ProfileNone.
	Profile string
	// LabelSet is OrdinaryLabels unless the package comes from a promotion.
	LabelSet string
	// Origin is what a promotion promoted; nil for an ordinary build. Its time
	// is set when it is stored.
	Origin *Origin
	// Local and Uncommitted are those of the manifest.
	Local, Uncommitted bool
}

// Local is a package store in a local or mounted directory.
type Local struct {
	Root string
	Now  func() time.Time
}

type owner struct {
	Repository string `json:"repository"`
}

// RepositoryIdentity is how a publisher is recorded and compared: its remote
// URL without credentials or a ".git" suffix.
func RepositoryIdentity(repositoryURL string) string {
	value := strings.TrimRight(strings.TrimSpace(repositoryURL), `/\`)
	if parsed, err := url.Parse(value); err == nil && parsed.Scheme != "" && parsed.Host != "" {
		parsed.Scheme = strings.ToLower(parsed.Scheme)
		parsed.Host = strings.ToLower(parsed.Host)
		parsed.User = nil
		parsed.RawQuery, parsed.Fragment = "", ""
		value = parsed.String()
	}
	return strings.TrimSuffix(value, ".git")
}

func (l Local) packageDir(name string) (string, error) {
	if strings.TrimSpace(l.Root) == "" {
		return "", fmt.Errorf("package store directory is not configured")
	}
	if err := pkgref.ValidateName(name); err != nil {
		return "", err
	}
	return filepath.Join(l.Root, filepath.FromSlash(name)), nil
}

// Claim makes a repository the owner of an unowned package name, and fails when
// another repository owns it.
func (l Local) Claim(ctx context.Context, name, repositoryURL string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	identity := RepositoryIdentity(repositoryURL)
	if identity == "" {
		return fmt.Errorf("package %q: the publishing repository has no URL", name)
	}
	if err := os.MkdirAll(directory, 0o755); err != nil {
		return fmt.Errorf("create package directory: %w", err)
	}
	encoded, err := json.Marshal(owner{Repository: identity})
	if err != nil {
		return fmt.Errorf("encode package owner: %w", err)
	}
	// O_EXCL makes exactly one of several concurrent first publishers win.
	file, err := os.OpenFile(filepath.Join(directory, ownerFile), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_, writeErr := file.Write(encoded)
		if err := errors.Join(writeErr, file.Close()); err != nil {
			return fmt.Errorf("record owner of package %q: %w", name, err)
		}
		return nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return fmt.Errorf("record owner of package %q: %w", name, err)
	}
	current, err := readOwner(directory)
	if err != nil {
		return fmt.Errorf("package %q: %w", name, err)
	}
	if current != identity {
		return fmt.Errorf("package %q is owned by %s, not %s; transfer it to publish from this repository", name, current, identity)
	}
	return nil
}

// Transfer gives an existing package to another repository.
func (l Local) Transfer(ctx context.Context, name, repositoryURL string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	if _, err := readOwner(directory); err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("%w: %s", ErrNotFound, name)
		}
		return fmt.Errorf("package %q: %w", name, err)
	}
	identity := RepositoryIdentity(repositoryURL)
	if identity == "" {
		return fmt.Errorf("a repository URL is required")
	}
	encoded, err := json.Marshal(owner{Repository: identity})
	if err != nil {
		return fmt.Errorf("encode package owner: %w", err)
	}
	return replaceFile(filepath.Join(directory, ownerFile), encoded)
}

func readOwner(directory string) (string, error) {
	data, err := os.ReadFile(filepath.Join(directory, ownerFile))
	if err != nil {
		return "", fmt.Errorf("read package owner: %w", err)
	}
	var value owner
	if err := json.Unmarshal(data, &value); err != nil {
		return "", fmt.Errorf("read package owner: %w", err)
	}
	return value.Repository, nil
}

// Publish stores a package. Publishing the same contents from the same commit
// in the same profile again returns the existing entry unchanged.
func (l Local) Publish(ctx context.Context, publication Publication) (Entry, error) {
	profile := cmp.Or(publication.Profile, ProfileNone)
	if err := pkgref.ValidateProfile(profile); err != nil {
		return Entry{}, fmt.Errorf("publish package %q: %w", publication.Package, err)
	}
	if publication.LabelSet != OrdinaryLabels {
		if err := pkgref.ValidateProfile(publication.LabelSet); err != nil {
			return Entry{}, fmt.Errorf("publish package %q: label set: %w", publication.Package, err)
		}
	}
	if (publication.LabelSet == OrdinaryLabels) != (publication.Origin == nil) {
		return Entry{}, fmt.Errorf("publish package %q: a promoted package needs both a label set and what it was promoted from", publication.Package)
	}
	if err := l.Claim(ctx, publication.Package, publication.Repository); err != nil {
		return Entry{}, err
	}
	directory, err := l.packageDir(publication.Package)
	if err != nil {
		return Entry{}, err
	}
	if len(publication.Commit) < 12 {
		return Entry{}, fmt.Errorf("publish package %q: a full commit SHA is required", publication.Package)
	}
	// Assemble beside the destination, then rename, so that readers never see
	// part of a package.
	temporary, err := os.MkdirTemp(directory, tempPrefix)
	if err != nil {
		return Entry{}, fmt.Errorf("create package staging directory: %w", err)
	}
	defer os.RemoveAll(temporary)
	staged := filepath.Join(temporary, filesDir)
	if err := copyTree(publication.Source, staged); err != nil {
		return Entry{}, fmt.Errorf("copy package %q: %w", publication.Package, err)
	}
	digest, files, err := Digest(staged)
	if err != nil {
		return Entry{}, fmt.Errorf("digest package %q: %w", publication.Package, err)
	}
	if len(files) == 0 {
		return Entry{}, fmt.Errorf("package %q contains no files", publication.Package)
	}
	now := time.Now
	if l.Now != nil {
		now = l.Now
	}
	manifest := Manifest{
		Package: publication.Package, Digest: digest, Commit: strings.ToLower(publication.Commit),
		Repository: RepositoryIdentity(publication.Repository), RunID: publication.RunID,
		PublishedAt: now().UTC(), Files: files, Profile: profile, LabelSet: publication.LabelSet,
		Local: publication.Local, Uncommitted: publication.Uncommitted,
	}
	if publication.Origin != nil {
		origin := *publication.Origin
		origin.PromotedAt = manifest.PublishedAt
		manifest.PromotedFrom = []Origin{origin}
	}
	switch publication.Storage.Method {
	case "", MethodNone:
	case MethodZip, MethodTarZstd:
		manifest.Archive = publication.Storage.Method
		pending := Entry{Manifest: manifest, Dir: staged}
		if err := writeArchive(ctx, pending, publication.Storage, manifest.PublishedAt); err != nil {
			return Entry{}, fmt.Errorf("archive package %q: %w", publication.Package, err)
		}
		if err := os.RemoveAll(staged); err != nil {
			return Entry{}, fmt.Errorf("archive package %q: %w", publication.Package, err)
		}
	default:
		return Entry{}, fmt.Errorf("publish package %q: unknown storage method %q", publication.Package, publication.Storage.Method)
	}
	encoded, err := json.MarshalIndent(manifest, "", "  ")
	if err != nil {
		return Entry{}, fmt.Errorf("encode manifest: %w", err)
	}
	if err := os.WriteFile(filepath.Join(temporary, manifestFile), encoded, 0o644); err != nil {
		return Entry{}, fmt.Errorf("write manifest: %w", err)
	}
	// MkdirTemp creates a private directory; a shared store must be readable.
	if err := os.Chmod(temporary, 0o755); err != nil {
		return Entry{}, fmt.Errorf("open up package directory: %w", err)
	}
	name := EntryName(manifest.Commit, digest, profile)
	destination := filepath.Join(directory, name)
	if renameErr := os.Rename(temporary, destination); renameErr != nil {
		existing, err := readEntry(directory, name)
		if err != nil {
			return Entry{}, fmt.Errorf("store package %q: %w", publication.Package, errors.Join(renameErr, err))
		}
		if existing.Digest != digest || existing.Commit != manifest.Commit {
			return Entry{}, fmt.Errorf("store package %q: %s already holds different contents", publication.Package, destination)
		}
		if existing.Profile != profile || existing.LabelSet != manifest.LabelSet {
			return Entry{}, fmt.Errorf("store package %q: %s is already published with profile %q and label set %q",
				publication.Package, destination, existing.Profile, existing.LabelSet)
		}
		if len(manifest.PromotedFrom) > 0 {
			return addOrigin(directory, existing, manifest.PromotedFrom[0])
		}
		return existing, nil
	}
	return Entry{Manifest: manifest, Name: name, Dir: filepath.Join(destination, filesDir)}, nil
}

// EntryName is the name of the entry holding the contents with a digest that a
// commit published in a signing profile, or "" when the commit or digest is too
// short to be one. Unsigned packages have no suffix, as before profiles existed.
func EntryName(commit, digest, profile string) string {
	hash := strings.TrimPrefix(digest, "sha256:")
	if len(commit) < 12 || len(hash) < 12 {
		return ""
	}
	name := commit[:12] + "-" + hash[:12]
	if profile != "" && profile != ProfileNone {
		name += "-" + profile
	}
	return name
}

// labelDir is where a label set keeps its labels. Other sets are hidden
// directories, which no label can be named like.
func labelDir(directory, set string) string {
	if set == OrdinaryLabels {
		return filepath.Join(directory, labelsDir)
	}
	return filepath.Join(directory, labelsDir, "."+set)
}

// SetLabel points a label at the entry of an ordinary build, moving it if it
// already exists. It refuses a promoted entry, whose labels are locked: only
// ReleaseLabel sets those.
func (l Local) SetLabel(ctx context.Context, name, label, entry string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	if err := pkgref.ValidateLabel(label); err != nil {
		return err
	}
	target, err := readEntry(directory, entry)
	if err != nil {
		return fmt.Errorf("label package %q: %w", name, err)
	}
	if target.LabelSet != OrdinaryLabels {
		return fmt.Errorf("label package %q: %s was promoted to %q, and the labels of promoted packages are locked; only a promotion sets them", name, entry, target.LabelSet)
	}
	labels := labelDir(directory, OrdinaryLabels)
	if err := os.MkdirAll(labels, 0o755); err != nil {
		return fmt.Errorf("create label directory: %w", err)
	}
	if err := replaceFile(filepath.Join(labels, label), []byte(entry)); err != nil {
		return fmt.Errorf("label package %q as %q: %w", name, label, err)
	}
	return nil
}

// Resolve returns the published package a selector picks for an ordinary build.
func (l Local) Resolve(ctx context.Context, name, selector string) (Entry, error) {
	return l.ResolveIn(ctx, OrdinaryLabels, name, selector)
}

// ResolveIn returns the published package a selector picks in a label set.
// Labels and commits are looked up in that set. A digest names exact content in
// any set, but when several entries hold it, one of that set is preferred.
func (l Local) ResolveIn(ctx context.Context, set, name, selector string) (Entry, error) {
	if err := ctx.Err(); err != nil {
		return Entry{}, err
	}
	if set != OrdinaryLabels {
		if err := pkgref.ValidateProfile(set); err != nil {
			return Entry{}, fmt.Errorf("label set: %w", err)
		}
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return Entry{}, err
	}
	parsed, err := pkgref.ParseSelector(selector)
	if err != nil {
		return Entry{}, err
	}
	notFound := fmt.Errorf("%w: %s@%s", ErrNotFound, name, selector)
	if parsed.Label != "" {
		data, err := os.ReadFile(filepath.Join(labelDir(directory, set), parsed.Label))
		if errors.Is(err, fs.ErrNotExist) {
			return Entry{}, notFound
		}
		if err != nil {
			return Entry{}, fmt.Errorf("read label %s@%s: %w", name, selector, err)
		}
		entry, err := readEntry(directory, strings.TrimSpace(string(data)))
		if err != nil {
			return Entry{}, fmt.Errorf("label %s@%s: %w", name, selector, err)
		}
		return entry, nil
	}
	entries, err := readEntries(directory)
	if err != nil {
		return Entry{}, fmt.Errorf("package %q: %w", name, err)
	}
	var match *Entry
	for index := range entries {
		entry := &entries[index]
		if parsed.Digest != "" && entry.Digest != parsed.Digest {
			continue
		}
		if parsed.Commit != "" && (entry.LabelSet != set || !strings.HasPrefix(entry.Commit, parsed.Commit)) {
			continue
		}
		if match == nil || parsed.Digest != "" && match.LabelSet != set && entry.LabelSet == set {
			match = entry
		} else if parsed.Commit != "" && entry.Commit != match.Commit {
			return Entry{}, fmt.Errorf("%s@%s is ambiguous: it matches commits %s and %s", name, selector, match.Commit, entry.Commit)
		}
	}
	if match == nil {
		return Entry{}, notFound
	}
	return *match, nil
}

// Load returns one package.
func (l Local) Load(ctx context.Context, name string) (Package, error) {
	if err := ctx.Err(); err != nil {
		return Package{}, err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return Package{}, err
	}
	current, err := readOwner(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return Package{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err != nil {
		return Package{}, fmt.Errorf("package %q: %w", name, err)
	}
	result := Package{Name: name, Owner: current}
	if result.Entries, err = readEntries(directory); err != nil {
		return Package{}, fmt.Errorf("package %q: %w", name, err)
	}
	if result.Labels, err = readLabels(directory, name); err != nil {
		return Package{}, err
	}
	return result, nil
}

// List returns every package in the store, ordered by name.
func (l Local) List(ctx context.Context) ([]Package, error) {
	names, err := l.Names(ctx)
	if err != nil {
		return nil, err
	}
	packages := make([]Package, 0, len(names))
	for _, name := range names {
		loaded, err := l.Load(ctx, name)
		if err != nil {
			return nil, err
		}
		packages = append(packages, loaded)
	}
	return packages, nil
}

func readEntry(directory, name string) (Entry, error) {
	if !isEntryName(name) {
		return Entry{}, fmt.Errorf("invalid package entry %q", name)
	}
	data, err := os.ReadFile(filepath.Join(directory, name, manifestFile))
	if err != nil {
		return Entry{}, fmt.Errorf("read manifest of entry %s: %w", name, err)
	}
	var manifest Manifest
	if err := json.Unmarshal(data, &manifest); err != nil {
		return Entry{}, fmt.Errorf("read manifest of entry %s: %w", name, err)
	}
	// Packages published before profiles existed were never signed.
	manifest.Profile = cmp.Or(manifest.Profile, ProfileNone)
	return Entry{Manifest: manifest, Name: name, Dir: filepath.Join(directory, name, filesDir)}, nil
}

// readEntries returns a package's entries, newest first.
func readEntries(directory string) ([]Entry, error) {
	children, err := os.ReadDir(directory)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("list entries: %w", err)
	}
	var entries []Entry
	for _, child := range children {
		if !isEntry(child) {
			continue
		}
		entry, err := readEntry(directory, child.Name())
		if err != nil {
			return nil, err
		}
		entries = append(entries, entry)
	}
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].PublishedAt.After(entries[j].PublishedAt) })
	return entries, nil
}

// Digest returns the digest of a directory's file paths and contents, and the
// files it covers. Permission bits are left out so that hosts agree.
func Digest(root string) (string, []File, error) {
	var files []File
	err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if entry.IsDir() {
			return nil
		}
		if !entry.Type().IsRegular() {
			return fmt.Errorf("package contains the non-regular file %q", path)
		}
		relative, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		hash := sha256.New()
		size, copyErr := io.Copy(hash, file)
		if err := errors.Join(copyErr, file.Close()); err != nil {
			return err
		}
		files = append(files, File{Path: filepath.ToSlash(relative), SHA256: hex.EncodeToString(hash.Sum(nil)), Size: size})
		return nil
	})
	if err != nil {
		return "", nil, err
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	total := sha256.New()
	for _, file := range files {
		fmt.Fprintf(total, "%s\x00%d\x00%s\x00", file.Path, file.Size, file.SHA256)
	}
	return "sha256:" + hex.EncodeToString(total.Sum(nil)), files, nil
}

func copyTree(source, destination string) error {
	return filepath.WalkDir(source, func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		relative, err := filepath.Rel(source, path)
		if err != nil {
			return err
		}
		target := filepath.Join(destination, relative)
		if entry.IsDir() {
			return os.MkdirAll(target, 0o755)
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.Mode().IsRegular() {
			return fmt.Errorf("refusing to copy non-regular file %q", path)
		}
		in, err := os.Open(path)
		if err != nil {
			return err
		}
		defer in.Close()
		// Keep the executable bit for consumers on the same kind of host.
		out, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm()|0o444)
		if err != nil {
			return err
		}
		_, copyErr := io.Copy(out, in)
		return errors.Join(copyErr, out.Close())
	})
}

// replaceFile writes a file in one step, so readers see the old or new content.
func replaceFile(path string, data []byte) error {
	temporary, err := os.CreateTemp(filepath.Dir(path), tempPrefix)
	if err != nil {
		return err
	}
	defer os.Remove(temporary.Name())
	_, writeErr := temporary.Write(data)
	if err := errors.Join(writeErr, temporary.Chmod(0o644), temporary.Close()); err != nil {
		return err
	}
	return os.Rename(temporary.Name(), path)
}

// DeleteEntry removes one published version and the labels that point to it. Only
// a store that one user has for local builds may lose versions this way.
func (l Local) DeleteEntry(ctx context.Context, name, entry string) error {
	stored, err := l.Entry(ctx, name, entry)
	if err != nil {
		return err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	labels, err := readLabels(directory, name)
	if err != nil {
		return err
	}
	for _, label := range labels {
		if label.Entry != stored.Name {
			continue
		}
		if err := os.Remove(filepath.Join(labelDir(directory, label.Set), label.Name)); err != nil {
			return fmt.Errorf("remove label %s@%s: %w", name, label.Name, err)
		}
	}
	// Renamed first, so that readers never see part of a version.
	doomed, err := os.MkdirTemp(directory, tempPrefix)
	if err != nil {
		return fmt.Errorf("remove %s of package %q: %w", entry, name, err)
	}
	moveErr := os.Rename(filepath.Join(directory, entry), filepath.Join(doomed, entry))
	if err := errors.Join(moveErr, os.RemoveAll(doomed)); err != nil {
		return fmt.Errorf("remove %s of package %q: %w", entry, name, err)
	}
	return nil
}

// Delete removes a package with all its versions, labels and its owner. Like
// DeleteEntry it is only for a store of local builds.
func (l Local) Delete(ctx context.Context, name string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	directory, err := l.packageDir(name)
	if err != nil {
		return err
	}
	if _, err := os.Stat(filepath.Join(directory, ownerFile)); errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err := os.RemoveAll(directory); err != nil {
		return fmt.Errorf("remove package %q: %w", name, err)
	}
	// Fails, as it should, while the namespace has other packages.
	_ = os.Remove(filepath.Dir(directory))
	return nil
}
