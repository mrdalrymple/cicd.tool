package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestLoadUsesCLIThenEnvironmentThenWorkspaceConfig(t *testing.T) {
	workspace := t.TempDir()
	configPath := filepath.Join(workspace, "config.yaml")
	if err := os.WriteFile(configPath, []byte("control_repo: file-repo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(key string) (string, bool) {
		if key == "CICD_CONTROL_REPO" {
			return "environment-repo", true
		}
		return "", false
	}

	cfg, err := Load(workspace, "cli-repo", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepo != "cli-repo" {
		t.Errorf("ControlRepo = %q, want CLI value", cfg.ControlRepo)
	}
	cfg, err = Load(workspace, "", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepo != "environment-repo" {
		t.Errorf("ControlRepo = %q, want environment value", cfg.ControlRepo)
	}
	cfg, err = Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepo != "file-repo" {
		t.Errorf("ControlRepo = %q, want workspace config value", cfg.ControlRepo)
	}
}

func TestSaveKeepsConfigurationInsideWorkspaceAndPersistsNoOtherFields(t *testing.T) {
	workspace := t.TempDir()
	if err := Save(Config{Workspace: workspace, ControlRepo: "C:\\repos\\control", QueueSize: 2500}); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(filepath.Join(workspace, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "control_repo:") ||
		!strings.Contains(string(data), "queue_size: 2500") ||
		strings.Contains(string(data), "workspace:") {
		t.Fatalf("config contains unexpected fields: %q", data)
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepo != "C:\\repos\\control" {
		t.Fatalf("ControlRepo = %q, want original path", cfg.ControlRepo)
	}
	if cfg.QueueSize != 2500 {
		t.Fatalf("QueueSize = %d, want 2500", cfg.QueueSize)
	}
}

func TestLoadRejectsUnknownConfigFields(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("token: secret\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(workspace, "", nil)
	if err == nil || !strings.Contains(err.Error(), "field token not found") {
		t.Fatalf("Load error = %v, want unknown-field error", err)
	}
}
