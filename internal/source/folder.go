package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/product"
	"app/internal/version"
)

// Folder is a Git repository on this machine whose files are built as they are.
// Nothing here talks to a remote or writes to the repository.
type Folder struct {
	// Top is the top folder of the repository.
	Top string
	// Repository is known by its remote, or by its path when it has none.
	Repository build.Repository
	// Commit is the one that the files are based on.
	Commit string
	// Exclude are folders that are not part of the files, such as one that builds
	// write to.
	Exclude []string
	// PipelineFile is the pipeline's path from Top, if it is not the default one.
	PipelineFile string

	git *Git
}

var _ build.WorkingTree = (*Folder)(nil)

// repositoryVariables are those that point Git at a repository, which it also
// sets for hooks. The folder says which repository it is, not they.
var repositoryVariables = []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_INDEX_FILE", "GIT_PREFIX", "GIT_COMMON_DIR",
	"GIT_OBJECT_DIRECTORY", "GIT_ALTERNATE_OBJECT_DIRECTORIES", "GIT_NAMESPACE"}

var errNoRepository = errors.New("not in a Git repository")

// OpenFolder opens the repository that a folder is in.
func OpenFolder(ctx context.Context, path string) (*Folder, error) {
	f, err := findFolder(ctx, path)
	if errors.Is(err, errNoRepository) {
		return nil, fmt.Errorf("%w; run 'git init' at the top of the project and commit its files", err)
	}
	if err != nil {
		return nil, err
	}
	commit, err := f.output(ctx, f.Top, "rev-parse", "--verify", "--quiet", "HEAD^{commit}")
	if f.Commit = strings.TrimSpace(commit); err != nil || f.Commit == "" {
		return nil, fmt.Errorf("the repository %q has no commit yet; commit its files first", f.Top)
	}
	f.Repository, err = f.identity(ctx)
	return f, err
}

// findFolder finds the top of the repository that a folder is in.
func findFolder(ctx context.Context, path string) (*Folder, error) {
	if info, err := os.Stat(path); err != nil {
		return nil, fmt.Errorf("open folder %q: %w", path, err)
	} else if !info.IsDir() {
		return nil, fmt.Errorf("%q is a file, not a folder", path)
	}
	env := slices.DeleteFunc(os.Environ(), func(entry string) bool {
		name, _, _ := strings.Cut(entry, "=")
		return slices.ContainsFunc(repositoryVariables, func(variable string) bool { return strings.EqualFold(variable, name) })
	})
	f := &Folder{git: &Git{env: append(env, "LC_ALL=C")}}
	top, err := f.output(ctx, path, "rev-parse", "--show-toplevel")
	if err != nil {
		if strings.Contains(err.Error(), "not a git repository") {
			return nil, fmt.Errorf("%q is %w", path, errNoRepository)
		}
		return nil, fmt.Errorf("find the repository of %q: %w", path, err)
	}
	f.Top = filepath.Clean(filepath.FromSlash(strings.TrimRight(top, "\r\n")))
	return f, nil
}

// identity says which repository this is. Clones with the same remote are the
// same one. Its HTTPS and SSH addresses are not: nothing says that they lead to
// one repository.
func (f *Folder) identity(ctx context.Context) (build.Repository, error) {
	listed, err := f.output(ctx, f.Top, "remote")
	if err != nil {
		return build.Repository{}, fmt.Errorf("list the remotes of %q: %w", f.Top, err)
	}
	if remotes := strings.Fields(listed); len(remotes) > 0 {
		remote := remotes[0]
		if slices.Contains(remotes, "origin") {
			remote = "origin"
		}
		// A remote may have no URL, and its URL may not be one that names a
		// repository. The folder's path does then.
		if address, err := f.output(ctx, f.Top, "config", "--get", "remote."+remote+".url"); err == nil {
			if repository, err := Describe(f.publicAddress(strings.TrimSpace(address))); err == nil {
				return repository, nil
			}
		}
	}
	name := f.Top
	if runtime.GOOS == "windows" {
		name = strings.ToLower(name)
	}
	hash := sha256.Sum256([]byte(name))
	return build.Repository{ID: "folder:" + hex.EncodeToString(hash[:8]), URL: f.Top, FullName: filepath.Base(f.Top)}, nil
}

