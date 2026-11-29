package config

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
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
	BuildConcurrency  int    `yaml:"build_concurrency,omitempty"`
	QueueSize         int    `yaml:"queue_size,omitempty"`
}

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
		controlRepo = environment(lookup, "CICD_CONTROL_REPO")
	}
	if controlRepo == "" {
		controlRepo = cfg.ControlRepo
	}
	cfg.ControlRepo = controlRepo
	if value := environment(lookup, "CICD_BASE_URL"); value != "" {
		cfg.BaseURL = value
	}
	if value := environment(lookup, "CICD_AUTH_TOKEN"); value != "" {
		cfg.AuthTokenRef = "env:CICD_AUTH_TOKEN"
	}
	if value := environment(lookup, "CICD_WEBHOOK_SECRET"); value != "" {
		cfg.WebhookSecretRef = "env:CICD_WEBHOOK_SECRET"
	}
	if value := environment(lookup, "CICD_DATABASE_URL"); value != "" {
		cfg.DatabaseURL = value
	}
	if value := environment(lookup, "CICD_ARTIFACT_BACKEND"); value != "" {
		cfg.ArtifactBackend = value
	}
	return cfg, nil
}

func Save(cfg Config) error {
	if cfg.Workspace == "" {
		return fmt.Errorf("workspace path is empty")
	}
	configPath := filepath.Join(cfg.Workspace, "config.yaml")
	data, err := yaml.Marshal(struct {
		ControlRepo       string `yaml:"control_repo,omitempty"`
		BaseURL           string `yaml:"base_url,omitempty"`
		AuthTokenRef      string `yaml:"auth_token_ref,omitempty"`
		WebhookSecretRef  string `yaml:"webhook_secret_ref,omitempty"`
		DatabaseURL       string `yaml:"database_url,omitempty"`
		ArtifactBackend   string `yaml:"artifact_backend,omitempty"`
		ArtifactRetention int    `yaml:"artifact_retention_days,omitempty"`
		BuildConcurrency  int    `yaml:"build_concurrency,omitempty"`
		QueueSize         int    `yaml:"queue_size,omitempty"`
	}{
		ControlRepo: cfg.ControlRepo, BaseURL: cfg.BaseURL,
		AuthTokenRef: cfg.AuthTokenRef, WebhookSecretRef: cfg.WebhookSecretRef,
		DatabaseURL: cfg.DatabaseURL, ArtifactBackend: cfg.ArtifactBackend,
		ArtifactRetention: cfg.ArtifactRetention, BuildConcurrency: cfg.BuildConcurrency,
		QueueSize: cfg.QueueSize,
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

// StageControlRepoChange writes a configuration file in a control-repo checkout
// and stages it as an explicit, reviewable Git change.
func StageControlRepoChange(controlRepo, relativePath, content string) error {
	if strings.TrimSpace(controlRepo) == "" {
		return fmt.Errorf("control repo path is empty")
	}
	if relativePath == "" || strings.Contains(relativePath, `\`) ||
		filepath.IsAbs(relativePath) || strings.Contains(relativePath, ":") {
		return fmt.Errorf("control-repo change path must be a relative slash-separated path")
	}
	clean := filepath.Clean(filepath.FromSlash(relativePath))
	if clean == "." || clean == ".." || strings.HasPrefix(clean, ".."+string(filepath.Separator)) {
		return fmt.Errorf("control-repo change path must stay inside the checkout")
	}
	if err := exec.Command("git", "-C", controlRepo, "rev-parse", "--is-inside-work-tree").Run(); err != nil {
		return fmt.Errorf("control repo path %q is not a Git checkout: %w", controlRepo, err)
	}
	destination := filepath.Join(controlRepo, clean)
	if err := os.MkdirAll(filepath.Dir(destination), 0o755); err != nil {
		return fmt.Errorf("create control-repo change directory: %w", err)
	}
	if err := os.WriteFile(destination, []byte(content), 0o600); err != nil {
		return fmt.Errorf("write control-repo change %q: %w", relativePath, err)
	}
	if output, err := exec.Command("git", "-C", controlRepo, "diff", "--check").CombinedOutput(); err != nil {
		return fmt.Errorf("validate control-repo change: %w: %s", err, strings.TrimSpace(string(output)))
	}
	if output, err := exec.Command("git", "-C", controlRepo, "add", "--", filepath.ToSlash(relativePath)).CombinedOutput(); err != nil {
		return fmt.Errorf("stage control-repo change: %w: %s", err, strings.TrimSpace(string(output)))
	}
	return nil
}
