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
	Workspace         string `yaml:"-"`
	ControlRepo       string `yaml:"control_repo,omitempty"`
	BaseURL           string `yaml:"base_url,omitempty"`
	AuthTokenRef      string `yaml:"auth_token_ref,omitempty"`
	WebhookSecretRef  string `yaml:"webhook_secret_ref,omitempty"`
	DatabaseURL       string `yaml:"database_url,omitempty"`
	ArtifactBackend   string `yaml:"artifact_backend,omitempty"`
	ArtifactRetention int    `yaml:"artifact_retention_days,omitempty"`
	PackageStore      string `yaml:"package_store,omitempty"`
	BuildConcurrency  int    `yaml:"build_concurrency,omitempty"`
	QueueSize         int    `yaml:"queue_size,omitempty"`
	// ExecutionBackend selects where stages run. Only "docker" (an engine on
	// this machine) exists today; "kubernetes" is reserved and rejected.
	ExecutionBackend string       `yaml:"execution_backend,omitempty"`
	Docker           DockerConfig `yaml:"docker,omitempty"`
}

// Execution backends. Kubernetes is the intended way for a Linux-hosted
// service to also run Windows stages, but is not implemented yet.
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
	if value := environment(lookup, product.EnvWebhookSecret); value != "" {
		cfg.WebhookSecretRef = "env:" + product.EnvWebhookSecret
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
		return Config{}, fmt.Errorf("execution_backend %q is not implemented yet; only %q is supported", cfg.ExecutionBackend, ExecutionDocker)
	default:
		return Config{}, fmt.Errorf("execution_backend %q is unsupported; use %q", cfg.ExecutionBackend, ExecutionDocker)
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

func Save(cfg Config) error {
	if cfg.Workspace == "" {
		return fmt.Errorf("workspace path is empty")
	}
	configPath := filepath.Join(cfg.Workspace, "config.yaml")
	data, err := yaml.Marshal(struct {
		ControlRepo       string       `yaml:"control_repo,omitempty"`
		BaseURL           string       `yaml:"base_url,omitempty"`
		AuthTokenRef      string       `yaml:"auth_token_ref,omitempty"`
		WebhookSecretRef  string       `yaml:"webhook_secret_ref,omitempty"`
		DatabaseURL       string       `yaml:"database_url,omitempty"`
		ArtifactBackend   string       `yaml:"artifact_backend,omitempty"`
		ArtifactRetention int          `yaml:"artifact_retention_days,omitempty"`
		PackageStore      string       `yaml:"package_store,omitempty"`
		BuildConcurrency  int          `yaml:"build_concurrency,omitempty"`
		QueueSize         int          `yaml:"queue_size,omitempty"`
		ExecutionBackend  string       `yaml:"execution_backend,omitempty"`
		Docker            DockerConfig `yaml:"docker,omitempty"`
	}{
		ControlRepo: cfg.ControlRepo, BaseURL: cfg.BaseURL,
		AuthTokenRef: cfg.AuthTokenRef, WebhookSecretRef: cfg.WebhookSecretRef,
		DatabaseURL: cfg.DatabaseURL, ArtifactBackend: cfg.ArtifactBackend,
		ArtifactRetention: cfg.ArtifactRetention, BuildConcurrency: cfg.BuildConcurrency,
		PackageStore: cfg.PackageStore, QueueSize: cfg.QueueSize,
		ExecutionBackend: cfg.ExecutionBackend, Docker: cfg.Docker,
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
