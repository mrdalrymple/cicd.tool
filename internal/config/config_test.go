package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadUsesCLIThenEnvironmentThenFileThenDefaults(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte(
		"control_repo: file-repo\n"+
			"data_dir: file-data\n"+
			"artifact_dir: file-artifacts\n"+
			"database_path: file.db\n",
	), 0o600); err != nil {
		t.Fatal(err)
	}

	env := map[string]string{
		"CICD_CONTROL_REPO": "environment-repo",
		"CICD_ARTIFACT_DIR": "environment-artifacts",
	}
	lookup := func(key string) (string, bool) {
		value, ok := env[key]
		return value, ok
	}
	cfg, err := Load(Overrides{
		ConfigFile:  configPath,
		ControlRepo: "cli-repo",
		Database:    "cli.db",
	}, lookup, Defaults{ConfigFile: "unused.yaml", DataDir: "default-data"})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepo != "cli-repo" {
		t.Errorf("ControlRepo = %q, want CLI value", cfg.ControlRepo)
	}
	if cfg.DataDir != "file-data" {
		t.Errorf("DataDir = %q, want config-file value", cfg.DataDir)
	}
	if cfg.ArtifactDir != "environment-artifacts" {
		t.Errorf("ArtifactDir = %q, want environment value", cfg.ArtifactDir)
	}
	if cfg.Database != "cli.db" {
		t.Errorf("Database = %q, want CLI value", cfg.Database)
	}
}

func TestLoadUsesDefaultsForLocalStorage(t *testing.T) {
	cfg, err := Load(Overrides{}, nil, Defaults{
		ConfigFile: "config.yaml",
		DataDir:    filepath.Join("local", "data"),
	})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join("local", "data", "artifacts"); cfg.ArtifactDir != want {
		t.Errorf("ArtifactDir = %q, want %q", cfg.ArtifactDir, want)
	}
	if want := filepath.Join("local", "data", "cicd.db"); cfg.Database != want {
		t.Errorf("Database = %q, want %q", cfg.Database, want)
	}
}

func TestLoadRejectsUnknownConfigFields(t *testing.T) {
	configPath := filepath.Join(t.TempDir(), "config.yaml")
	if err := os.WriteFile(configPath, []byte("token: never-save-secrets\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(Overrides{ConfigFile: configPath}, nil, Defaults{})
	if err == nil {
		t.Fatal("Load accepted an unknown config field")
	}
}
