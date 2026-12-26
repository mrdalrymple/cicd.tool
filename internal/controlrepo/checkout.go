package controlrepo

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

// EnsureCheckout makes path a checkout of the control repo at remote. A path
// that does not exist, or is an empty directory, gets a fresh clone. A checkout
// of remote is left for Sync to update. A checkout of another remote is
// replaced only when it holds no local work (no uncommitted changes and no
// commits that are on no remote); otherwise it is refused, naming the path. A
// directory that is not a checkout is never touched.
//
// A clone is made beside path and checked before it is moved into place, so a
// failed or invalid clone leaves path as it was. replaced is the origin of the
// checkout that was replaced, or "".
func EnsureCheckout(ctx context.Context, path, remote string) (replaced string, err error) {
	remote = strings.TrimSpace(remote)
	if remote == "" {
		return "", fmt.Errorf("control repo URL is empty")
	}
	if strings.HasPrefix(remote, "-") {
		return "", fmt.Errorf("control repo URL %q must not start with '-'", remote)
	}
	path, err = filepath.Abs(path)
	if err != nil {
		return "", fmt.Errorf("resolve control repo path: %w", err)
	}
	entries, err := os.ReadDir(path)
	switch {
	case errors.Is(err, os.ErrNotExist):
		return "", cloneInto(ctx, path, remote, false)
	case err != nil:
		return "", fmt.Errorf("inspect control repo path %q: %w", path, err)
	case len(entries) == 0:
		return "", cloneInto(ctx, path, remote, true)
	}
	existing := &Repository{path: path}
	if top, err := existing.run(ctx, "rev-parse", "--show-toplevel"); err != nil || !samePath(strings.TrimSpace(string(top)), path) {
		return "", fmt.Errorf("control repo path %q is not empty and is not a Git checkout; move it away or choose another path", path)
	}
	origin, err := existing.RemoteURL(ctx)
	if err != nil {
		return "", err
	}
	if normalizeRemote(origin) == normalizeRemote(remote) {
		return "", nil
	}
	if err := existing.ensureNoLocalWork(ctx); err != nil {
		return "", fmt.Errorf("control repo checkout %q is a clone of %s, not %s, and %w; push or discard that work, or move the checkout away", path, origin, remote, err)
	}
	if err := cloneInto(ctx, path, remote, true); err != nil {
		return "", err
	}
	return origin, nil
}

// ensureNoLocalWork fails when the checkout has uncommitted or untracked
// changes, or commits that no remote-tracking branch contains.
func (r *Repository) ensureNoLocalWork(ctx context.Context) error {
	status, err := r.run(ctx, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("its state cannot be read: %w", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		return fmt.Errorf("it has uncommitted changes")
	}
	unpushed, err := r.run(ctx, "log", "--oneline", "--branches", "--not", "--remotes")
	if err != nil {
		return fmt.Errorf("its commits cannot be compared with its remote: %w", err)
	}
	if strings.TrimSpace(string(unpushed)) != "" {
		return fmt.Errorf("it has commits that are not pushed")
	}
	return nil
}

// cloneInto clones remote beside path, checks that it reads as a control repo,
// and then puts it at path, replacing what is there when replace is set.
func cloneInto(ctx context.Context, path, remote string, replace bool) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return fmt.Errorf("create parent directory for control repo %q: %w", path, err)
	}
	suffix := make([]byte, 4)
	if _, err := rand.Read(suffix); err != nil {
		return fmt.Errorf("name a temporary clone: %w", err)
	}
	staging := path + ".clone-" + hex.EncodeToString(suffix)
	command := exec.CommandContext(ctx, "git", "clone", "--quiet", "--", remote, staging)
	// Never wait for a password prompt: a server has nobody to answer it.
	command.Env = append(os.Environ(), "GIT_TERMINAL_PROMPT=0", "GCM_INTERACTIVE=never")
	if output, err := command.CombinedOutput(); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("clone control repo from %s: %w: %s", remote, err, strings.TrimSpace(string(output)))
	}
	if _, err := readRegistry(filepath.Join(staging, RegistryPath)); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("%s is not a usable control repo: %w", remote, err)
	}
	if replace {
		if err := os.RemoveAll(path); err != nil {
			_ = os.RemoveAll(staging)
			return fmt.Errorf("remove the previous control repo checkout %q: %w", path, err)
		}
	}
	if err := os.Rename(staging, path); err != nil {
		_ = os.RemoveAll(staging)
		return fmt.Errorf("move the control repo clone into %q: %w", path, err)
	}
	return nil
}

func samePath(a, b string) bool {
	a, b = filepath.Clean(filepath.FromSlash(a)), filepath.Clean(filepath.FromSlash(b))
	if resolved, err := filepath.EvalSymlinks(a); err == nil {
		a = resolved
	}
	if resolved, err := filepath.EvalSymlinks(b); err == nil {
		b = resolved
	}
	return strings.EqualFold(a, b)
}

// scpLikeRemote matches Git's user@host:path form.
var scpLikeRemote = regexp.MustCompile(`^[A-Za-z0-9._~-]+@[A-Za-z0-9.-]+:[^/\\]`)

// ValidateRemoteURL accepts the remote forms a server may clone from a URL that
// someone typed into a web form: https, http, ssh and git URLs and Git's
// user@host:path form. It refuses local paths and file URLs, so the form cannot
// read the server's own directories, and anything else Git would run a helper
// for.
func ValidateRemoteURL(raw string) error {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return fmt.Errorf("enter the control repo's Git URL")
	}
	if strings.HasPrefix(raw, "-") || strings.ContainsAny(raw, " \t\r\n") {
		return fmt.Errorf("%q is not a Git URL", raw)
	}
	if scpLikeRemote.MatchString(raw) && !strings.Contains(raw, "://") {
		return nil
	}
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Host == "" {
		return fmt.Errorf("%q is not a Git URL; use https://host/owner/repo.git or git@host:owner/repo.git", raw)
	}
	if _, hasPassword := parsed.User.Password(); hasPassword ||
		(parsed.User != nil && strings.HasPrefix(strings.ToLower(parsed.Scheme), "http")) {
		return fmt.Errorf("the URL must not hold credentials: they would be saved in config.yaml; give Git its credentials another way")
	}
	switch strings.ToLower(parsed.Scheme) {
	case "https", "http", "ssh", "git":
		return nil
	default:
		return fmt.Errorf("Git URLs with scheme %q cannot be used here; use https, ssh or git", parsed.Scheme)
	}
}
