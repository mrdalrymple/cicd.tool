package config

import (
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"gopkg.in/yaml.v3"

	"app/internal/product"
)

type Config struct {
	Workspace string `yaml:"-"`
	// Local is local mode: run in this machine's Docker and write to nothing
	// shared, whatever else is configured (see local.go). It is the effective
	// value; SavedLocal is the one in config.yaml, which Save writes.
	Local      bool `yaml:"local,omitempty"`
	SavedLocal bool `yaml:"-"`
	// FolderBuilds marks the workspace that builds without a control repo use.
	// They only use one that has it, because they clean up after themselves.
	FolderBuilds bool   `yaml:"folder_builds,omitempty"`
	ControlRepo  string `yaml:"control_repo,omitempty"`
	// ControlRepoURL is the control repo's remote, cloned to ControlRepoPath
	// when there is no checkout there. It is the effective value: a flag or
	// the environment overrides the one saved in config.yaml.
	ControlRepoURL string `yaml:"control_repo_url,omitempty"`
	// SavedControlRepoURL is the value config.yaml holds, which Save writes:
	// an override is a statement about one launch and is never saved.
	SavedControlRepoURL string `yaml:"-"`
	// ControlRepoURLSource says where ControlRepoURL came from.
	ControlRepoURLSource string `yaml:"-"`
	// BaseURL is the address users reach the server at. Its path, if any, is
	// the one the pages are served under; see BasePath.
	BaseURL      string `yaml:"base_url,omitempty"`
	AuthTokenRef string `yaml:"auth_token_ref,omitempty"`
	// LegacyWebhookSecretRef is read and ignored, so a config.yaml written by an
	// earlier version still loads. It is never written again: the webhook
	// secret is internal_credentials.webhook_secret in the control repo.
	LegacyWebhookSecretRef string `yaml:"webhook_secret_ref,omitempty"`
	DatabaseURL            string `yaml:"database_url,omitempty"`
	ArtifactBackend        string `yaml:"artifact_backend,omitempty"`
	ArtifactRetention      int    `yaml:"artifact_retention_days,omitempty"`
	PackageStore           string `yaml:"package_store,omitempty"`
	BuildConcurrency       int    `yaml:"build_concurrency,omitempty"`
	QueueSize              int    `yaml:"queue_size,omitempty"`
	// CloneConcurrency is how many repositories the regular checks clone at
	// once; 0 is the default.
	CloneConcurrency int `yaml:"clone_concurrency,omitempty"`
	// ActivityRetention is how long the events on the Activity page are kept.
	ActivityRetention Period `yaml:"activity_retention,omitempty"`
	// ShowInfrastructure says whether build pages and their API show on which
	// machine, cluster and pod each stage ran; nil is yes. It is always recorded.
	// It is for the people who run the installation, so it may move from the
	// build page to a view of their own.
	ShowInfrastructure *bool `yaml:"show_infrastructure,omitempty"`
	// ExecutionBackend selects where stages run: "docker" (an engine on this
	// machine, the default) or "kubernetes" (a pod per stage in a cluster).
	ExecutionBackend string           `yaml:"execution_backend,omitempty"`
	Docker           DockerConfig     `yaml:"docker,omitempty"`
	Kubernetes       KubernetesConfig `yaml:"kubernetes,omitempty"`
	// CredentialAudit sets how long credential audit events are kept.
	CredentialAudit CredentialAuditConfig `yaml:"credential_audit,omitempty"`
	// Reliability switches the reliability summary and sets how long it is kept.
	Reliability ReliabilityConfig `yaml:"reliability,omitempty"`
	// PackageStorage holds this server's ceiling on package conversions.
	PackageStorage PackageStorageConfig `yaml:"package_storage,omitempty"`
	// IgnoreControlRepo names control-repo settings that do not apply here.
	IgnoreControlRepo []string `yaml:"ignore_control_repo,omitempty"`
	// Maintenance says how often data is cleaned up and what is cleaned up
	// outside this application.
	Maintenance MaintenanceConfig `yaml:"maintenance,omitempty"`
	// Operational sets how long small operational records are kept.
	Operational OperationalConfig `yaml:"operational,omitempty"`

	// How explicitly the control repo's path and URL were given.
	pathGiven, urlGiven int
	// replacedBackend is the backend that local mode overrides, which Save
	// writes back.
	replacedBackend string
}

// InfrastructureShown reports whether build pages show where stages ran.
func (c Config) InfrastructureShown() bool {
	return c.ShowInfrastructure == nil || *c.ShowInfrastructure
}

