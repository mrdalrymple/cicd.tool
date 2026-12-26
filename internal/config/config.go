package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"gopkg.in/yaml.v3"

	"app/internal/product"
)

type Config struct {
	Workspace    string `yaml:"-"`
	ControlRepo  string `yaml:"control_repo,omitempty"`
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
	// IgnoreControlRepo names settings the control repo may not narrow here.
	IgnoreControlRepo []string `yaml:"ignore_control_repo,omitempty"`
	// Maintenance says how often data is cleaned up and what is cleaned up
	// outside this application.
	Maintenance MaintenanceConfig `yaml:"maintenance,omitempty"`
	// Operational sets how long small operational records are kept.
	Operational OperationalConfig `yaml:"operational,omitempty"`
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
// service to also run Windows stages. Its stage pods are implemented; Windows
// nodes and image delivery are not verified (see docs/operations.md).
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
	if controlRepo == "" {
		controlRepo = environment(lookup, product.EnvControlRepo)
	}
	if controlRepo == "" {
		controlRepo = cfg.ControlRepo
	}
	cfg.ControlRepo = controlRepo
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
	switch cfg.ExecutionBackend {
	case "", ExecutionDocker:
	case ExecutionKubernetes:
		if err := cfg.Kubernetes.validate(); err != nil {
			return Config{}, err
		}
	default:
		return Config{}, fmt.Errorf("execution_backend %q is unsupported; use %q or %q", cfg.ExecutionBackend, ExecutionDocker, ExecutionKubernetes)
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

func Save(cfg Config) error {
	if cfg.Workspace == "" {
		return fmt.Errorf("workspace path is empty")
	}
	configPath := filepath.Join(cfg.Workspace, "config.yaml")
	data, err := yaml.Marshal(struct {
		ControlRepo       string                `yaml:"control_repo,omitempty"`
		BaseURL           string                `yaml:"base_url,omitempty"`
		AuthTokenRef      string                `yaml:"auth_token_ref,omitempty"`
		DatabaseURL       string                `yaml:"database_url,omitempty"`
		ArtifactBackend   string                `yaml:"artifact_backend,omitempty"`
		ArtifactRetention int                   `yaml:"artifact_retention_days,omitempty"`
		PackageStore      string                `yaml:"package_store,omitempty"`
		BuildConcurrency  int                   `yaml:"build_concurrency,omitempty"`
		QueueSize         int                   `yaml:"queue_size,omitempty"`
		ExecutionBackend  string                `yaml:"execution_backend,omitempty"`
		Docker            DockerConfig          `yaml:"docker,omitempty"`
		Kubernetes        KubernetesConfig      `yaml:"kubernetes,omitempty"`
		CredentialAudit   CredentialAuditConfig `yaml:"credential_audit,omitempty"`
		Reliability       ReliabilityConfig     `yaml:"reliability,omitempty"`
		PackageStorage    PackageStorageConfig  `yaml:"package_storage,omitempty"`
		IgnoreControlRepo []string              `yaml:"ignore_control_repo,omitempty"`
		Maintenance       MaintenanceConfig     `yaml:"maintenance,omitempty"`
		Operational       OperationalConfig     `yaml:"operational,omitempty"`
	}{
		ControlRepo: cfg.ControlRepo, BaseURL: cfg.BaseURL,
		AuthTokenRef: cfg.AuthTokenRef,
		DatabaseURL:  cfg.DatabaseURL, ArtifactBackend: cfg.ArtifactBackend,
		ArtifactRetention: cfg.ArtifactRetention, BuildConcurrency: cfg.BuildConcurrency,
		PackageStore: cfg.PackageStore, QueueSize: cfg.QueueSize,
		ExecutionBackend: cfg.ExecutionBackend, Docker: cfg.Docker, Kubernetes: cfg.Kubernetes,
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
