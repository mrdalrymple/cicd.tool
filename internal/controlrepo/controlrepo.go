package controlrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"gopkg.in/yaml.v3"
)

const RegistryPath = "repositories.yaml"

type Repository struct {
	path string
	mu   sync.Mutex
}

type Registry struct {
	Repositories []Registration `yaml:"repositories"`
}

type Registration struct {
	URL string `yaml:"url"`
}

func Open(path string) (*Repository, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("control repo path is empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve control repo path: %w", err)
	}
	repo := &Repository{path: absolutePath}
	if _, err := repo.run(context.Background(), "rev-parse", "--is-inside-work-tree"); err != nil {
		return nil, fmt.Errorf("control repo path %q is not a Git checkout: %w", absolutePath, err)
	}
	return repo, nil
}

func (r *Repository) Path() string {
	return r.path
}

func (r *Repository) RemoteURL(ctx context.Context) (string, error) {
	output, err := r.run(ctx, "remote", "get-url", "origin")
	if err != nil {
		return "", fmt.Errorf("read control repo origin URL: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (r *Repository) MatchesRemote(ctx context.Context, candidate string) (bool, error) {
	remote, err := r.RemoteURL(ctx)
	if err != nil {
		return false, err
	}
	return normalizeRemote(remote) == normalizeRemote(candidate), nil
}

func (r *Repository) Head(ctx context.Context) (string, error) {
	output, err := r.run(ctx, "rev-parse", "HEAD")
	if err != nil {
		return "", fmt.Errorf("read control repo HEAD: %w", err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (r *Repository) Repositories(context.Context) ([]Registration, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	registry, err := readRegistry(filepath.Join(r.path, RegistryPath))
	if err != nil {
		return nil, err
	}
	return append([]Registration(nil), registry.Repositories...), nil
}

func (r *Repository) Sync(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()

	if err := r.ensureClean(ctx); err != nil {
		return err
	}
	if _, err := r.run(ctx, "fetch", "--prune", "origin"); err != nil {
		return fmt.Errorf("fetch control repo: %w", err)
	}
	upstream, err := r.run(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}")
	if err != nil {
		if _, headErr := r.run(ctx, "rev-parse", "--verify", "HEAD"); headErr != nil {
			refs, refsErr := r.run(ctx, "for-each-ref", "--format=%(refname)", "refs/remotes/origin")
			if refsErr == nil && strings.TrimSpace(string(refs)) == "" {
				return nil
			}
		}
		return fmt.Errorf("resolve control repo upstream branch: %w", err)
	}
	upstreamName := strings.TrimSpace(string(upstream))
	if _, err := r.run(ctx, "merge", "--ff-only", upstreamName); err != nil {
		return fmt.Errorf("fast-forward control repo from %q: %w", upstreamName, err)
	}
	return nil
}

func (r *Repository) Register(ctx context.Context, repositoryURL string) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	repositoryURL = strings.TrimSpace(repositoryURL)
	if repositoryURL == "" {
		return false, fmt.Errorf("repository URL is empty")
	}
	if err := r.ensureClean(ctx); err != nil {
		return false, err
	}

	registryPath := filepath.Join(r.path, RegistryPath)
	registry, err := readRegistry(registryPath)
	if err != nil {
		return false, err
	}
	for _, registered := range registry.Repositories {
		if normalizeRemote(registered.URL) == normalizeRemote(repositoryURL) {
			return false, nil
		}
	}
	registry.Repositories = append(registry.Repositories, Registration{URL: repositoryURL})
	data, err := yaml.Marshal(registry)
	if err != nil {
		return false, fmt.Errorf("encode control repo registry: %w", err)
	}
	if err := os.WriteFile(registryPath, data, 0o600); err != nil {
		return false, fmt.Errorf("write control repo registry %q: %w", registryPath, err)
	}
	if output, err := r.run(ctx, "diff", "--check"); err != nil {
		return false, fmt.Errorf("validate control repo change: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if _, err := r.run(ctx, "add", "--", RegistryPath); err != nil {
		return false, fmt.Errorf("stage control repo registry: %w", err)
	}
	if output, err := r.run(ctx, "diff", "--cached", "--check"); err != nil {
		return false, fmt.Errorf("validate staged control repo change: %w: %s", err, strings.TrimSpace(string(output)))
	}
	message := "Track repository " + repositoryURL
	if _, err := r.run(ctx, "commit", "-m", message, "--only", "--", RegistryPath); err != nil {
		return false, fmt.Errorf("commit control repo registry: %w", err)
	}
	if _, err := r.run(ctx, "push"); err != nil {
		if _, upstreamErr := r.run(ctx, "rev-parse", "--abbrev-ref", "--symbolic-full-name", "@{upstream}"); upstreamErr != nil {
			if _, pushErr := r.run(ctx, "push", "--set-upstream", "origin", "HEAD"); pushErr == nil {
				return true, nil
			} else {
				return false, fmt.Errorf("push control repo commit (local commit is retained): %w", pushErr)
			}
		}
		return false, fmt.Errorf("push control repo commit (local commit is retained): %w", err)
	}
	return true, nil
}

func (r *Repository) ensureClean(ctx context.Context) error {
	status, err := r.run(ctx, "status", "--porcelain", "--untracked-files=normal")
	if err != nil {
		return fmt.Errorf("inspect control repo checkout: %w", err)
	}
	if strings.TrimSpace(string(status)) != "" {
		return fmt.Errorf("control repo checkout has local changes; commit or stash them before syncing")
	}
	return nil
}

func (r *Repository) run(ctx context.Context, args ...string) ([]byte, error) {
	commandArgs := append([]string{"-C", r.path}, args...)
	output, err := exec.CommandContext(ctx, "git", commandArgs...).CombinedOutput()
	if err != nil {
		return output, fmt.Errorf("git %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(string(output)))
	}
	return output, nil
}

func readRegistry(path string) (Registry, error) {
	registry := Registry{Repositories: []Registration{}}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return registry, nil
	}
	if err != nil {
		return Registry{}, fmt.Errorf("read control repo registry %q: %w", path, err)
	}
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&registry); err != nil {
		return Registry{}, fmt.Errorf("parse control repo registry %q: %w", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err != nil {
			return Registry{}, fmt.Errorf("parse trailing YAML in control repo registry %q: %w", path, err)
		}
		return Registry{}, fmt.Errorf("parse control repo registry %q: expected exactly one YAML document", path)
	}
	if registry.Repositories == nil {
		registry.Repositories = []Registration{}
	}
	return registry, nil
}

func normalizeRemote(raw string) string {
	raw = strings.TrimSpace(raw)
	if !strings.Contains(raw, "://") {
		if at := strings.Index(raw, "@"); at >= 0 {
			if colon := strings.Index(raw[at+1:], ":"); colon >= 0 {
				host := strings.ToLower(raw[at+1 : at+1+colon])
				path := raw[at+colon+2:]
				return normalizeRemotePath(host, path)
			}
		}
	}
	parsed, err := url.Parse(raw)
	if err == nil && parsed.Host != "" {
		return normalizeRemotePath(parsed.Host, parsed.Path)
	}
	return strings.TrimSuffix(strings.TrimRight(raw, "/"), ".git")
}

func normalizeRemotePath(host, path string) string {
	path = strings.TrimPrefix(path, "/")
	path = strings.TrimSuffix(strings.TrimRight(path, "/"), ".git")
	return strings.ToLower(host) + "/" + strings.ToLower(path)
}
