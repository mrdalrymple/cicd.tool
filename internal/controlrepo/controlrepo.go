package controlrepo

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"gopkg.in/yaml.v3"

	"app/internal/config"
	"app/internal/credentials"
	"app/internal/packagestore"
	"app/internal/signing"
	"app/internal/sourcelink"
)

const RegistryPath = "repositories.yaml"

type Repository struct {
	path string
	mu   sync.Mutex
	// OnSync, when set, is told how each Sync ended. Set it before first use.
	OnSync  func(context.Context, error)
	options Options

	// The settings last read for pages and publishing, and the file they came
	// from. They have their own lock so that neither waits for a fetch or push.
	settingsMu    sync.Mutex
	settings      Registry
	settingsErr   error
	settingsStamp fileStamp

	definitions definitions
}

type fileStamp struct {
	modified time.Time
	size     int64
}

type Registry struct {
	Images Images `yaml:"images,omitempty"`
	// SourceLinks says how hosts address the pages of commits and files.
	SourceLinks []sourcelink.Pattern `yaml:"source_links,omitempty"`
	// PackageStorage says how packages are stored and downloaded.
	PackageStorage packagestore.Settings `yaml:"package_storage,omitempty"`
	// CredentialStores declares where credentials live: each store's type, who
	// may read it, and the credentials it holds. It holds references, never values.
	CredentialStores map[string]credentials.StoreDefinition `yaml:"credential_stores,omitempty"`
	// InternalCredentials names the credentials the controller's own flows use.
	InternalCredentials InternalCredentials `yaml:"internal_credentials,omitempty"`
	// Signing defines the signers, and the certificates repositories share.
	Signing signing.Settings `yaml:"signing,omitempty"`
	// Reliability may narrow the deployment's reliability summary settings:
	// switch it off, or keep it for less time.
	Reliability  config.ReliabilityConfig `yaml:"reliability,omitempty"`
	Repositories []Registration           `yaml:"repositories"`

	// signingByRemote is the signing section of each registration, by its
	// normalized URL, once indexSigning has run.
	signingByRemote map[string]signing.RepositorySettings
}

type Registration struct {
	URL string `yaml:"url"`
	// ImagePath replaces the URL-derived part of the repository's image names.
	ImagePath string `yaml:"image_path,omitempty"`
	// CredentialStores names the stores this repository's pipelines may read.
	// A repository that names none can use no credentials.
	CredentialStores []string `yaml:"credential_stores,omitempty"`
	// Signing says which certificates this repository's pipelines may sign with.
	Signing signing.RepositorySettings `yaml:"signing,omitempty"`
}

type DuplicateRegistration struct {
	URLs []string
}

func UniqueRegistrations(registrations []Registration) ([]Registration, []DuplicateRegistration) {
	unique := make([]Registration, 0, len(registrations))
	seen := make(map[string]struct{}, len(registrations))
	for _, registration := range registrations {
		key := normalizeRemote(registration.URL)
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		unique = append(unique, registration)
	}
	return unique, duplicateGroups(registrations)
}

func DuplicateRegistrationWarning(duplicates []DuplicateRegistration) string {
	if len(duplicates) == 0 {
		return ""
	}
	groups := make([]string, 0, len(duplicates))
	for _, duplicate := range duplicates {
		if len(duplicate.URLs) == 1 {
			groups = append(groups, fmt.Sprintf("%q (registered more than once)", duplicate.URLs[0]))
			continue
		}
		urls := make([]string, len(duplicate.URLs))
		for index, repositoryURL := range duplicate.URLs {
			urls[index] = fmt.Sprintf("%q", repositoryURL)
		}
		groups = append(groups, strings.Join(urls, ", "))
	}
	return "Warning: these repository registrations resolve to the same remote: " +
		strings.Join(groups, "; ") + ". Only the first registration in each group will be used."
}

func duplicateGroups(registrations []Registration) []DuplicateRegistration {
	type group struct {
		urls  []string
		count int
	}
	groupsByRemote := make(map[string]*group, len(registrations))
	var ordered []*group
	for _, registration := range registrations {
		key := normalizeRemote(registration.URL)
		current, exists := groupsByRemote[key]
		if !exists {
			current = &group{}
			groupsByRemote[key] = current
			ordered = append(ordered, current)
		}
		current.count++
		if !containsURL(current.urls, registration.URL) {
			current.urls = append(current.urls, registration.URL)
		}
	}
	var duplicates []DuplicateRegistration
	for _, current := range ordered {
		if current.count > 1 {
			duplicates = append(duplicates, DuplicateRegistration{URLs: current.urls})
		}
	}
	return duplicates
}

