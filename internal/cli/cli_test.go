package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"cicd/internal/build"
)

func TestStartupHelpPrintsUsageAndOptions(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "cicd [--control-repo PATH] [workspace]") ||
		!strings.Contains(output.String(), "--control-repo") {
		t.Fatalf("help output does not describe startup options: %q", output.String())
	}
}

func TestStartupUsesWorkspaceEnvironmentWhenArgumentIsOmitted(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	lookup := testEnv(map[string]string{
		"CICD_WORKSPACE":    workspace,
		"CICD_CONTROL_REPO": controlRepo,
	})
	var output bytes.Buffer
	if err := Run(nil, strings.NewReader(""), &output, lookup); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(workspace, "cicd.db")); err != nil {
		t.Fatalf("workspace from environment was not initialized: %v", err)
	}
	if !strings.Contains(output.String(), workspace) {
		t.Fatalf("startup output %q does not report environment workspace %q", output.String(), workspace)
	}
}

func TestStartupInitializesWorkspaceWhenUnconfigured(t *testing.T) {
	root := t.TempDir()
	workspace := filepath.Join(root, "workspace")
	controlRepo := filepath.Join(root, "control")
	var output bytes.Buffer
	if err := Run([]string{"--control-repo", controlRepo, workspace}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{
		filepath.Join(workspace, "config.yaml"),
		filepath.Join(workspace, "cicd.db"),
		filepath.Join(workspace, "artifacts"),
		filepath.Join(controlRepo, ".git"),
	} {
		if _, err := os.Stat(path); err != nil {
			t.Errorf("expected startup to create %q: %v", path, err)
		}
	}
	if !strings.Contains(output.String(), "Local workspace ready.") {
		t.Fatalf("startup output = %q, want workspace-ready confirmation", output.String())
	}
	output.Reset()
	if err := Run([]string{workspace}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatalf("second startup should use saved workspace config: %v", err)
	}
	if strings.Contains(output.String(), "Control repo path") {
		t.Fatalf("second startup unexpectedly prompted for setup: %q", output.String())
	}
}

func TestStartupRequiresWorkspace(t *testing.T) {
	err := Run(nil, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "workspace is required") {
		t.Fatalf("Run error = %v, want required-workspace error", err)
	}
}

func TestInitSubcommandIsNotAvailable(t *testing.T) {
	err := Run([]string{"init"}, strings.NewReader(""), &bytes.Buffer{}, nil)
	if err == nil || !strings.Contains(err.Error(), "setup runs automatically") {
		t.Fatalf("Run error = %v, want automatic-setup guidance", err)
	}
}

func TestRunsCommandExposesPersistedRunAndStageOutcomes(t *testing.T) {
	workspace := t.TempDir()
	store, _, err := openStore(workspace)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().UTC()
	if err := store.SaveRun(context.Background(), build.Run{
		ID: "run-1", Repository: "github:42", Commit: strings.Repeat("a", 40),
		Status: "succeeded", Trigger: "manual", StartedAt: now, FinishedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveStage(context.Background(), build.StageRun{
		RunID: "run-1", Name: "build", Status: "succeeded", StartedAt: now,
		FinishedAt: now, OutputHash: "digest",
	}); err != nil {
		t.Fatal(err)
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}

	var output bytes.Buffer
	if err := Run([]string{"runs", workspace}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	for _, expected := range []string{"run-1", "succeeded", "build", "digest"} {
		if !strings.Contains(output.String(), expected) {
			t.Errorf("runs output %q does not include %q", output.String(), expected)
		}
	}
}

func TestRepoListUsesWorkspaceEnvironment(t *testing.T) {
	workspace := t.TempDir()
	var output bytes.Buffer
	if err := Run([]string{"repo", "list"}, strings.NewReader(""), &output, testEnv(map[string]string{
		"CICD_WORKSPACE": workspace,
	})); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "No Git repositories registered.") {
		t.Fatalf("repo list output = %q", output.String())
	}
}

func TestRunCommandUsesWorkspaceEnvironment(t *testing.T) {
	workspace := t.TempDir()
	err := Run([]string{"run", "https://github.com/acme/tool.git", strings.Repeat("a", 40)},
		strings.NewReader(""), &bytes.Buffer{}, testEnv(map[string]string{"CICD_WORKSPACE": workspace}))
	if err == nil || !strings.Contains(err.Error(), "find repository") {
		t.Fatalf("Run error = %v, want repository lookup error after opening environment workspace", err)
	}
}

func TestExplicitWorkspaceTakesPrecedenceOverEnvironment(t *testing.T) {
	workspace, err := resolveWorkspace("explicit-workspace", testEnv(map[string]string{
		"CICD_WORKSPACE": "environment-workspace",
	}))
	if err != nil {
		t.Fatal(err)
	}
	if workspace != "explicit-workspace" {
		t.Fatalf("workspace = %q, want explicit argument", workspace)
	}
}

func testEnv(values map[string]string) func(string) (string, bool) {
	return func(key string) (string, bool) {
		value, ok := values[key]
		return value, ok
	}
}
