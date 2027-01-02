package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/product"
)

func localEnv(values map[string]string) LookupEnv {
	return func(key string) (string, bool) { value, ok := values[key]; return value, ok }
}

func workspaceWith(t *testing.T, text string) string {
	t.Helper()
	workspace := t.TempDir()
	if text != "" {
		if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return workspace
}

func TestLocalIsDecidedByTheEnvironmentBeforeTheFile(t *testing.T) {
	for _, test := range []struct {
		file, env   string
		local, once bool
	}{
		{"", "", false, false},
		{"local: true\n", "", true, false},
		{"", "true", true, true},
		{"local: true\n", "false", false, false},
	} {
		cfg, err := Load(workspaceWith(t, test.file), "", localEnv(map[string]string{product.EnvLocal: test.env}))
		if err != nil || cfg.Local != test.local || cfg.LocalOnce() != test.once {
			t.Errorf("file %q, env %q: local = %v, once = %v, %v", test.file, test.env, cfg.Local, cfg.LocalOnce(), err)
		}
	}
	if _, err := Load(t.TempDir(), "", localEnv(map[string]string{product.EnvLocal: "maybe"})); err == nil {
		t.Error("a value that is neither true nor false was accepted")
	}
}

func TestLocalModeUsesDockerAndKeepsTheConfiguredBackend(t *testing.T) {
	// Without a context and namespace, Kubernetes itself would be refused.
	workspace := workspaceWith(t, "execution_backend: kubernetes\n")
	cfg, err := Load(workspace, "", localEnv(map[string]string{product.EnvLocal: "true"}))
	if err != nil || cfg.ExecutionBackend != ExecutionDocker || cfg.ReplacedBackend() != ExecutionKubernetes {
		t.Fatalf("backend = %q, replaced %q, %v", cfg.ExecutionBackend, cfg.ReplacedBackend(), err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if saved, err := readConfig(filepath.Join(workspace, "config.yaml")); err != nil || saved.ExecutionBackend != ExecutionKubernetes || saved.Local {
		t.Fatalf("saving changed the deployment's settings: %+v, %v", saved, err)
	}
}

func TestLocalModeRefusesSharedStores(t *testing.T) {
	outside := filepath.ToSlash(t.TempDir())
	for text, name := range map[string]string{
		"database_url: postgres://db/ci\n":     "database_url",
		"package_store: '" + outside + "'\n":   "package_store",
		"package_store: ../shared-packages\n":  "package_store",
		"package_store: a/../../elsewhere/p\n": "package_store",
	} {
		workspace := workspaceWith(t, "local: true\n"+text)
		if _, err := Load(workspace, "", nil); err == nil || !strings.Contains(err.Error(), name) {
			t.Errorf("%q: error = %v; it should name %s", text, err, name)
		}
		if _, err := Load(workspace, "", localEnv(map[string]string{product.EnvLocal: "false"})); err != nil {
			t.Errorf("%q without local mode: %v", text, err)
		}
	}
	if _, err := Load(workspaceWith(t, "local: true\npackage_store: store\n"), "", nil); err != nil {
		t.Errorf("a package store in the workspace: %v", err)
	}
}

func TestLocalModeNeverClonesIntoAGivenFolder(t *testing.T) {
	const url = "https://example.com/control"
	for _, test := range []struct {
		name, file, path, urlFlag string
		env                       map[string]string
		folder                    bool
	}{
		{name: "path flag over saved URL", file: "control_repo_url: " + url + "\n", path: "folder", folder: true},
		{name: "both saved", file: "control_repo_url: " + url + "\ncontrol_repo: folder\n", folder: true},
		{name: "URL flag over path in the environment", urlFlag: url, env: map[string]string{product.EnvControlRepo: "folder"}},
		{name: "URL in the environment over saved path", file: "control_repo: folder\n", env: map[string]string{product.EnvControlRepoURL: url}},
	} {
		env := map[string]string{product.EnvLocal: "true"}
		for key, value := range test.env {
			env[key] = value
		}
		workspace := workspaceWith(t, test.file)
		cfg, err := Load(workspace, test.path, localEnv(env))
		if err != nil {
			t.Fatal(err)
		}
		cfg.OverrideControlRepoURL(test.urlFlag)
		want := "folder"
		if !test.folder {
			want = filepath.Join(workspace, ControlRepoDir)
		}
		if cfg.ReadsControlRepoFolder() != test.folder || cfg.ControlRepoPath() != want {
			t.Errorf("%s: folder = %v, path = %q", test.name, cfg.ReadsControlRepoFolder(), cfg.ControlRepoPath())
		}
	}
	// Without local mode, a URL is cloned into the path, as documented.
	cfg, err := Load(workspaceWith(t, "control_repo_url: "+url+"\ncontrol_repo: folder\n"), "", nil)
	if err != nil || cfg.ReadsControlRepoFolder() || cfg.ControlRepoPath() != "folder" {
		t.Errorf("without local mode: %q, %v", cfg.ControlRepoPath(), err)
	}
}

func TestLocalSurvivesOtherSaves(t *testing.T) {
	workspace := t.TempDir()
	if err := SaveLocal(workspace); err != nil {
		t.Fatal(err)
	}
	if err := SaveControlRepoURL(workspace, "https://example.com/control"); err != nil {
		t.Fatal(err)
	}
	// Turning it off for one command must not turn it off for good.
	cfg, err := Load(workspace, "", localEnv(map[string]string{product.EnvLocal: "false"}))
	if err != nil || cfg.Local {
		t.Fatalf("local = %v, %v", cfg.Local, err)
	}
	if err := Save(cfg); err != nil {
		t.Fatal(err)
	}
	if cfg, err = Load(workspace, "", nil); err != nil || !cfg.Local || cfg.ControlRepoURL == "" {
		t.Fatalf("after saving: %+v, %v", cfg, err)
	}
}

func TestLoadForFolders(t *testing.T) {
	lookup := func(key string) (string, bool) {
		value, ok := map[string]string{
			product.EnvControlRepo: "control", product.EnvDatabaseURL: "postgres://x", product.EnvPackageStore: "elsewhere",
			product.EnvExecutionBackend: ExecutionKubernetes, product.EnvLocal: "false", product.EnvDockerLinuxContext: "mine",
		}[key]
		return value, ok
	}
	workspace := filepath.Join(t.TempDir(), "new")
	for range 2 { // new, then existing
		cfg, err := LoadForFolders(workspace, lookup)
		if err != nil {
			t.Fatal(err)
		}
		if !cfg.SavedLocal || !cfg.FolderBuilds || cfg.ControlRepo != "" || cfg.PackageStore != "" || cfg.Docker.Contexts["linux"] != "mine" {
			t.Fatalf("config = %+v", cfg)
		}
	}
	if err := change(workspace, func(saved *Config) { saved.ControlRepo = "control" }); err != nil {
		t.Fatal(err)
	}
	server := t.TempDir()
	if err := SaveLocal(server); err != nil {
		t.Fatal(err)
	}
	for _, refused := range []string{workspace, server} {
		if _, err := LoadForFolders(refused, lookup); err == nil || !strings.Contains(err.Error(), "workspace of a control repo") {
			t.Errorf("%s: %v, want it refused", refused, err)
		}
	}
}
