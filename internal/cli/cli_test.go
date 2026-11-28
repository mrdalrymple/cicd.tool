package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStartupHelpPrintsUsageAndOptions(t *testing.T) {
	var output bytes.Buffer
	if err := Run([]string{"--help"}, strings.NewReader(""), &output, nil); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(output.String(), "cicd [--control-repo PATH] <workspace>") ||
		!strings.Contains(output.String(), "--control-repo") {
		t.Fatalf("help output does not describe startup options: %q", output.String())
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