// KubernetesConfig says which cluster and namespace run stage pods. Both are
// required when execution_backend is "kubernetes": the program never falls back
// to whichever kubeconfig context happens to be current, never switches it, and
// never creates the namespace.
type KubernetesConfig struct {
	Context   string `yaml:"context,omitempty"`
	Namespace string `yaml:"namespace,omitempty"`
}

// Execution backends. Kubernetes is the intended way for a Linux-hosted
// service to also run Windows stages, but Windows nodes are not verified (see
// docs/operations.md).
const (
	ExecutionDocker     = "docker"
	ExecutionKubernetes = "kubernetes"
)

// Docker engine modes saved by setup. Empty means setup has not chosen one, and
// the runner probes the Docker contexts that exist.
const (
	EngineDesktop = "desktop" // Docker Desktop serves the Windows engine.
	EngineNative  = "native"  // A Docker Engine this tool installed serves the Windows engine.
)

// PackageStoreDir is the package store directory: <workspace>/packages unless
// configured. A relative setting is relative to the workspace.
func (c Config) PackageStoreDir() string {
	switch {
	case c.PackageStore == "":
		return filepath.Join(c.Workspace, "packages")
	case filepath.IsAbs(c.PackageStore):
		return filepath.Clean(c.PackageStore)
	default:
		return filepath.Join(c.Workspace, c.PackageStore)
	}
}

type DockerConfig struct {
	Contexts map[string]string `yaml:"contexts,omitempty"`
	// WSLDistro names the WSL 2 distro hosting the Linux engine. When set on
	// Windows, the runner starts that distro's Docker service instead of Docker Desktop.
	WSLDistro string `yaml:"wsl_distro,omitempty"`
	// Engine records which kind of Windows engine setup arranged: "desktop" or
	// "native". The runner uses it to choose how to start a stopped engine and
	// which recovery steps to print.
	Engine string `yaml:"engine,omitempty"`
	// Services names, per container OS, the system service that runs your own
	// engine: a Windows service for "windows", a systemd unit for "linux" (on a
	// Linux host or inside the WSL distro). The runner starts it by name when
	// that engine is down. Unset OSes use the defaults: "docker", or the service
	// setup installs on Windows.
	Services map[string]string `yaml:"services,omitempty"`
	// UnusedImageDays is how long a stage image is kept after the last build
	// that used it.
	UnusedImageDays Limit `yaml:"unused_image_days,omitempty"`
	// StartTimeoutSeconds is how long the runner waits for an engine it starts,
	// including the start of its WSL distro; 0 is the default.
	StartTimeoutSeconds int `yaml:"start_timeout_seconds,omitempty"`
}

// DefaultDockerStartTimeout is long enough for Docker Desktop, the slowest
// engine to start. maxDockerStartSeconds bounds how long a build can hang on it.
const (
	DefaultDockerStartTimeout = time.Minute
	maxDockerStartSeconds     = 600
)

// StartTimeout is the effective docker.start_timeout_seconds.
func (c DockerConfig) StartTimeout() time.Duration {
	if c.StartTimeoutSeconds == 0 {
		return DefaultDockerStartTimeout
	}
	return time.Duration(c.StartTimeoutSeconds) * time.Second
}

// DefaultUnusedImageDays is how long unused stage images are kept, in days.
const DefaultUnusedImageDays = 30

// UnusedImageRetention is the effective docker.unused_image_days; 0 means never
// remove images.
func (c DockerConfig) UnusedImageRetention() int {
	return c.UnusedImageDays.resolve(DefaultUnusedImageDays)
}

