package build

import (
	"context"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"

	"cicd/internal/artifact"
)

func TestTriggerRunsDependenciesTransfersOutputsAndStoresArtifact(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "github:123", URL: "https://github.com/acme/tool.git"}}
	docker := &fakeDocker{}
	service := Service{
		Workspace: workspace,
		Store:     store,
		Source:    fakeSource{},
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Now:       func() time.Time { return time.Unix(1, 0).UTC() },
	}

	commit := strings.Repeat("a", 40)
	run, err := service.Trigger(context.Background(), "https://github.com/acme/tool", commit, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "succeeded" || run.Trigger != "manual" {
		t.Fatalf("run = %#v, want successful manual run", run)
	}
	if !reflect.DeepEqual(docker.runs, []string{"build", "installer"}) {
		t.Fatalf("stage execution order = %v, want build then installer", docker.runs)
	}
	if got := store.stages["build"].OutputHash; got == "" {
		t.Fatal("build stage output digest was not recorded")
	}
	if got := store.stages["installer"].Status; got != "succeeded" {
		t.Fatalf("installer status = %q, want succeeded", got)
	}
	artifactRoot := filepath.Join(workspace, "artifacts", run.ID, "artifacts", "release")
	for _, file := range []string{"app.bin", "installer.bin"} {
		if _, err := os.Stat(filepath.Join(artifactRoot, file)); err != nil {
			t.Errorf("stored artifact %q missing: %v", file, err)
		}
	}
}

func TestTriggerRecordsFailedRunAndStage(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "github:123", URL: "https://github.com/acme/tool.git"}}
	docker := &fakeDocker{failStage: "build"}
	service := Service{
		Workspace: workspace,
		Store:     store,
		Source:    fakeSource{},
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Now:       func() time.Time { return time.Unix(1, 0).UTC() },
	}
	run, err := service.Trigger(context.Background(), store.repo.URL, strings.Repeat("a", 40), "manual")
	if err == nil {
		t.Fatal("Trigger returned no error for failed Docker execution")
	}
	if run.Status != "failed" || store.stages["build"].Status != "failed" {
		t.Fatalf("run/stage status = %q/%q, want failed/failed", run.Status, store.stages["build"].Status)
	}
	if store.stages["installer"].Status != "skipped" {
		t.Fatalf("downstream stage status = %q, want skipped", store.stages["installer"].Status)
	}
}

func TestTriggerRejectsNonImmutableCommitReference(t *testing.T) {
	service := Service{Store: &memoryStore{repo: Repository{ID: "id", URL: "url"}}}
	if _, err := service.Trigger(context.Background(), "url", "main", "manual"); err == nil {
		t.Fatal("Trigger accepted a branch name instead of a full commit SHA")
	}
}

func TestImageInputIdentityIncludesDockerfileSelectionAndContent(t *testing.T) {
	root := t.TempDir()
	contextDir := filepath.Join(root, "context")
	if err := os.MkdirAll(contextDir, 0o700); err != nil {
		t.Fatal(err)
	}
	dockerfile := filepath.Join(root, "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	first, err := hashImageInput(contextDir, dockerfile, "Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	second, err := hashImageInput(contextDir, dockerfile, "build/Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if first == second {
		t.Fatal("image identity did not include Dockerfile selection")
	}
	if err := os.WriteFile(dockerfile, []byte("FROM alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	third, err := hashImageInput(contextDir, dockerfile, "Dockerfile")
	if err != nil {
		t.Fatal(err)
	}
	if first == third {
		t.Fatal("image identity did not include Dockerfile content outside build context")
	}
}

type fakeSource struct{}

func (fakeSource) Checkout(_ context.Context, _, _, destination string) error {
	for _, directory := range []string{".cicd", ".git", "build"} {
		if err := os.MkdirAll(filepath.Join(destination, directory), 0o700); err != nil {
			return err
		}
	}
	if err := os.WriteFile(filepath.Join(destination, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(destination, "build", "Dockerfile"), []byte("FROM scratch\n"), 0o600); err != nil {
		return err
	}
	spec := `stages:
  installer:
    container:
      dockerfile: build/Dockerfile
      context: .
    inbox:
      binaries: build
    steps:
      - installer
    outbox:
      - installer.bin
  build:
    container:
      dockerfile: build/Dockerfile
      context: .
    steps:
      - build
    outbox:
      - app.bin
artifacts:
  release:
    package: acme/tool
    version: "1.0"
    files:
      - from: build/app.bin
        to: /
      - from: installer/installer.bin
        to: /
`
	return os.WriteFile(filepath.Join(destination, ".cicd", "pipeline.yaml"), []byte(spec), 0o600)
}

type fakeDocker struct {
	runs      []string
	failStage string
}

func (*fakeDocker) Build(context.Context, string, string, string) error { return nil }

func (d *fakeDocker) Run(_ context.Context, _, source, inboxRoot string, steps []string) error {
	stage := strings.Join(steps, ",")
	d.runs = append(d.runs, stage)
	if stage == d.failStage {
		return os.ErrPermission
	}
	if stage == "build" {
		if _, err := os.Stat(filepath.Join(source, ".git", "HEAD")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(source, "app.bin"), []byte("build output"), 0o700)
	}
	input, err := os.ReadFile(filepath.Join(inboxRoot, "binaries", "app.bin"))
	if err != nil {
		return err
	}
	if string(input) != "build output" {
		return os.ErrInvalid
	}
	return os.WriteFile(filepath.Join(source, "installer.bin"), []byte("installer output"), 0o700)
}

type memoryStore struct {
	repo   Repository
	runs   map[string]Run
	stages map[string]StageRun
}

func (s *memoryStore) SaveRepository(context.Context, Repository) error { return nil }
func (s *memoryStore) Repositories(context.Context) ([]Repository, error) {
	return []Repository{s.repo}, nil
}
func (s *memoryStore) RepositoryByURL(_ context.Context, url string) (Repository, error) {
	if url != s.repo.URL {
		return Repository{}, os.ErrNotExist
	}
	return s.repo, nil
}
func (s *memoryStore) SaveRun(_ context.Context, run Run) error {
	if s.runs == nil {
		s.runs = make(map[string]Run)
	}
	s.runs[run.ID] = run
	return nil
}
func (s *memoryStore) SaveStage(_ context.Context, stage StageRun) error {
	if s.stages == nil {
		s.stages = make(map[string]StageRun)
	}
	s.stages[stage.Name] = stage
	return nil
}
func (*memoryStore) Runs(context.Context, string) ([]Run, error) { return nil, nil }
func (*memoryStore) Stages(context.Context, string) ([]StageRun, error) {
	return nil, nil
}
func (*memoryStore) ClaimDelivery(context.Context, string) (bool, error) { return true, nil }
