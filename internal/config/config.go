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
	Workspace   string `yaml:"-"`
	ControlRepo string `yaml:"control_repo,omitempty"`
}

type LookupEnv func(string) (string, bool)

func Load(workspace, controlRepoOverride string, lookup LookupEnv) (Config, error) {
	configPath := filepath.Join(workspace, "config.yaml")
	fileConfig, err := readConfig(configPath)
	if err != nil {
		return Config{}, err
	}
	controlRepo := controlRepoOverride
	if controlRepo == "" {
		controlRepo = environment(lookup, "CICD_CONTROL_REPO")
	}
	if controlRepo == "" {
		controlRepo = fileConfig.ControlRepo
	}
	return Config{Workspace: workspace, ControlRepo: controlRepo}, nil
}

func Save(cfg Config) error {
	if cfg.Workspace == "" {
		return fmt.Errorf("workspace path is empty")
	}
	configPath := filepath.Join(cfg.Workspace, "config.yaml")
	data, err := yaml.Marshal(struct {
		ControlRepo string `yaml:"control_repo,omitempty"`
	}{ControlRepo: cfg.ControlRepo})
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