// validServiceName accepts the characters real service names use and refuses
// a leading dash, so the name can never be read as an option by sc.exe or systemctl.
var validServiceName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.@-]*$`)

type LookupEnv func(string) (string, bool)

func Load(workspace, controlRepoOverride string, lookup LookupEnv) (Config, error) {
	configPath := filepath.Join(workspace, "config.yaml")
	fileConfig, err := readConfig(configPath)
	if err != nil {
		return Config{}, err
	}
	cfg := fileConfig
	cfg.Workspace = workspace
	controlRepo := controlRepoOverride
	if controlRepo != "" {
		cfg.pathGiven = givenAsFlag
	} else if controlRepo = environment(lookup, product.EnvControlRepo); controlRepo != "" {
		cfg.pathGiven = givenInEnvironment
	}
	if controlRepo == "" {
		controlRepo = cfg.ControlRepo
	}
	cfg.ControlRepo = controlRepo
	cfg.SavedControlRepoURL = fileConfig.ControlRepoURL
	if cfg.ControlRepoURL != "" {
		cfg.ControlRepoURLSource = "config.yaml"
	}
	if value := environment(lookup, product.EnvControlRepoURL); value != "" {
		cfg.ControlRepoURL, cfg.ControlRepoURLSource = value, product.EnvControlRepoURL
		cfg.urlGiven = givenInEnvironment
	}
	if value := environment(lookup, product.EnvBaseURL); value != "" {
		cfg.BaseURL = value
	}
	if value := environment(lookup, product.EnvAuthToken); value != "" {
		cfg.AuthTokenRef = "env:" + product.EnvAuthToken
	}
	if value := environment(lookup, product.EnvDatabaseURL); value != "" {
		cfg.DatabaseURL = value
	}
	if value := environment(lookup, product.EnvArtifactBackend); value != "" {
		cfg.ArtifactBackend = value
	}
	if value := environment(lookup, product.EnvPackageStore); value != "" {
		cfg.PackageStore = value
	}
	if value := environment(lookup, product.EnvDockerLinuxContext); value != "" {
		if cfg.Docker.Contexts == nil {
			cfg.Docker.Contexts = make(map[string]string)
		}
		cfg.Docker.Contexts["linux"] = value
	}
	if value := environment(lookup, product.EnvDockerWindowsContext); value != "" {
		if cfg.Docker.Contexts == nil {
			cfg.Docker.Contexts = make(map[string]string)
		}
		cfg.Docker.Contexts["windows"] = value
	}
	if value := environment(lookup, product.EnvExecutionBackend); value != "" {
		cfg.ExecutionBackend = value
	}
	if value := environment(lookup, product.EnvKubernetesContext); value != "" {
		cfg.Kubernetes.Context = value
	}
	if value := environment(lookup, product.EnvKubernetesNamespace); value != "" {
		cfg.Kubernetes.Namespace = value
	}
	if err := cfg.applyLocal(lookup); err != nil {
		return Config{}, err
	}
	if err := validateBaseURL(cfg.BaseURL); err != nil {
		return Config{}, err
	}
	switch cfg.ExecutionBackend {
	case "", ExecutionDocker:
	case ExecutionKubernetes:
		if err := cfg.Kubernetes.validate(); err != nil {
			return Config{}, err
		}
	default:
		return Config{}, fmt.Errorf("execution_backend %q is unsupported; use %q or %q", cfg.ExecutionBackend, ExecutionDocker, ExecutionKubernetes)
	}
	if cfg.CloneConcurrency < 0 {
		return Config{}, fmt.Errorf("clone_concurrency %d must be at least 1", cfg.CloneConcurrency)
	}
	if cfg.PackageStorage.MaxConversions < 0 {
		return Config{}, fmt.Errorf("package_storage.max_conversions %d must be at least 1", cfg.PackageStorage.MaxConversions)
	}
	if err := validateIgnoreControlRepo(cfg.IgnoreControlRepo); err != nil {
		return Config{}, err
	}
	if err := cfg.Maintenance.validate(); err != nil {
		return Config{}, err
	}
	switch cfg.Docker.Engine {
	case "", EngineDesktop, EngineNative:
	default:
		return Config{}, fmt.Errorf("docker.engine %q is unsupported; use %q or %q", cfg.Docker.Engine, EngineDesktop, EngineNative)
	}
	if seconds := cfg.Docker.StartTimeoutSeconds; seconds < 0 || seconds > maxDockerStartSeconds {
		return Config{}, fmt.Errorf("docker.start_timeout_seconds %d is out of range; use 1 to %d, or leave it out for %d",
			seconds, maxDockerStartSeconds, int(DefaultDockerStartTimeout.Seconds()))
	}
	for platform, name := range cfg.Docker.Services {
		if platform != "linux" && platform != "windows" {
			return Config{}, fmt.Errorf("docker.services key %q is unsupported; use linux or windows", platform)
		}
		if !validServiceName.MatchString(name) {
			return Config{}, fmt.Errorf("docker.services.%s %q is not a valid service name; use letters, digits, '.', '_', '-' or '@', starting with a letter or digit", platform, name)
		}
	}
	for platform, contextName := range cfg.Docker.Contexts {
		if platform != "linux" && platform != "windows" {
			return Config{}, fmt.Errorf("docker.contexts key %q is unsupported; use linux or windows", platform)
		}
		if strings.TrimSpace(contextName) == "" {
			return Config{}, fmt.Errorf("docker.contexts.%s must name a Docker context", platform)
		}
	}
	return cfg, nil
}

// The path is written into pages and scripts, so only characters that need no
// escaping there are accepted.
var validBasePath = regexp.MustCompile(`^(/[A-Za-z0-9_~-][A-Za-z0-9._~-]*)*/?$`)

func validateBaseURL(value string) error {
	if value == "" {
		return nil
	}
	parsed, err := url.Parse(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
		return fmt.Errorf("base_url must be an absolute http(s) URL without credentials, a query or a fragment, such as https://example.com/app")
	}
	if !validBasePath.MatchString(parsed.EscapedPath()) {
		return fmt.Errorf("base_url path %q is unsupported; use letters, digits, '.', '_', '~' and '-' between single slashes", parsed.EscapedPath())
	}
	return nil
}

// BasePath is the path of BaseURL without a trailing slash: "" at the root.
func (c Config) BasePath() string {
	parsed, err := url.Parse(c.BaseURL)
	if err != nil {
		return "" // Load rejects such a URL.
	}
	return strings.TrimSuffix(parsed.Path, "/")
}

var validNamespace = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)

// validate is only called when the Kubernetes backend is selected, so a Docker
// setup is never affected by a half-written kubernetes section.
func (k KubernetesConfig) validate() error {
	if strings.TrimSpace(k.Context) == "" {
		return fmt.Errorf("execution_backend %q needs kubernetes.context: name the kubeconfig context to use (see `kubectl config get-contexts`); the current context is never assumed", ExecutionKubernetes)
	}
	if strings.HasPrefix(k.Context, "-") || strings.ContainsAny(k.Context, " \t\r\n") {
		return fmt.Errorf("kubernetes.context %q is not a usable context name", k.Context)
	}
	if k.Namespace == "" {
		return fmt.Errorf("execution_backend %q needs kubernetes.namespace: the namespace must already exist; it is never created", ExecutionKubernetes)
	}
	if len(k.Namespace) > 63 || !validNamespace.MatchString(k.Namespace) {
		return fmt.Errorf("kubernetes.namespace %q is not a valid namespace name (lowercase letters, digits and '-', at most 63 characters)", k.Namespace)
	}
	return nil
}

// ControlRepoDir is the name of the control repo's checkout in the workspace
// when only its URL is configured.
const ControlRepoDir = "control"

// OverrideControlRepoURL applies a --control-repo-url flag, which wins over the
// environment and config.yaml.
func (c *Config) OverrideControlRepoURL(value string) {
	if value != "" {
		c.ControlRepoURL, c.ControlRepoURLSource, c.urlGiven = value, "--control-repo-url", givenAsFlag
	}
}

// ControlRepoPath is where the control repo's checkout is: control_repo when
// set, otherwise <workspace>/control when a URL is set, otherwise "" (not
// configured). Local mode never clones into a path that was given: see
// ReadsControlRepoFolder.
func (c Config) ControlRepoPath() string {
	switch {
	case c.Local && c.ControlRepo != "" && !c.ReadsControlRepoFolder():
		return filepath.Join(c.Workspace, ControlRepoDir)
	case c.ControlRepo != "":
		return c.ControlRepo
	case c.ControlRepoURL != "":
		return filepath.Join(c.Workspace, ControlRepoDir)
	default:
		return ""
	}
}

// ControlRepoConfigured says whether a control repo path or URL is set.
func (c Config) ControlRepoConfigured() bool {
	return c.ControlRepoPath() != ""
}

// ControlRepoURLWarning explains a flag or environment URL that replaces a
// different one saved in config.yaml, or is "" when there is none.
func (c Config) ControlRepoURLWarning() string {
	if c.SavedControlRepoURL == "" || c.ControlRepoURL == "" || c.ControlRepoURL == c.SavedControlRepoURL {
		return ""
	}
	return fmt.Sprintf("the control repo URL from %s (%s) differs from the one saved in config.yaml (%s); using %s. The saved URL is unchanged: update or remove one of them so they agree.",
		c.ControlRepoURLSource, c.ControlRepoURL, c.SavedControlRepoURL, c.ControlRepoURLSource)
}

// SaveControlRepoURL saves url as control_repo_url in the workspace's
// config.yaml, leaving the rest of the file as it is.
func SaveControlRepoURL(workspace, url string) error {
	return change(workspace, func(saved *Config) { saved.SavedControlRepoURL = url })
}

func Save(cfg Config) error {
	if cfg.Workspace == "" {
		return fmt.Errorf("workspace path is empty")
	}
	configPath := filepath.Join(cfg.Workspace, "config.yaml")
	backend := cfg.ExecutionBackend
	if cfg.replacedBackend != "" {
		backend = cfg.replacedBackend
	}
	data, err := yaml.Marshal(struct {
		Local              bool                  `yaml:"local,omitempty"`
		FolderBuilds       bool                  `yaml:"folder_builds,omitempty"`
		ControlRepo        string                `yaml:"control_repo,omitempty"`
		ControlRepoURL     string                `yaml:"control_repo_url,omitempty"`
		BaseURL            string                `yaml:"base_url,omitempty"`
		AuthTokenRef       string                `yaml:"auth_token_ref,omitempty"`
		DatabaseURL        string                `yaml:"database_url,omitempty"`
		ArtifactBackend    string                `yaml:"artifact_backend,omitempty"`
		ArtifactRetention  int                   `yaml:"artifact_retention_days,omitempty"`
		PackageStore       string                `yaml:"package_store,omitempty"`
		BuildConcurrency   int                   `yaml:"build_concurrency,omitempty"`
		QueueSize          int                   `yaml:"queue_size,omitempty"`
		CloneConcurrency   int                   `yaml:"clone_concurrency,omitempty"`
		ActivityRetention  Period                `yaml:"activity_retention,omitempty"`
		ShowInfrastructure *bool                 `yaml:"show_infrastructure,omitempty"`
		ExecutionBackend   string                `yaml:"execution_backend,omitempty"`
		Docker             DockerConfig          `yaml:"docker,omitempty"`
		Kubernetes         KubernetesConfig      `yaml:"kubernetes,omitempty"`
		CredentialAudit    CredentialAuditConfig `yaml:"credential_audit,omitempty"`
		Reliability        ReliabilityConfig     `yaml:"reliability,omitempty"`
		PackageStorage     PackageStorageConfig  `yaml:"package_storage,omitempty"`
		IgnoreControlRepo  []string              `yaml:"ignore_control_repo,omitempty"`
		Maintenance        MaintenanceConfig     `yaml:"maintenance,omitempty"`
		Operational        OperationalConfig     `yaml:"operational,omitempty"`
	}{
		Local: cfg.SavedLocal, FolderBuilds: cfg.FolderBuilds,
		ControlRepo: cfg.ControlRepo, ControlRepoURL: cfg.SavedControlRepoURL, BaseURL: cfg.BaseURL,
		AuthTokenRef: cfg.AuthTokenRef,
		DatabaseURL:  cfg.DatabaseURL, ArtifactBackend: cfg.ArtifactBackend,
		ArtifactRetention: cfg.ArtifactRetention, BuildConcurrency: cfg.BuildConcurrency,
		PackageStore: cfg.PackageStore, QueueSize: cfg.QueueSize, CloneConcurrency: cfg.CloneConcurrency,
		ActivityRetention: cfg.ActivityRetention, ShowInfrastructure: cfg.ShowInfrastructure,
		ExecutionBackend: backend, Docker: cfg.Docker, Kubernetes: cfg.Kubernetes,
		CredentialAudit: cfg.CredentialAudit,
		Reliability:     cfg.Reliability, PackageStorage: cfg.PackageStorage,
		IgnoreControlRepo: cfg.IgnoreControlRepo, Maintenance: cfg.Maintenance,
		Operational: cfg.Operational,
	})
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.WriteFile(configPath, data, 0o600); err != nil {
		return fmt.Errorf("write config file %q: %w", configPath, err)
	}
	return nil
}

func readConfig(path string) (Config, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return Config{}, nil
		}
		return Config{}, fmt.Errorf("read config file %q: %w", path, err)
	}

	var cfg Config
	decoder := yaml.NewDecoder(strings.NewReader(string(data)))
	decoder.KnownFields(true)
	if err := decoder.Decode(&cfg); err != nil {
		return Config{}, fmt.Errorf("parse config file %q: %w", path, err)
	}
	var extra yaml.Node
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return Config{}, fmt.Errorf("parse config file %q: expected exactly one YAML document", path)
		}
		return Config{}, fmt.Errorf("parse trailing YAML in config file %q: %w", path, err)
	}
	cfg.SavedLocal = cfg.Local
	return cfg, nil
}

func environment(lookup LookupEnv, key string) string {
	if lookup == nil {
		return ""
	}
	value, ok := lookup(key)
	if !ok {
		return ""
	}
	return value
}