// publicAddress is a remote's address in its normal form and without what may be
// a secret in it, because it is shown and stored.
func (f *Folder) publicAddress(address string) string {
	if !strings.Contains(address, "://") {
		colon, slash := strings.Index(address, ":"), strings.IndexAny(address, `/\`)
		if isLocalPath := filepath.IsAbs(address) || colon < 0 || slash >= 0 && slash < colon; isLocalPath {
			if !filepath.IsAbs(address) {
				address = filepath.Join(f.Top, filepath.FromSlash(address))
			}
		}
		return build.NormalizeRepositoryURL(address)
	}
	if parsed, err := url.Parse(address); err == nil && parsed.User != nil {
		user := parsed.User.Username()
		parsed.User = nil
		if parsed.Scheme == "ssh" && user != "" {
			parsed.User = url.User(user)
		}
		address = parsed.String()
	}
	return build.NormalizeRepositoryURL(address)
}

// Uncommitted reports whether the files differ from those of the commit.
func (f *Folder) Uncommitted(ctx context.Context) (bool, error) {
	// A status usually also saves what it learned in the repository's index.
	args := []string{"--no-optional-locks", "status", "--porcelain", "--untracked-files=normal", "--ignore-submodules=all", "--", "."}
	excluded, err := f.excluded()
	if err != nil {
		return false, err
	}
	for _, name := range excluded {
		args = append(args, ":(exclude,literal)"+name)
	}
	status, err := f.output(ctx, f.Top, args...)
	if err != nil {
		return false, fmt.Errorf("look for uncommitted changes in %q: %w", f.Top, err)
	}
	return strings.TrimSpace(status) != "", nil
}

// excluded returns the excluded folders that are in the repository, by their
// path from its top.
func (f *Folder) excluded() ([]string, error) {
	var names []string
	for _, folder := range f.Exclude {
		name, inside, err := f.Inside(folder)
		if err != nil {
			return nil, err
		}
		if inside && name != "." {
			names = append(names, name)
		}
	}
	return names, nil
}

// Inside returns the path of a file or folder from the top of the repository,
// with slashes, and whether it is in the repository at all. It need not exist.
func (f *Folder) Inside(path string) (name string, inside bool, err error) {
	path, err = realPath(path)
	if err != nil {
		return "", false, err
	}
	top, err := realPath(f.Top)
	if err != nil {
		return "", false, err
	}
	rel, err := filepath.Rel(top, path)
	if err != nil || !filepath.IsLocal(rel) {
		return "", false, nil // on another drive, or outside
	}
	return filepath.ToSlash(rel), true, nil
}

// realPath follows the links in as much of a path as exists.
func realPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve path %q: %w", path, err)
	}
	rest := ""
	for current := path; ; {
		resolved, err := filepath.EvalSymlinks(current)
		if err == nil {
			return filepath.Join(resolved, rest), nil
		}
		parent := filepath.Dir(current)
		if !errors.Is(err, fs.ErrNotExist) || parent == current {
			return "", fmt.Errorf("resolve path %q: %w", path, err)
		}
		rest = filepath.Join(filepath.Base(current), rest)
		current = parent
	}
}

// Unignored finds the repository that a folder is in, if any, and returns which
// of the files in that folder Git would offer to add. The names are paths from
// the top of the repository.
func Unignored(ctx context.Context, folder string, files ...string) (top string, names []string, err error) {
	f, err := findFolder(ctx, folder)
	if errors.Is(err, errNoRepository) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	for _, file := range files {
		name, inside, err := f.Inside(file)
		if err != nil {
			return "", nil, err
		}
		if !inside {
			continue
		}
		if ignored, err := f.Ignored(ctx, name); err != nil {
			return "", nil, err
		} else if !ignored {
			names = append(names, name)
		}
	}
	return f.Top, names, nil
}

// Ignored reports whether Git ignores a path in the repository.
func (f *Folder) Ignored(ctx context.Context, name string) (bool, error) {
	_, err := f.output(ctx, f.Top, "check-ignore", "--quiet", "--", name)
	var exited *exec.ExitError
	if errors.As(err, &exited) && exited.ExitCode() == 1 {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("ask Git whether it ignores %q: %w", name, err)
	}
	return true, nil
}

// BaseVersion returns the version of the commit that the files are based on.
func (f *Folder) BaseVersion(ctx context.Context) (version.Build, error) {
	directory, err := f.output(ctx, f.Top, "rev-parse", "--absolute-git-dir")
	if err != nil {
		return version.Build{}, fmt.Errorf("find the Git directory of %q: %w", f.Top, err)
	}
	pipelineFile := f.PipelineFile
	if pipelineFile == "" {
		pipelineFile = product.PipelineFile
	}
	return f.git.historyVersion(ctx, strings.TrimRight(directory, "\r\n"), f.Commit, pipelineFile)
}

// Copy makes a clone at the commit that the files are based on, and puts the
// files in it: the changed ones as they are, and without those Git ignores.
func (f *Folder) Copy(ctx context.Context, destination string) error {
	// Without links to the repository's own objects, which a stage that runs as
	// root could write to.
	if _, err := f.output(ctx, f.Top, "clone", "--quiet", "--no-checkout", "--no-hardlinks", f.Top, destination); err != nil {
		return fmt.Errorf("clone %q: %w", f.Top, err)
	}
	for _, args := range [][]string{{"update-ref", "--no-deref", "HEAD", f.Commit}, {"read-tree", f.Commit}} {
		if _, err := f.output(ctx, destination, args...); err != nil {
			return fmt.Errorf("prepare the copy of %q: %w", f.Top, err)
		}
	}
	listed, err := f.output(ctx, f.Top, "ls-files", "-z", "--cached", "--others", "--exclude-standard")
	if err != nil {
		return fmt.Errorf("list the files of %q: %w", f.Top, err)
	}
	excluded, err := f.excluded()
	if err != nil {
		return err
	}
	names := strings.Split(strings.TrimSuffix(listed, "\x00"), "\x00")
	// A file with a merge conflict is listed once for each side.
	slices.Sort(names)
	for _, name := range slices.Compact(names) {
		if err := ctx.Err(); err != nil {
			return err
		}
		// A slash at the end is another repository in this one.
		if name == "" || strings.HasSuffix(name, "/") || slices.ContainsFunc(excluded, func(folder string) bool {
			return name == folder || strings.HasPrefix(name, folder+"/")
		}) {
			continue
		}
		local := filepath.FromSlash(name)
		if !filepath.IsLocal(local) {
			return fmt.Errorf("the repository has a file named %q, which this system cannot copy", name)
		}
		if err := copyEntry(filepath.Join(f.Top, local), filepath.Join(destination, local)); err != nil {
			return fmt.Errorf("copy %s: %w", name, err)
		}
	}
	return nil
}

// copyEntry copies a file or link. One that is gone is left out, and the folder
// of a submodule is created empty, as a checkout does.
func copyEntry(source, destination string) error {
	info, err := os.Lstat(source)
	if errors.Is(err, fs.ErrNotExist) {
		return nil // deleted, but not committed
	}
	if err != nil {
		return err
	}
	if info.IsDir() {
		return os.MkdirAll(destination, 0o755)
	}
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return err
	}
	if info.Mode()&fs.ModeSymlink != 0 {
		target, err := os.Readlink(source)
		if err != nil {
			return err
		}
		return os.Symlink(target, destination)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("it is not a file, a folder or a link")
	}
	input, err := os.Open(source)
	if err != nil {
		return err
	}
	defer input.Close()
	output, err := os.OpenFile(destination, os.O_CREATE|os.O_EXCL|os.O_WRONLY, info.Mode().Perm())
	if err != nil {
		return err
	}
	_, err = io.Copy(output, input)
	return errors.Join(err, output.Close())
}

// output runs Git in a folder and returns what it prints, without its warnings.
func (f *Folder) output(ctx context.Context, folder string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, "git", append([]string{"-C", folder}, args...)...)
	command.Env = f.git.env
	command.WaitDelay = 5 * time.Second
	var output, problems bytes.Buffer
	command.Stdout, command.Stderr = &output, &problems
	err := command.Run()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil // Git itself succeeded
	}
	if errors.Is(err, exec.ErrNotFound) {
		return "", fmt.Errorf("this needs Git: %w", err)
	}
	if err != nil {
		if detail := strings.TrimSpace(problems.String()); detail != "" {
			err = fmt.Errorf("%w: %s", err, detail)
		}
		return "", err
	}
	return output.String(), nil
}
