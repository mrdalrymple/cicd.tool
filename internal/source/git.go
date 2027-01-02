package source

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"app/internal/activity"
	"app/internal/build"
	"app/internal/release"
)

type Git struct {
	Root       string
	Executable string
	// Authorization supplies HTTP credentials for a repository's remote, or
	// ok=false when none are configured, in which case Git uses whatever the
	// host gives it. It is only asked for commands that talk to the remote.
	Authorization func(repositoryURL string) (username, password string, ok bool, err error)
	// Activity is told of clones and fetches; nil is not.
	Activity *activity.Log

	// env is the environment of Git commands; nil is that of this process.
	env []string

	messagesMu sync.Mutex
	messages   map[string]string // first lines of commit messages, by commit
}

// maxMessages bounds the commit messages kept in memory.
const maxMessages = 10000

var mirrorLocks sync.Map

var _ build.RepositoryGit = (*Git)(nil)

// How long Git may talk to a remote. One that hangs must not hold up the checks
// and releases of other repositories for ever.
const (
	listTimeout  = time.Minute
	fetchTimeout = 10 * time.Minute
	cloneTimeout = time.Hour
)

// Refresh fetches a repository and reads its branches and default branch.
func (g *Git) Refresh(ctx context.Context, repositoryURL string) (build.Repository, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return build.Repository{}, err
	}
	unlock := lockMirror(mirror)
	defer unlock()
	if exists, err := mirrorExists(mirror); err != nil {
		return build.Repository{}, err
	} else if !exists {
		err = g.cloneMirror(ctx, mirror, repositoryURL)
		if err != nil {
			return build.Repository{}, err
		}
	} else if err := g.fetchMirror(ctx, mirror, repositoryURL); err != nil {
		return build.Repository{}, err
	}
	repository, err := g.readMirror(ctx, mirror, repositoryURL)
	if err != nil {
		return build.Repository{}, err
	}
	// The mirror's own HEAD is fixed at clone time, so ask the remote.
	head, err := g.remote(ctx, repositoryURL, "--git-dir", mirror, "ls-remote", "--symref", "origin", "HEAD")
	if err != nil {
		return build.Repository{}, fmt.Errorf("inspect repository default branch: %w: %s", err, strings.TrimSpace(string(head)))
	}
	repository.DefaultBranch = symrefBranch(string(head))
	return repository, nil
}

// Cloned reports whether there is a mirror of a repository.
func (g *Git) Cloned(repositoryURL string) (bool, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return false, err
	}
	return mirrorExists(mirror)
}

// Update is the cheap form of Refresh, for checking many repositories. It lists
// the remote's branches and tags in one request, and fetches only when they
// differ from the local copy. It does not ask for the default branch.
func (g *Git) Update(ctx context.Context, repositoryURL string) (build.Repository, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return build.Repository{}, err
	}
	// Without the lock, so that a slow host does not hold up the pages. Before a
	// clone, it finds an unreachable host without the clone's long time limit.
	output, err := g.remote(ctx, repositoryURL, "ls-remote", "--heads", "--tags", "--refs", "--", repositoryURL)
	if err != nil {
		return build.Repository{}, fmt.Errorf("list repository refs: %w: %s", err, strings.TrimSpace(string(output)))
	}
	remote := parseRefs(string(output))
	unlock := lockMirror(mirror)
	defer unlock()
	if exists, err := mirrorExists(mirror); err != nil {
		return build.Repository{}, err
	} else if !exists {
		if err := g.cloneMirror(ctx, mirror, repositoryURL); err != nil {
			return build.Repository{}, err
		}
		return g.readMirror(ctx, mirror, repositoryURL)
	}
	output, err = g.command(ctx, "--git-dir", mirror, "for-each-ref", "--format=%(objectname)%09%(refname)", "refs/heads", "refs/tags")
	if err != nil {
		return build.Repository{}, fmt.Errorf("list local refs: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if !maps.Equal(remote, parseRefs(string(output))) {
		if err := g.fetchMirror(ctx, mirror, repositoryURL); err != nil {
			return build.Repository{}, err
		}
	}
	return g.readMirror(ctx, mirror, repositoryURL)
}

