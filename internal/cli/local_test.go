package cli

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/build"
	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/credentials"
	"app/internal/product"
)

func runLocal(t *testing.T, env map[string]string, args ...string) (string, error) {
	t.Helper()
	var output bytes.Buffer
	err := Run(args, strings.NewReader(""), &output, testEnv(env))
	return output.String(), err
}

// serveOnce starts a server that stops at once, because it cannot listen.
func serveOnce(t *testing.T, args ...string) string {
	t.Helper()
	output, err := runLocal(t, nil, append([]string{"serve", "--addr", "invalid-address"}, args...)...)
	if err == nil || !strings.Contains(err.Error(), "missing port in address") {
		t.Fatalf("serve %q = %v\n%s", args, err, output)
	}
	return output
}

func savedConfig(t *testing.T, workspace string) string {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(workspace, "config.yaml"))
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	return string(data)
}

func TestExtractLocalPassesTheFlagOnOverTheEnvironment(t *testing.T) {
	env := testEnv(map[string]string{product.EnvLocal: "true", "OTHER": "x"})
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"serve", "ui"}, "true"},
		{[]string{"serve", "--local=false", "ui"}, "false"},
		{[]string{"--local", "serve", "ui"}, "true"},
	} {
		rest, lookup, err := extractLocal(test.args, env)
		if err != nil {
			t.Fatal(err)
		}
		value, _ := lookup(product.EnvLocal)
		other, _ := lookup("OTHER")
		if strings.Join(rest, " ") != "serve ui" || value != test.want || other != "x" {
			t.Errorf("%q: rest %q, local %q, other %q", test.args, rest, value, other)
		}
	}
	for _, args := range [][]string{{"--local=maybe"}, {"--local="}, {"--local", "--local"}} {
		if _, _, err := extractLocal(args, nil); err == nil {
			t.Errorf("%q was accepted", args)
		}
	}
}

func TestANewWorkspaceRemembersLocalModeAndItsControlRepo(t *testing.T) {
	folder := initializeControlRepo(t, t.TempDir())
	dirty := filepath.Join(folder, controlrepo.RegistryPath)
	const text = "repositories: [] # not committed\n"
	if err := os.WriteFile(dirty, []byte(text), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "new")
	output := serveOnce(t, "--local", "--workspace", workspace, "--control-repo", folder)
	for _, want := range []string{"Local mode is on (saved in config.yaml)", "as it is", "--auto-build"} {
		if !strings.Contains(output, want) {
			t.Errorf("the log does not say %q:\n%s", want, output)
		}
	}
	if strings.Contains(output, "[webhook]") {
		t.Errorf("local mode started the webhook:\n%s", output)
	}
	// Neither the flag nor the folder is given again.
	if output = serveOnce(t, "--workspace", workspace); !strings.Contains(output, "Local mode is on") {
		t.Errorf("the workspace forgot local mode:\n%s", output)
	}
	if data, err := os.ReadFile(dirty); err != nil || string(data) != text {
		t.Errorf("the control repo folder was changed: %q, %v", data, err)
	}
	if output, err := exec.Command("git", "-C", folder, "log", "--oneline").Output(); err != nil || strings.Count(string(output), "\n") != 1 {
		t.Errorf("commits in the folder: %s, %v", output, err)
	}
}

func TestRunAsTheFirstCommandOfALocalWorkspace(t *testing.T) {
	folder := initializeControlRepo(t, t.TempDir())
	target := initializeTargetRepo(t, t.TempDir())
	if err := os.WriteFile(filepath.Join(folder, controlrepo.RegistryPath), []byte("repositories:\n  - url: "+target+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	workspace := filepath.Join(t.TempDir(), "new")
	for _, flags := range [][]string{{"--local", "--control-repo", folder}, nil} {
		output, err := runLocal(t, nil, append([]string{"run", target, "HEAD", "-w", workspace}, flags...)...)
		if err == nil || !strings.Contains(err.Error(), "pipeline") || !strings.Contains(output, "Local mode is on (saved in config.yaml)") {
			t.Errorf("run %q = %v\n%s", flags, err, output)
		}
	}
	_, err := runLocal(t, nil, "run", "https://example.com/a/b", "main", "-w", workspace)
	if !errors.Is(err, build.ErrNotRegistered) || !strings.Contains(err.Error(), filepath.Join(folder, controlrepo.RegistryPath)) {
		t.Errorf("run of a repository that is not listed = %v", err)
	}
}

func TestLocalForOneCommandSavesNothing(t *testing.T) {
	root := t.TempDir()
	folder := initializeControlRepo(t, root)
	workspace := filepath.Join(root, "workspace")
	serveOnce(t, "--workspace", workspace, "--control-repo", folder)
	before := savedConfig(t, workspace)
	other := initializeControlRepo(t, t.TempDir())
	if output := serveOnce(t, "--local", "--workspace", workspace, "--control-repo", other); !strings.Contains(output, "for this command only") {
		t.Errorf("log = %s", output)
	}
	if _, err := runLocal(t, nil, "run", "https://example.com/a/b", "main", "-w", workspace, "--local", "--control-repo", other); !errors.Is(err, build.ErrNotRegistered) {
		t.Fatal(err)
	}
	if after := savedConfig(t, workspace); after != before || strings.Contains(after, "local:") {
		t.Errorf("config.yaml changed from\n%s\nto\n%s", before, after)
	}
}

func TestEveryCommandThatCreatesAWorkspaceRemembersLocalMode(t *testing.T) {
	control := emptyControlRepo(t)
	for _, args := range [][]string{
		{"runs"}, {"package", "list"}, {"serve", "status", "--addr", "invalid-address"},
		{"run", "https://example.com/a/b", strings.Repeat("a", 40)},
	} {
		workspace := filepath.Join(t.TempDir(), "new")
		_, _ = runLocal(t, map[string]string{product.EnvControlRepo: control}, append(args, "--local", "-w", workspace)...)
		if saved := savedConfig(t, workspace); !strings.Contains(saved, "local: true") {
			t.Errorf("%q: config.yaml = %q", args, saved)
		}
	}
	workspace := filepath.Join(t.TempDir(), "new")
	_, _ = runLocal(t, nil, "status", "agent-builder", "--local", "-w", workspace)
	if _, err := os.Stat(workspace); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("status created the workspace: %v", err)
	}
}

func TestLocalServeOptions(t *testing.T) {
	control := emptyControlRepo(t)
	env := map[string]string{product.EnvControlRepo: control}
	for _, test := range []struct {
		args []string
		want string
	}{
		{[]string{"serve", "webhook", "--local"}, "--auto-build"},
		{[]string{"serve", "--auto-build"}, "only applies in local mode"},
		{[]string{"serve", "--local", "--control-repo", t.TempDir()}, "not a Git checkout"},
	} {
		if _, err := runLocal(t, env, append(test.args, "-w", t.TempDir())...); err == nil || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%q: error = %v, want %q", test.args, err, test.want)
		}
	}
	output := serveOnce(t, "--local", "--auto-build", "--workspace", t.TempDir(), "--control-repo", control)
	if !strings.Contains(output, "New pushes are built") {
		t.Errorf("log = %s", output)
	}
}