func containsURL(urls []string, candidate string) bool {
	for _, repositoryURL := range urls {
		if repositoryURL == candidate {
			return true
		}
	}
	return false
}

// Options limit what is done with a control repo.
type Options struct {
	// Local is local mode: images are not pushed to the registry the control
	// repo names, nor named after it, and the control repo itself is never committed to or pushed.
	Local bool
	// AsIs reads the checkout with whatever it holds, uncommitted changes
	// included: Sync leaves it alone.
	AsIs bool
	// IgnoreBaseRegistries and IgnoreProxy leave out those image settings.
	IgnoreBaseRegistries, IgnoreProxy bool
}

// ErrLocalRegister refuses to change a control repo in local mode.
var ErrLocalRegister = errors.New("local mode never changes a control repo")

func Open(path string) (*Repository, error) { return OpenWith(path, Options{}) }

// OpenWith opens the checkout at path.
func OpenWith(path string, options Options) (*Repository, error) {
	if strings.TrimSpace(path) == "" {
		return nil, fmt.Errorf("control repo path is empty")
	}
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve control repo path: %w", err)
	}
	repo := &Repository{path: absolutePath, options: options}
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

// DiffURL returns the web page with the changes between two commits of a
// repository. It is "" and fails as for CommitURL.
func (r *Repository) DiffURL(repositoryURL, from, to string) (string, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return "", err
	}
	return sourcelink.DiffURL(registry.SourceLinks, repositoryURL, from, to), nil
}

// CommitURL returns the web page of a commit in a repository, or "" when that
// is not on a host. It fails while the registry cannot be read.
func (r *Repository) CommitURL(repositoryURL, sha string) (string, error) {
	registry, fresh, err := r.cachedRegistry()
	if err != nil {
		if fresh {
			log.Printf("[ui] commit links are unavailable: %v", err)
		}
		return "", err
	}
	return sourcelink.CommitURL(registry.SourceLinks, repositoryURL, sha), nil
}

// PackagePolicy returns how a package is to be stored and downloaded.
func (r *Repository) PackagePolicy(name string) (packagestore.Policy, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return packagestore.Policy{}, err
	}
	return registry.PackageStorage.For(name), nil
}

// ConversionLimit returns how many downloads to convert at once, or 0 when the
// control repo does not say.
func (r *Repository) ConversionLimit() (int, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return 0, err
	}
	return registry.PackageStorage.MaxConversions, nil
}

// ReliabilitySettings returns what the control repo asks of the reliability
// summary; the deployment's settings decide how much of it applies.
func (r *Repository) ReliabilitySettings() (config.ReliabilityConfig, error) {
	registry, _, err := r.cachedRegistry()
	if err != nil {
		return config.ReliabilityConfig{}, err
	}
	return registry.Reliability, nil
}

// cachedRegistry reads the registry again only when the file changes. fresh
// reports that this call read it.
func (r *Repository) cachedRegistry() (registry Registry, fresh bool, err error) {
	r.settingsMu.Lock()
	defer r.settingsMu.Unlock()

	path := filepath.Join(r.path, RegistryPath)
	var stamp fileStamp
	info, err := os.Stat(path)
	switch {
	case err == nil:
		stamp = fileStamp{modified: info.ModTime(), size: info.Size()}
	case !os.IsNotExist(err):
		return Registry{}, true, fmt.Errorf("inspect control repo registry %q: %w", path, err)
	}
	if stamp != r.settingsStamp {
		r.settings, r.settingsErr = readRegistry(path)
		r.settings.indexSigning()
		r.settingsStamp, fresh = stamp, true
	}
	return r.settings, fresh, r.settingsErr
}

// Sync fetches the control repo and fast-forwards the checkout to it. It does
// neither for a checkout that is read as it is.
func (r *Repository) Sync(ctx context.Context) error {
	var err error
	if !r.options.AsIs {
		err = r.sync(ctx)
	}
	if r.OnSync != nil {
		r.OnSync(ctx, err)
	}
	return err
}

func (r *Repository) sync(ctx context.Context) error {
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
	if r.options.Local {
		return false, ErrLocalRegister
	}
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
	if err := sourcelink.Validate(registry.SourceLinks); err != nil {
		return Registry{}, fmt.Errorf("control repo registry %q: %w", path, err)
	}
	if err := registry.PackageStorage.Validate(); err != nil {
		return Registry{}, fmt.Errorf("control repo registry %q: %w", path, err)
	}
	if err := validateImageConfig(registry); err != nil {
		return Registry{}, fmt.Errorf("control repo registry %q: %w", path, err)
	}
	if err := validateCredentialConfig(&registry); err != nil {
		return Registry{}, fmt.Errorf("control repo registry %q: %w", path, err)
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