// parseRefs reads "<object><tab><ref>" lines. Git may print warnings between
// them, which are skipped.
func parseRefs(output string) map[string]string {
	refs := map[string]string{}
	for _, line := range strings.Split(output, "\n") {
		object, ref, found := strings.Cut(strings.TrimRight(line, "\r"), "\t")
		if found && strings.HasPrefix(ref, "refs/") {
			refs[ref] = object
		}
	}
	return refs
}

func mirrorExists(mirror string) (bool, error) {
	_, err := os.Stat(mirror)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("inspect Git mirror: %w", err)
	}
	return true, nil
}

// cloneMirror clones next to the mirror's place and then moves the clone there,
// so that one cut short, for example by stopping the server, is not taken for a
// mirror.
func (g *Git) cloneMirror(ctx context.Context, mirror, repositoryURL string) (returnErr error) {
	if err := os.MkdirAll(g.Root, 0o700); err != nil {
		return fmt.Errorf("create Git cache directory: %w", err)
	}
	partial, err := os.MkdirTemp(g.Root, "cloning-")
	if err != nil {
		return fmt.Errorf("create Git clone directory: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(partial); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove Git clone directory: %w", err))
		}
	}()
	clone := filepath.Join(partial, "mirror")
	started := time.Now()
	g.record(ctx, repositoryURL, "", "Cloning"+activity.For(ctx)+".", nil)
	defer g.running(ctx, repositoryURL, "", "Cloning")()
	defer func() { g.record(ctx, repositoryURL, "", "Cloned in "+took(started)+".", returnErr) }()
	if output, err := g.remote(ctx, repositoryURL, "clone", "--mirror", "--quiet", repositoryURL, clone); err != nil {
		return fmt.Errorf("clone repository: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if err := os.Rename(clone, mirror); err != nil {
		// Another process may have cloned it meanwhile.
		if exists, statErr := mirrorExists(mirror); statErr == nil && exists {
			return nil
		}
		return fmt.Errorf("put Git mirror in place: %w", err)
	}
	return nil
}

// record tells what was done, or that it failed. A stopped server is no
// failure.
func (g *Git) record(ctx context.Context, repositoryURL, commit, done string, err error) {
	event := activity.Event{Component: activity.Git, Repository: repositoryURL, Commit: commit, Message: done}
	if err != nil {
		event.Problem = !errors.Is(ctx.Err(), context.Canceled)
		event.Message = "Failed: " + err.Error()
	}
	g.Activity.Record(ctx, event)
}

// running tells that something goes on until the returned function is called.
func (g *Git) running(ctx context.Context, repositoryURL, commit, what string) (finished func()) {
	return g.Activity.Start(ctx, activity.Event{Component: activity.Git, Repository: repositoryURL, Commit: commit,
		Message: what + activity.For(ctx) + "."})
}

func took(started time.Time) string {
	elapsed := time.Since(started)
	if elapsed < 10*time.Second {
		return elapsed.Round(100 * time.Millisecond).String()
	}
	return elapsed.Round(time.Second).String()
}

