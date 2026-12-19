package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/product"
)

func TestLoadUsesCLIThenEnvironmentThenWorkspaceConfig(t *testing.T) {
	workspace := t.TempDir()
	configPath := filepath.Join(workspace, "config.yaml")
	configData := "control_repo: file-repo\ndocker:\n  contexts:\n    linux: linux-file\n    windows: windows-file\n"
	if err := os.WriteFile(configPath, []byte(configData), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(key string) (string, bool) {
		switch key {
		case product.EnvControlRepo:
			return "environment-repo", true
		case product.EnvDockerLinuxContext:
			return "linux-environment", true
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
	if cfg.Docker.Contexts["linux"] != "linux-environment" ||
		cfg.Docker.Contexts["windows"] != "windows-file" {
		t.Errorf("Docker.Contexts = %#v, want environment Linux and file Windows contexts", cfg.Docker.Contexts)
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
	if cfg.Docker.Contexts["linux"] != "linux-file" || cfg.Docker.Contexts["windows"] != "windows-file" {
		t.Errorf("Docker.Contexts = %#v, want workspace contexts", cfg.Docker.Contexts)
	}
}

func TestSaveKeepsConfigurationInsideWorkspaceAndPersistsNoOtherFields(t *testing.T) {
	workspace := t.TempDir()
	if err := Save(Config{
		Workspace: workspace, ControlRepo: "C:\\repos\\control", QueueSize: 2500,
		Docker: DockerConfig{Contexts: map[string]string{"linux": "linux-engine"}},
	}); err != nil {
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
	if cfg.Docker.Contexts["linux"] != "linux-engine" {
		t.Fatalf("Docker.Contexts = %#v, want persisted Linux context", cfg.Docker.Contexts)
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

func TestPackageStoreSurvivesSaveAndDefaultsToTheWorkspace(t *testing.T) {
	workspace := t.TempDir()
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.PackageStoreDir(), filepath.Join(workspace, "packages"); got != want {
		t.Fatalf("default package store = %q, want %q", got, want)
	}
	cfg.PackageStore = "shared"
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(workspace, "", nil); err != nil {
		t.Fatal(err)
	}
	if got, want := cfg.PackageStoreDir(), filepath.Join(workspace, "shared"); got != want {
		t.Fatalf("saved package store = %q, want %q", got, want)
	}
}

func TestLoadRejectsKubernetesExecutionBackend(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("execution_backend: kubernetes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := Load(workspace, "", nil)
	if err == nil || !strings.Contains(err.Error(), "not implemented yet") {
		t.Fatalf("Load error = %v, want a not-implemented error rather than a silent Docker fallback", err)
	}
}

func TestLoadValidatesExecutionBackendAndDockerEngine(t *testing.T) {
	for name, testCase := range map[string]struct {
		yaml    string
		env     map[string]string
		wantErr string
	}{
		"docker backend":       {yaml: "execution_backend: docker\n"},
		"unset backend":        {yaml: "queue_size: 5\n"},
		"unknown backend":      {yaml: "execution_backend: swarm\n", wantErr: "unsupported"},
		"environment override": {yaml: "execution_backend: docker\n", env: map[string]string{product.EnvExecutionBackend: "kubernetes"}, wantErr: "not implemented yet"},
		"desktop engine":       {yaml: "docker:\n  engine: desktop\n"},
		"native engine":        {yaml: "docker:\n  engine: native\n"},
		"unknown engine":       {yaml: "docker:\n  engine: podman\n", wantErr: "docker.engine"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(testCase.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			lookup := func(key string) (string, bool) { value, ok := testCase.env[key]; return value, ok }
			_, err := Load(workspace, "", lookup)
			switch {
			case testCase.wantErr == "" && err != nil:
				t.Fatalf("Load error = %v, want none", err)
			case testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)):
				t.Fatalf("Load error = %v, want it to contain %q", err, testCase.wantErr)
			}
		})
	}
}

func TestSavePersistsDockerEngine(t *testing.T) {
	workspace := t.TempDir()
	if err := Save(Config{Workspace: workspace, ExecutionBackend: ExecutionDocker, Docker: DockerConfig{Engine: EngineNative}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Docker.Engine != EngineNative || cfg.ExecutionBackend != ExecutionDocker {
		t.Fatalf("round trip = %+v, want engine and backend preserved", cfg)
	}
}

func TestLoadValidatesDockerServiceName(t *testing.T) {
	for name, testCase := range map[string]struct {
		service string
		wantErr bool
	}{
		"windows service":  {service: "my-engine"},
		"systemd unit":     {service: "docker-rootless.service"},
		"template unit":    {service: "docker@main"},
		"leading dash":     {service: "--help", wantErr: true}, // must never be read as an option
		"space":            {service: "my engine", wantErr: true},
		"shell characters": {service: "docker;reboot", wantErr: true},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			yaml := "docker:\n  service: \"" + testCase.service + "\"\n"
			if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg, err := Load(workspace, "", nil)
			switch {
			case testCase.wantErr && (err == nil || !strings.Contains(err.Error(), "docker.service")):
				t.Fatalf("Load error = %v, want a docker.service error", err)
			case !testCase.wantErr && (err != nil || cfg.Docker.Service != testCase.service):
				t.Fatalf("Load = %+v, %v; want the service kept", cfg.Docker, err)
			}
		})
	}
}
