package config

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"gopkg.in/yaml.v3"
)

type Config struct {
	ControlRepo string `yaml:"control_repo,omitempty"`
	DataDir     string `yaml:"data_dir,omitempty"`
	ArtifactDir string `yaml:"artifact_dir,omitempty"`
	Database    string `yaml:"database_path,omitempty"`
	ConfigFile  string `yaml:"-"`
}

type Overrides struct {
	ConfigFile  string
	ControlRepo string
	DataDir     string
	ArtifactDir string
	Database    string
}

type Defaults struct {
	ConfigFile string
	DataDir    string
}

type LookupEnv func(string) (string, bool)

func UserDefaults() (Defaults, error) {
	configDir, err := os.UserConfigDir()
	if err != nil {
		return Defaults{}, fmt.Errorf("resolve user config directory: %w", err)
	}
	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return Defaults{}, fmt.Errorf("resolve user data directory: %w", err)
	}
	return Defaults{
		ConfigFile: filepath.Join(configDir, "cicd", "config.yaml"),
		DataDir:    filepath.Join(cacheDir, "cicd"),
	}, nil
}

func Load(overrides Overrides, lookup LookupEnv, defaults Defaults) (Config, error) {
	configFile := firstNonEmpty(
		overrides.ConfigFile,
		environment(lookup, "CICD_CONFIG"),
		defaults.ConfigFile,
	)
	fileConfig, err := readConfig(configFile)
	if err != nil {
		return Config{}, err
	}

	cfg := Config{
		ConfigFile:  configFile,
		ControlRepo: firstNonEmpty(overrides.ControlRepo, environment(lookup, "CICD_CONTROL_REPO"), fileConfig.ControlRepo),
		DataDir:     firstNonEmpty(overrides.DataDir, environment(lookup, "CICD_DATA_DIR"), fileConfig.DataDir, defaults.DataDir),
	}
	cfg.ArtifactDir = firstNonEmpty(overrides.ArtifactDir, environment(lookup, "CICD_ARTIFACT_DIR"), fileConfig.ArtifactDir)
	if cfg.ArtifactDir == "" {
		cfg.ArtifactDir = filepath.Join(cfg.DataDir, "artifacts")
	}
	cfg.Database = firstNonEmpty(overrides.Database, environment(lookup, "CICD_DATABASE_PATH"), fileConfig.Database)
	if cfg.Database == "" {
		cfg.Database = filepath.Join(cfg.DataDir, "cicd.db")
	}
	return cfg, nil
}

func Save(cfg Config) error {
	if cfg.ConfigFile == "" {
		return fmt.Errorf("config file path is empty")
	}
	if err := os.MkdirAll(filepath.Dir(cfg.ConfigFile), 0o700); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	data, err := yaml.Marshal(cfg)
	if err != nil {
		return fmt.Errorf("encode config: %w", err)
	}
	if err := os.WriteFile(cfg.ConfigFile, data, 0o600); err != nil {
		return fmt.Errorf("write config file %q: %w", cfg.ConfigFile, err)
	}
	return nil
}

func readConfig(path string) (Config, error) {
	if path == "" {
		return Config{}, nil
	}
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

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}