func (g *Git) fetchMirror(ctx context.Context, mirror, repositoryURL string) (returnErr error) {
	started := time.Now()
	defer g.running(ctx, repositoryURL, "", "Fetching")()
	defer func() { g.record(ctx, repositoryURL, "", "Fetched in "+took(started)+activity.For(ctx)+".", returnErr) }()
	remote, err := g.command(ctx, "--git-dir", mirror, "remote", "get-url", "origin")
	if err != nil {
		return fmt.Errorf("inspect Git mirror origin: %w: %s", err, strings.TrimSpace(string(remote)))
	}
	if strings.TrimSpace(string(remote)) != strings.TrimSpace(repositoryURL) {
		return fmt.Errorf("Git mirror origin does not match repository URL")
	}
	if output, err := g.remote(ctx, repositoryURL, "--git-dir", mirror, "fetch", "--prune", "origin"); err != nil {
		return fmt.Errorf("fetch repository refs: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}

// readMirror returns a repository with the branches of its mirror.
func (g *Git) readMirror(ctx context.Context, mirror, repositoryURL string) (build.Repository, error) {
	refs, err := g.command(ctx, "--git-dir", mirror, "for-each-ref",
		"--format=%(refname:strip=2)%00%(objectname)", "refs/heads")
	if err != nil {
		return build.Repository{}, fmt.Errorf("inspect repository branches: %w: %s", err, strings.TrimSpace(string(refs)))
	}
	repository, err := Describe(repositoryURL)
	if err != nil {
		return build.Repository{}, err
	}
	repository.UpdatedAt = time.Now().UTC()
	for _, line := range strings.Split(strings.TrimSpace(string(refs)), "\n") {
		if line == "" {
			continue
		}
		name, head, ok := strings.Cut(line, "\x00")
		if !ok || name == "" || head == "" {
			return build.Repository{}, fmt.Errorf("Git returned an invalid branch reference")
		}
		repository.Branches = append(repository.Branches, build.Branch{Name: name, Head: head})
	}
	return repository, nil
}

// Describe returns what a repository's URL alone says about it.
func Describe(repositoryURL string) (build.Repository, error) {
	id, fullName, err := repositoryIdentity(repositoryURL)
	return build.Repository{ID: id, URL: strings.TrimSpace(repositoryURL), FullName: fullName}, err
}

// ResolveRef refreshes the repository mirror and resolves a branch, tag, HEAD,
// or abbreviated commit SHA to a full commit SHA.
func (g *Git) ResolveRef(ctx context.Context, repositoryURL, ref string) (string, error) {
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.HasPrefix(ref, "-") || strings.ContainsAny(ref, " \t\r\n") {
		return "", fmt.Errorf("invalid ref %q", ref)
	}
	if _, err := g.Refresh(ctx, repositoryURL); err != nil {
		return "", err
	}
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return "", err
	}
	unlock := lockMirror(mirror)
	defer unlock()

	// Prefer branches, then tags, so a name is never mistaken for an abbreviated SHA.
	candidates := []string{"refs/heads/" + ref, "refs/tags/" + ref, ref}
	var lastOutput []byte
	for _, candidate := range candidates {
		output, err := g.command(ctx, "--git-dir", mirror, "rev-parse", "--verify", "--quiet", candidate+"^{commit}")
		if err == nil {
			return strings.TrimSpace(string(output)), nil
		}
		lastOutput = output
	}
	if detail := strings.TrimSpace(string(lastOutput)); detail != "" {
		return "", fmt.Errorf("resolve ref %q: %s", ref, detail)
	}
	return "", fmt.Errorf("ref %q does not match a branch, tag, or commit in %s", ref, repositoryURL)
}

func (g *Git) EnsureCommit(ctx context.Context, repositoryURL, commit string) error {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return err
	}
	unlock := lockMirror(mirror)
	defer unlock()

	// A webhook may come before anything else needed the repository.
	if exists, err := mirrorExists(mirror); err != nil {
		return err
	} else if !exists {
		if err := g.cloneMirror(ctx, mirror, repositoryURL); err != nil {
			return err
		}
	}
	if _, err := g.command(ctx, "--git-dir", mirror, "cat-file", "-e", commit+"^{commit}"); err == nil {
		return nil
	}
	started := time.Now()
	finished := g.running(ctx, repositoryURL, commit, "Fetching a commit")
	output, err := g.remote(ctx, repositoryURL, "--git-dir", mirror, "fetch", "--no-tags", "origin", commit)
	finished()
	if err != nil {
		err = fmt.Errorf("fetch event commit %q: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	g.record(ctx, repositoryURL, commit, fmt.Sprintf("Fetched commit %.12s in %s%s.", commit, took(started), activity.For(ctx)), err)
	if err != nil {
		return err
	}
	if output, err := g.command(ctx, "--git-dir", mirror, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return fmt.Errorf("event commit %q is unavailable after fetch: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	return nil
}

// Tags returns the tags of the mirror that point at commits.
func (g *Git) Tags(ctx context.Context, repositoryURL string) ([]release.GitTag, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return nil, err
	}
	unlock := lockMirror(mirror)
	defer unlock()
	// For an annotated tag the starred fields are those of what it points at.
	output, err := g.command(ctx, "--git-dir", mirror, "for-each-ref",
		"--format=%(refname:strip=2)%00%(objectname)%00%(objecttype)%00%(*objectname)%00%(*objecttype)", "refs/tags")
	if err != nil {
		return nil, fmt.Errorf("list tags: %w: %s", err, strings.TrimSpace(string(output)))
	}
	var tags []release.GitTag
	for _, line := range strings.Split(strings.TrimRight(string(output), "\r\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\x00")
		if len(fields) != 5 {
			return nil, fmt.Errorf("Git returned an invalid tag reference")
		}
		switch {
		case fields[2] == "commit":
			tags = append(tags, release.GitTag{Name: fields[0], Commit: fields[1], Object: fields[1]})
		case fields[4] == "commit":
			tags = append(tags, release.GitTag{Name: fields[0], Commit: fields[3], Object: fields[1]})
		}
	}
	return tags, nil
}

// BranchesContaining returns the branches of the mirror that a commit is on.
func (g *Git) BranchesContaining(ctx context.Context, repositoryURL, commit string) ([]string, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return nil, err
	}
	unlock := lockMirror(mirror)
	defer unlock()
	output, err := g.command(ctx, "--git-dir", mirror, "for-each-ref", "--contains", commit, "--format=%(refname:strip=2)", "refs/heads")
	if err != nil {
		return nil, fmt.Errorf("list branches containing %q: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	return strings.Fields(string(output)), nil
}

func (g *Git) Commits(ctx context.Context, repositoryURL, branch string) ([]build.Commit, error) {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return nil, err
	}
	unlock := lockMirror(mirror)
	defer unlock()

	output, err := g.command(ctx, "--git-dir", mirror, "log", "--max-count=100",
		"--format=%H%x00%s%x00%an%x00%aI", "refs/heads/"+branch)
	if err != nil {
		return nil, fmt.Errorf("list commits for branch %q: %w: %s", branch, err, strings.TrimSpace(string(output)))
	}
	commits := make([]build.Commit, 0)
	for _, line := range strings.Split(strings.TrimSpace(string(output)), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Split(line, "\x00")
		if len(fields) != 4 {
			return nil, fmt.Errorf("Git returned an invalid commit for branch %q", branch)
		}
		authoredAt, err := time.Parse(time.RFC3339, fields[3])
		if err != nil {
			return nil, fmt.Errorf("parse commit time for %q: %w", fields[0], err)
		}
		commits = append(commits, build.Commit{
			SHA: fields[0], Message: fields[1], Author: fields[2], AuthoredAt: authoredAt.UTC(),
		})
	}
	return commits, nil
}

// CommitMessage returns the first line of a commit's message, or found=false
// when the local copy does not have the commit. It is cheap to ask again, since
// a commit never changes, and it does not wait for a clone or fetch to end.
func (g *Git) CommitMessage(ctx context.Context, repositoryURL, commit string) (message string, found bool, err error) {
	g.messagesMu.Lock()
	message, found = g.messages[commit]
	g.messagesMu.Unlock()
	if found {
		return message, true, nil
	}
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return "", false, err
	}
	if exists, err := mirrorExists(mirror); err != nil || !exists {
		return "", false, err
	}
	if _, err := g.command(ctx, "--git-dir", mirror, "cat-file", "-e", commit+"^{commit}"); err != nil {
		return "", false, ctx.Err()
	}
	output, err := g.command(ctx, "--git-dir", mirror, "log", "--max-count=1", "--format=%s", commit+"^{commit}", "--")
	if err != nil {
		return "", false, fmt.Errorf("read the message of commit %q: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	message = strings.TrimSpace(string(output))
	g.messagesMu.Lock()
	defer g.messagesMu.Unlock()
	if g.messages == nil || len(g.messages) >= maxMessages {
		g.messages = make(map[string]string)
	}
	g.messages[commit] = message
	return message, true, nil
}

func (g *Git) Checkout(ctx context.Context, repositoryURL, commit, destination string) error {
	mirror, err := g.mirrorPath(repositoryURL)
	if err != nil {
		return err
	}
	unlock := lockMirror(mirror)
	defer unlock()
	if output, err := g.command(ctx, "clone", "--no-checkout", "--quiet", mirror, destination); err != nil {
		return fmt.Errorf("clone local repository: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if output, err := g.command(ctx, "-C", destination, "checkout", "--quiet", "--detach", commit); err != nil {
		return fmt.Errorf("checkout commit %q: %w: %s", commit, err, strings.TrimSpace(string(output)))
	}
	return nil
}

func (g *Git) ValidatePipeline(ctx context.Context, repositoryURL, commit string) (returnErr error) {
	if err := g.EnsureCommit(ctx, repositoryURL, commit); err != nil {
		return fmt.Errorf("ensure pipeline commit %q is available: %w", commit, err)
	}
	root, err := os.MkdirTemp("", "pipeline-check-")
	if err != nil {
		return fmt.Errorf("create temporary pipeline checkout: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove temporary pipeline checkout: %w", err))
		}
	}()
	checkout := filepath.Join(root, "checkout")
	if err := g.Checkout(ctx, repositoryURL, commit, checkout); err != nil {
		return fmt.Errorf("checkout pipeline commit %q: %w", commit, err)
	}
	if _, _, err := build.LoadPipeline(checkout); err != nil {
		var validationErr *build.PipelineValidationError
		if errors.As(err, &validationErr) {
			return fmt.Errorf("repository commit %s: %w", commit, err)
		}
		return err
	}
	return nil
}

func lockMirror(path string) func() {
	value, _ := mirrorLocks.LoadOrStore(path, &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

func (g *Git) mirrorPath(repositoryURL string) (string, error) {
	if strings.TrimSpace(g.Root) == "" {
		return "", fmt.Errorf("Git cache directory is not configured")
	}
	if err := validateRepositoryURL(repositoryURL); err != nil {
		return "", err
	}
	hash := sha256.Sum256([]byte(strings.TrimSpace(repositoryURL)))
	return filepath.Join(g.Root, hex.EncodeToString(hash[:])), nil
}

// symrefBranch reads the branch from "ls-remote --symref" output, which starts
// "ref: refs/heads/<branch>\tHEAD". A detached remote HEAD has no such line.
func symrefBranch(output string) string {
	for _, line := range strings.Split(output, "\n") {
		if target, ok := strings.CutPrefix(line, "ref: refs/heads/"); ok {
			branch, _, _ := strings.Cut(target, "\t")
			return branch
		}
	}
	return ""
}

func repositoryIdentity(repositoryURL string) (string, string, error) {
	raw := strings.TrimSpace(repositoryURL)
	if err := validateRepositoryURL(raw); err != nil {
		return "", "", err
	}
	parsed, err := url.Parse(raw)
	repositoryPath := ""
	if err == nil && strings.Contains(raw, "://") {
		repositoryPath = parsed.Path
	} else if at := strings.LastIndex(raw, "@"); at >= 0 {
		if colon := strings.Index(raw[at:], ":"); colon >= 0 {
			repositoryPath = raw[at+colon+1:]
		}
	}
	if repositoryPath == "" {
		repositoryPath = filepath.ToSlash(filepath.Base(raw))
	}
	repositoryPath = strings.TrimSuffix(strings.TrimRight(repositoryPath, "/"), ".git")
	fullName := strings.TrimPrefix(repositoryPath, "/")
	if fullName == "" {
		fullName = path.Base(repositoryPath)
	}
	hash := sha256.Sum256([]byte(strings.TrimSpace(repositoryURL)))
	return "git:" + hex.EncodeToString(hash[:8]), fullName, nil
}

func validateRepositoryURL(repositoryURL string) error {
	raw := strings.TrimSpace(repositoryURL)
	if raw == "" {
		return fmt.Errorf("repository URL is required")
	}
	if strings.ContainsAny(raw, "?#") {
		return fmt.Errorf("repository URL must not contain a query or fragment")
	}
	parsed, err := url.Parse(raw)
	if err != nil && !isSCPRemote(raw) {
		return fmt.Errorf("invalid repository URL")
	}
	if err == nil && parsed.User != nil {
		if _, hasPassword := parsed.User.Password(); hasPassword || parsed.Scheme != "ssh" {
			return fmt.Errorf("repository URL must not contain embedded credentials")
		}
	}
	return nil
}

func isSCPRemote(raw string) bool {
	at := strings.Index(raw, "@")
	colon := strings.Index(raw, ":")
	slash := strings.IndexAny(raw, `/\`)
	return at > 0 && colon > at && (slash < 0 || colon < slash) && !strings.Contains(raw, "://")
}

func (g *Git) command(ctx context.Context, args ...string) ([]byte, error) {
	return g.run(ctx, nil, args...)
}

func (g *Git) run(ctx context.Context, env []string, args ...string) ([]byte, error) {
	executable := g.Executable
	if executable == "" {
		executable = "git"
	}
	command := exec.CommandContext(ctx, executable, args...)
	if command.Env = env; env == nil {
		command.Env = g.env
	}
	// Helpers that Git started may outlive it and keep the output open.
	command.WaitDelay = 5 * time.Second
	output, err := command.CombinedOutput()
	if errors.Is(err, exec.ErrWaitDelay) && ctx.Err() == nil {
		err = nil // Git itself succeeded
	}
	return output, err
}

// remote runs a Git command that talks to the repository's remote, giving it
// the configured credential when there is one.
func (g *Git) remote(ctx context.Context, repositoryURL string, args ...string) ([]byte, error) {
	timeout := fetchTimeout
	if slices.Contains(args, "clone") {
		timeout = cloneTimeout
	} else if slices.Contains(args, "ls-remote") {
		timeout = listTimeout
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	if g.Authorization == nil {
		return g.run(ctx, nil, args...)
	}
	username, password, ok, err := g.Authorization(repositoryURL)
	if err != nil {
		return nil, fmt.Errorf("read credential for %s: %w", repositoryURL, err)
	}
	if !ok {
		return g.run(ctx, nil, args...)
	}
	env, applied, err := authorizedEnvironment(os.Environ(), repositoryURL, username, password)
	if err != nil {
		return nil, err
	}
	if !applied {
		return g.run(ctx, nil, args...)
	}
	output, err := g.run(ctx, env, args...)
	if err != nil {
		// The output becomes part of an error that is logged and shown.
		output = bytes.ReplaceAll(output, []byte(password), []byte("***"))
	}
	return output, err
}

// authorizedEnvironment adds an Authorization header for the repository's host
// as Git configuration in the environment, so the secret is in no argument
// list, URL or config file. The header is scoped to the host's URL: Git sends
// it nowhere else. Only http(s) remotes take it; others (ssh) return applied
// false and keep using their own keys.
func authorizedEnvironment(environ []string, repositoryURL, username, password string) (env []string, applied bool, err error) {
	parsed, err := url.Parse(strings.TrimSpace(repositoryURL))
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, false, nil
	}
	if username == "" || password == "" {
		return nil, false, fmt.Errorf("the Git read credential needs a username and a secret")
	}
	count := 0
	env = make([]string, 0, len(environ)+3)
	for _, entry := range environ {
		if value, ok := strings.CutPrefix(entry, "GIT_CONFIG_COUNT="); ok {
			if count, err = strconv.Atoi(value); err != nil || count < 0 {
				return nil, false, fmt.Errorf("GIT_CONFIG_COUNT is %q, which is not a count", value)
			}
			continue
		}
		env = append(env, entry)
	}
	header := "Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte(username+":"+password))
	env = append(env,
		fmt.Sprintf("GIT_CONFIG_KEY_%d=http.%s://%s/.extraHeader", count, parsed.Scheme, parsed.Host),
		fmt.Sprintf("GIT_CONFIG_VALUE_%d=%s", count, header),
		fmt.Sprintf("GIT_CONFIG_COUNT=%d", count+1),
	)
	return env, true, nil
}
