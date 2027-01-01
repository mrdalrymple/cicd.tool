package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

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
		Workspace: workspace, ControlRepo: "C:\\repos\\control", QueueSize: 2500, CloneConcurrency: 3,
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
	if cfg.CloneConcurrency != 3 {
		t.Fatalf("CloneConcurrency = %d, want 3", cfg.CloneConcurrency)
	}
	if cfg.Docker.Contexts["linux"] != "linux-engine" {
		t.Fatalf("Docker.Contexts = %#v, want persisted Linux context", cfg.Docker.Contexts)
	}
}

func TestLoadRejectsANegativeCloneConcurrency(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("clone_concurrency: -1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(workspace, "", nil); err == nil || !strings.Contains(err.Error(), "clone_concurrency -1 must be at least 1") {
		t.Fatalf("Load = %v", err)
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

func TestLoadKubernetesNeedsAnExplicitContextAndNamespace(t *testing.T) {
	for name, testCase := range map[string]struct {
		yaml    string
		wantErr string
	}{
		"complete":            {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: minikube\n  namespace: builds\n"},
		"no context":          {yaml: "execution_backend: kubernetes\nkubernetes:\n  namespace: builds\n", wantErr: "kubernetes.context"},
		"no namespace":        {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: minikube\n", wantErr: "kubernetes.namespace"},
		"nothing":             {yaml: "execution_backend: kubernetes\n", wantErr: "kubernetes.context"},
		"flag as context":     {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: --all\n  namespace: builds\n", wantErr: "not a usable context"},
		"bad namespace":       {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: minikube\n  namespace: Builds_1\n", wantErr: "not a valid namespace"},
		"unused when docker":  {yaml: "kubernetes:\n  context: minikube\n"},
		"cloud style context": {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: arn:aws:eks:us-east-1:1:cluster/x\n  namespace: builds\n"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(testCase.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(workspace, "", nil)
			switch {
			case testCase.wantErr == "" && err != nil:
				t.Fatalf("Load error = %v, want none", err)
			case testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)):
				t.Fatalf("Load error = %v, want it to contain %q", err, testCase.wantErr)
			}
		})
	}
}

func TestSaveKeepsTheKubernetesSection(t *testing.T) {
	workspace := t.TempDir()
	want := KubernetesConfig{Context: "minikube", Namespace: "builds"}
	if err := Save(Config{Workspace: workspace, ExecutionBackend: ExecutionKubernetes, Kubernetes: want}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil || cfg.Kubernetes != want {
		t.Fatalf("Load = %+v, %v; want the saved kubernetes section %+v", cfg.Kubernetes, err, want)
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
		"environment override": {yaml: "execution_backend: docker\n", env: map[string]string{product.EnvExecutionBackend: "kubernetes"}, wantErr: "kubernetes.context"},
		"kubernetes from the environment alone": {yaml: "queue_size: 5\n", env: map[string]string{product.EnvExecutionBackend: "kubernetes",
			product.EnvKubernetesContext: "in-cluster", product.EnvKubernetesNamespace: "builds"}},
		"kubernetes namespace from the environment is validated": {yaml: "execution_backend: kubernetes\nkubernetes:\n  context: a\n  namespace: b\n",
			env: map[string]string{product.EnvKubernetesNamespace: "Not Valid"}, wantErr: "kubernetes.namespace"},
		"desktop engine":         {yaml: "docker:\n  engine: desktop\n"},
		"native engine":          {yaml: "docker:\n  engine: native\n"},
		"start timeout":          {yaml: "docker:\n  start_timeout_seconds: 20\n"},
		"negative start timeout": {yaml: "docker:\n  start_timeout_seconds: -1\n", wantErr: "docker.start_timeout_seconds"},
		"endless start timeout":  {yaml: "docker:\n  start_timeout_seconds: 601\n", wantErr: "docker.start_timeout_seconds"},
		"unknown engine":         {yaml: "docker:\n  engine: podman\n", wantErr: "docker.engine"},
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
	if err := Save(Config{Workspace: workspace, ExecutionBackend: ExecutionDocker, Docker: DockerConfig{Engine: EngineNative, StartTimeoutSeconds: 20}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Docker.StartTimeout() != 20*time.Second || (DockerConfig{}).StartTimeout() != DefaultDockerStartTimeout {
		t.Errorf("start timeout = %s, default %s", cfg.Docker.StartTimeout(), (DockerConfig{}).StartTimeout())
	}
	if cfg.Docker.Engine != EngineNative || cfg.ExecutionBackend != ExecutionDocker {
		t.Fatalf("round trip = %+v, want engine and backend preserved", cfg)
	}
}

func TestLoadValidatesDockerServiceNames(t *testing.T) {
	for name, testCase := range map[string]struct {
		yaml    string
		wantErr string
	}{
		"windows service":  {yaml: "docker:\n  services:\n    windows: my-engine\n"},
		"systemd unit":     {yaml: "docker:\n  services:\n    linux: docker-rootless.service\n"},
		"template unit":    {yaml: "docker:\n  services:\n    linux: docker@main\n"},
		"both OSes":        {yaml: "docker:\n  services:\n    linux: moby\n    windows: my-engine\n"},
		"leading dash":     {yaml: "docker:\n  services:\n    linux: \"--help\"\n", wantErr: "docker.services.linux"}, // must never be read as an option
		"space":            {yaml: "docker:\n  services:\n    windows: \"my engine\"\n", wantErr: "docker.services.windows"},
		"shell characters": {yaml: "docker:\n  services:\n    linux: \"docker;reboot\"\n", wantErr: "docker.services.linux"},
		"unknown OS":       {yaml: "docker:\n  services:\n    macos: docker\n", wantErr: "unsupported"},
	} {
		t.Run(name, func(t *testing.T) {
			workspace := t.TempDir()
			if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(testCase.yaml), 0o600); err != nil {
				t.Fatal(err)
			}
			_, err := Load(workspace, "", nil)
			switch {
			case testCase.wantErr == "" && err != nil:
				t.Fatalf("Load error = %v, want none", err)
			case testCase.wantErr != "" && (err == nil || !strings.Contains(err.Error(), testCase.wantErr)):
				t.Fatalf("Load error = %v, want it to contain %q", err, testCase.wantErr)
			}
		})
	}
}

func TestCredentialAuditRetentionDefaultsAndExplicitNever(t *testing.T) {
	workspace := t.TempDir()
	write := func(text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.CredentialAudit.Retention(); got != (AuditRetention{365, 30, 100000}) {
		t.Fatalf("defaults = %+v", got)
	}
	write("credential_audit:\n  change_days: never\n  resolve_days: 7\n  max_resolve_rows: 500\n")
	cfg, err = Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := cfg.CredentialAudit.Retention(); got != (AuditRetention{0, 7, 500}) {
		t.Fatalf("configured = %+v", got)
	}
	for _, bad := range []string{"0", "-5", "forever", "[1]"} {
		write("credential_audit:\n  resolve_days: " + bad + "\n")
		if _, err := Load(workspace, "", nil); err == nil {
			t.Errorf("resolve_days %s accepted", bad)
		}
	}
	if err := Save(Config{Workspace: workspace, CredentialAudit: CredentialAuditConfig{ChangeDays: Limit{Never: true, set: true}}}); err != nil {
		t.Fatal(err)
	}
	cfg, err = Load(workspace, "", nil)
	if err != nil || cfg.CredentialAudit.Retention().ChangeDays != 0 {
		t.Fatalf("round trip = %+v, %v", cfg.CredentialAudit, err)
	}
}

func TestControlRepoURLOverridesAreUsedButNeverSaved(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"),
		[]byte("control_repo_url: https://example.com/saved.git\nqueue_size: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	environmentURL := "https://example.com/environment.git"
	lookup := func(key string) (string, bool) {
		if key == product.EnvControlRepoURL {
			return environmentURL, true
		}
		return "", false
	}
	cfg, err := Load(workspace, "", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepoURL != environmentURL || cfg.ControlRepoURLSource != product.EnvControlRepoURL {
		t.Fatalf("ControlRepoURL = %q from %q, want the environment's", cfg.ControlRepoURL, cfg.ControlRepoURLSource)
	}
	warning := cfg.ControlRepoURLWarning()
	if !strings.Contains(warning, environmentURL) || !strings.Contains(warning, "https://example.com/saved.git") {
		t.Fatalf("warning = %q, want both URLs", warning)
	}
	if got, want := cfg.ControlRepoPath(), filepath.Join(workspace, ControlRepoDir); got != want {
		t.Fatalf("ControlRepoPath = %q, want %q", got, want)
	}

	cfg.OverrideControlRepoURL("https://example.com/flag.git")
	if cfg.ControlRepoURL != "https://example.com/flag.git" || !strings.Contains(cfg.ControlRepoURLWarning(), "--control-repo-url") {
		t.Fatalf("flag override = %q, warning %q", cfg.ControlRepoURL, cfg.ControlRepoURLWarning())
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	reloaded, err := Load(workspace, "", nil)
	if err != nil {
		t.Fatal(err)
	}
	if reloaded.ControlRepoURL != "https://example.com/saved.git" || reloaded.ControlRepoURLWarning() != "" {
		t.Fatalf("after Save, config.yaml holds %q; an override was saved", reloaded.ControlRepoURL)
	}
}

func TestSaveControlRepoURLKeepsTheRestOfTheFile(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("queue_size: 7\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	lookup := func(key string) (string, bool) {
		if key == product.EnvBaseURL {
			return "https://from-environment", true
		}
		return "", false
	}
	if err := SaveControlRepoURL(workspace, "https://example.com/control.git"); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(workspace, "", lookup)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ControlRepoURL != "https://example.com/control.git" || cfg.ControlRepoURLSource != "config.yaml" || cfg.QueueSize != 7 {
		t.Fatalf("config after saving the URL = %+v", cfg)
	}
	data, err := os.ReadFile(filepath.Join(workspace, "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "from-environment") {
		t.Fatalf("an environment value was written to config.yaml: %s", data)
	}
}

func TestControlRepoPathPrefersTheGivenPath(t *testing.T) {
	cfg := Config{Workspace: "workspace", ControlRepo: "elsewhere", ControlRepoURL: "https://example.com/c.git"}
	if cfg.ControlRepoPath() != "elsewhere" {
		t.Fatalf("ControlRepoPath = %q", cfg.ControlRepoPath())
	}
	if (Config{Workspace: "workspace"}).ControlRepoConfigured() {
		t.Fatal("a config with neither a path nor a URL reads as configured")
	}
}

func TestBaseURLPath(t *testing.T) {
	load := func(value string) (Config, error) {
		return Load(t.TempDir(), "", func(key string) (string, bool) {
			return value, key == product.EnvBaseURL
		})
	}
	for value, want := range map[string]string{
		"": "", "https://example.com": "", "https://example.com/": "",
		"http://home.internal:8080/app": "/app", "https://example.com/tools/app/": "/tools/app",
	} {
		cfg, err := load(value)
		if err != nil || cfg.BasePath() != want {
			t.Errorf("base URL %q has path %q, %v; want %q", value, cfg.BasePath(), err, want)
		}
	}
	for _, value := range []string{
		"/app", "example.com/app", "ftp://example.com", "https://user@example.com/", "https://example.com/?a=b",
		"https://example.com//app", "https://example.com/../app", "https://example.com/a'b", "https://example.com/a%22b",
	} {
		if _, err := load(value); err == nil {
			t.Errorf("base URL %q was accepted", value)
		}
	}
}

func TestUnusedImageDaysSurvivesASaveAndHasALimit(t *testing.T) {
	workspace := t.TempDir()
	if days := (DockerConfig{}).UnusedImageRetention(); days != DefaultUnusedImageDays {
		t.Fatalf("default = %d days", days)
	}
	if err := Save(Config{Workspace: workspace, Docker: DockerConfig{UnusedImageDays: Limit{N: 7, set: true}}}); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(workspace, "", nil)
	if err != nil || cfg.Docker.UnusedImageRetention() != 7 {
		t.Fatalf("after a save: %d days, %v; want 7", cfg.Docker.UnusedImageRetention(), err)
	}
}

func TestInfrastructureIsShownUnlessSwitchedOff(t *testing.T) {
	workspace := t.TempDir()
	cfg, err := Load(workspace, "", nil)
	if err != nil || !cfg.InfrastructureShown() {
		t.Fatalf("shown = %v, %v; want it by default", cfg.InfrastructureShown(), err)
	}
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("show_infrastructure: false\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	for range 2 { // As written by hand, and as saved.
		if cfg, err = Load(workspace, "", nil); err != nil || cfg.InfrastructureShown() {
			t.Fatalf("shown = %v, %v", cfg.InfrastructureShown(), err)
		}
		if err := Save(cfg); err != nil {
			t.Fatal(err)
		}
	}
}