func TestLocalGitReadFallsBackOnlyWhenNoValueIsSet(t *testing.T) {
	workspace := t.TempDir()
	env := testEnv(map[string]string{product.EnvMasterKey: "not a key"})
	stores := []credentials.StoreDefinition{
		internalStore("file", map[string]credentials.Credential{"tok": {Type: credentials.TypeToken}}),
		{Name: "vars", Type: credentials.StoreEnv, Use: credentials.UseInternal, Credentials: map[string]credentials.Credential{
			"tok": {Type: credentials.TypeToken, Refs: map[string]string{"token": "UNSET"}}}},
	}
	ask := func(store string, local bool) (bool, error) {
		settings := fakeSettings{cfg: credentials.Config{Stores: stores}, internal: controlrepo.InternalCredentials{GitRead: ref(store, "tok")}}
		_, _, ok, err := gitAuthorization(liveCredentials(workspace, settings, env, nil), settings, local)("https://example.com/a/b")
		return ok, err
	}
	for _, store := range []string{"file", "vars"} {
		if ok, err := ask(store, true); ok || err != nil {
			t.Errorf("%s in local mode: %v, %v; Git should be left to the host", store, ok, err)
		}
		if _, err := ask(store, false); err == nil {
			t.Errorf("%s without local mode: a missing value must be an error", store)
		}
	}
	// A value that is there but cannot be read is a problem, not a missing one.
	if err := builtinStore(workspace, stores[0], nil).Set("tok/token", "secret"); err != nil {
		t.Fatal(err)
	}
	if _, err := ask("file", true); err == nil {
		t.Error("an unreadable value was treated as a missing one")
	}
}

func TestLocalModeNamesTheBackendItReplaces(t *testing.T) {
	workspace := t.TempDir()
	if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte("execution_backend: kubernetes\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := config.Load(workspace, "", testEnv(map[string]string{product.EnvLocal: "true"}))
	if err != nil {
		t.Fatal(err)
	}
	if lines := strings.Join(localMode(cfg), "\n"); !strings.Contains(lines, "kubernetes, is not used") {
		t.Errorf("lines = %s", lines)
	}
}

func TestOnlyALocalWorkspaceWithoutAnEngineRemembersTheOneFound(t *testing.T) {
	for _, test := range []struct {
		file, env string
		saves     bool
	}{
		{"local: true\n", "", true},
		{"local: true\n", "false", false},
		{"queue_size: 5\n", "true", false},
		{"queue_size: 5\n", "", false},
		{"local: true\ndocker: {contexts: {linux: chosen}}\n", "", false},
		{"local: true\ndocker: {wsl_distro: Chosen}\n", "", false},
	} {
		workspace := t.TempDir()
		if err := os.WriteFile(filepath.Join(workspace, "config.yaml"), []byte(test.file), 0o600); err != nil {
			t.Fatal(err)
		}
		cfg, err := config.Load(workspace, "", testEnv(map[string]string{product.EnvLocal: test.env}))
		if err != nil {
			t.Fatal(err)
		}
		save := rememberEngine(cfg, func(string) {})
		if (save != nil) != test.saves {
			t.Errorf("file %q, env %q: saves = %v", test.file, test.env, save != nil)
		}
		if save == nil {
			continue
		}
		save("mine", "Work")
		if cfg, err = config.Load(workspace, "", nil); err != nil || !cfg.Local || cfg.Docker.Contexts["linux"] != "mine" || cfg.Docker.WSLDistro != "Work" {
			t.Errorf("saved %+v, %v", cfg.Docker, err)
		}
	}
}
