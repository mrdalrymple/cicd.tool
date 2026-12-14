package build

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"cicd/internal/product"
)

func TestLoadPipelineRejectsMissingOrInvalidDefinitionsAndReferences(t *testing.T) {
	tests := []struct {
		name        string
		pipeline    string
		files       map[string]string
		wantMessage string
	}{
		{
			name:        "missing definition",
			wantMessage: "required file " + product.PipelineFile + " is missing",
		},
		{
			name:        "invalid yaml",
			pipeline:    "stages: [",
			wantMessage: product.PipelineFile,
		},
		{
			name: "missing dockerfile",
			pipeline: `stages:
  build:
    container:
      dockerfile: Dockerfile
`,
			wantMessage: `Dockerfile "Dockerfile" does not exist`,
		},
		{
			name: "missing context",
			pipeline: `stages:
  build:
    container:
      dockerfile: Dockerfile
      context: build-context
`,
			files:       map[string]string{"Dockerfile": "FROM scratch\n"},
			wantMessage: `container context "build-context" does not exist`,
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checkout := t.TempDir()
			if test.pipeline != "" {
				writeTestPipeline(t, checkout, test.pipeline)
			}
			for name, content := range test.files {
				path := filepath.Join(checkout, filepath.FromSlash(name))
				if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
					t.Fatal(err)
				}
			}

			_, _, err := LoadPipeline(checkout)
			var validationErr *PipelineValidationError
			if !errors.As(err, &validationErr) {
				t.Fatalf("LoadPipeline error = %v, want PipelineValidationError", err)
			}
			if !strings.Contains(err.Error(), test.wantMessage) {
				t.Fatalf("LoadPipeline error = %q, want it to contain %q", err, test.wantMessage)
			}
		})
	}
}

func TestLoadPipelineAcceptsDefinitionWithExistingDockerInputs(t *testing.T) {
	checkout := t.TempDir()
	writeTestPipeline(t, checkout, `stages:
  build:
    container:
      dockerfile: build/Dockerfile
      context: build
    steps:
      - echo ok
`)
	contextDir := filepath.Join(checkout, "build")
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(contextDir, "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	spec, order, err := LoadPipeline(checkout)
	if err != nil {
		t.Fatal(err)
	}
	if len(order) != 1 || order[0] != "build" || spec.Stages["build"].Dockerfile != "build/Dockerfile" {
		t.Fatalf("pipeline result = %#v, order %v", spec, order)
	}
}

func writeTestPipeline(t *testing.T, checkout, content string) {
	t.Helper()
	directory := filepath.Join(checkout, product.RepoDir)
	if err := os.MkdirAll(directory, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(directory, "pipeline.yaml"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
