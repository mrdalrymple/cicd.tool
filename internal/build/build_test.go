package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"cicd/internal/artifact"
)

func TestTriggerRunsDependenciesTransfersOutputsAndStoresArtifact(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}
	docker := &fakeDocker{}
	git := &fakeGit{repo: store.repo}
	git.repo.Branches = []Branch{{Name: "main", Head: strings.Repeat("b", 40)}}
	service := Service{
		Workspace: workspace,
		Store:     store,
		Git:       git,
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
	wantLogs := map[string]string{
		"container_setup": "image build output\n",
		"inbox_transfer":  "binaries (from stage build):\n  app.bin (12 bytes)\n",
		"stage_run":       "$ installer\noutput of installer\n",
		"output_stashing": "  installer.bin (16 bytes)\n",
	}
	if got := store.stages["installer"].Logs; !reflect.DeepEqual(got, wantLogs) {
		t.Fatalf("installer logs = %#v, want %#v", got, wantLogs)
	}
	if first, second := store.stages["build"].Position, store.stages["installer"].Position; first != 1 || second != 2 {
		t.Fatalf("stage positions = %d, %d, want 1, 2", first, second)
	}
	if docker.builds != 2 {
		t.Fatalf("container image builds = %d, want one build per stage", docker.builds)
	}
	wantDockerEvents := []string{
		"image-check", "image-build", "container-start", "stage-run", "workspace-release",
		"container-remove",
		"image-check", "image-build", "container-start", "stage-run", "workspace-release",
		"container-remove",
	}
	if !reflect.DeepEqual(docker.events, wantDockerEvents) {
		t.Fatalf("Docker lifecycle events = %v, want %v", docker.events, wantDockerEvents)
	}
	for _, name := range []string{"build", "installer"} {
		phases := store.stages[name].Phases
		if len(phases) != 4 {
			t.Fatalf("stage %q phases = %#v, want four execution phases", name, phases)
		}
		for _, phase := range phases {
			if phase.Status != "succeeded" {
				t.Errorf("stage %q phase %q status = %q, want succeeded", name, phase.Name, phase.Status)
			}
		}
	}
	if !reflect.DeepEqual(git.operations, []string{"refresh", "ensure", "checkout"}) {
		t.Fatalf("Git operations = %v, want refresh, ensure commit, checkout", git.operations)
	}
	if len(store.repo.Branches) != 1 || store.repo.Branches[0].Head != strings.Repeat("b", 40) {
		t.Fatalf("cached branches = %#v, want refreshed Git heads", store.repo.Branches)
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
	store := &memoryStore{repo: Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}
	docker := &fakeDocker{failStage: "build"}
	service := Service{
		Workspace: workspace,
		Store:     store,
		Git:       &fakeGit{repo: store.repo},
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
	if got := store.stages["build"].Phases[2].Status; got != "failed" {
		t.Fatalf("user build-step phase status = %q, want failed", got)
	}
	for _, phase := range store.stages["installer"].Phases {
		if phase.Status != "skipped" {
			t.Errorf("skipped stage phase %q status = %q, want skipped", phase.Name, phase.Status)
		}
	}
}

func TestTriggerReusesExistingImageAndReportsImageBuildFailureAsContainerPhase(t *testing.T) {
	for _, testCase := range []struct {
		name        string
		docker      *fakeDocker
		wantStatus  string
		wantPhase   string
		wantBuilds  int
		wantRunCall int
	}{
		{name: "reuse cached image", docker: &fakeDocker{existingImage: true}, wantStatus: "succeeded", wantPhase: "succeeded", wantBuilds: 0, wantRunCall: 2},
		{name: "image build fails", docker: &fakeDocker{failBuild: true}, wantStatus: "failed", wantPhase: "failed", wantBuilds: 1},
	} {
		t.Run(testCase.name, func(t *testing.T) {
			workspace := t.TempDir()
			repo := Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
			store := &memoryStore{repo: repo}
			service := Service{
				Workspace: workspace,
				Store:     store,
				Git:       &fakeGit{repo: repo},
				Docker:    testCase.docker,
				Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
			}
			run, err := service.Trigger(context.Background(), repo.URL, strings.Repeat("a", 40), "manual")
			if testCase.wantStatus == "succeeded" && err != nil {
				t.Fatal(err)
			}
			if testCase.wantStatus == "failed" && err == nil {
				t.Fatal("Trigger returned no error for failed image build")
			}
			if run.Status != testCase.wantStatus {
				t.Fatalf("run status = %q, want %q", run.Status, testCase.wantStatus)
			}
			stage := store.stages["build"]
			if got := stage.Phases[0].Status; got != testCase.wantPhase {
				t.Fatalf("container setup phase status = %q, want %q", got, testCase.wantPhase)
			}
			if testCase.docker.builds != testCase.wantBuilds {
				t.Fatalf("image builds = %d, want %d", testCase.docker.builds, testCase.wantBuilds)
			}
			if len(testCase.docker.runs) != testCase.wantRunCall {
				t.Fatalf("stage run calls = %d, want %d", len(testCase.docker.runs), testCase.wantRunCall)
			}
			if testCase.docker.existingImage && !strings.Contains(stage.Phases[0].Detail, "reusing") {
				t.Fatalf("cached image detail = %q, want reuse information", stage.Phases[0].Detail)
			}
			if testCase.docker.failBuild && !strings.Contains(stage.Error, "container setup") {
				t.Fatalf("stage error = %q, want container setup attribution", stage.Error)
			}
		})
	}
}

func TestTriggerRecordsNothingWhenEngineIsUnavailable(t *testing.T) {
	workspace := t.TempDir()
	repo := Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
	store := &memoryStore{repo: repo}
	docker := &fakeDocker{readinessErr: errors.New("connection refused")}
	service := Service{
		Workspace: workspace,
		Store:     store,
		Git:       &fakeGit{repo: repo},
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
	}
	run, err := service.Trigger(context.Background(), repo.URL, strings.Repeat("a", 40), "manual")
	if !errors.Is(err, ErrInfrastructureUnavailable) || !errors.Is(err, docker.readinessErr) {
		t.Fatalf("Trigger error = %v; want infrastructure error with its cause", err)
	}
	if run.ID != "" || len(store.runs) != 0 || len(store.stages) != 0 || len(docker.events) != 0 {
		t.Fatalf("run %q, runs %v, stages %v, Docker events %v; want nothing recorded or run",
			run.ID, store.runs, store.stages, docker.events)
	}
	entries, err := os.ReadDir(workspace)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("workspace entries = %v; want the run workspace removed", entries)
	}
}

func TestTriggerRejectsNonImmutableCommitReference(t *testing.T) {
	store := &memoryStore{repo: Repository{ID: "id", URL: "url", FullName: "repo"}}
	service := Service{
		Store:     store,
		Git:       &fakeGit{repo: store.repo},
		Docker:    &fakeDocker{},
		Artifacts: artifact.Local{Root: t.TempDir()},
	}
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
	linuxImage, err := hashImageInput(contextDir, dockerfile, "Dockerfile", "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	windowsImage, err := hashImageInput(contextDir, dockerfile, "Dockerfile", "windows/amd64")
	if err != nil {
		t.Fatal(err)
	}
	if linuxImage == windowsImage {
		t.Fatal("image identity did not include the target platform")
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

func TestImageInputIdentityIgnoresGitMetadata(t *testing.T) {
	contextDir := t.TempDir()
	write := func(name, content string) {
		path := filepath.Join(contextDir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	identity := func() string {
		hash, err := hashImageInput(contextDir, filepath.Join(contextDir, "Dockerfile"), "Dockerfile")
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	write("Dockerfile", "FROM scratch\n")
	write("src/main.c", "one")
	first := identity()
	write(".git/index", "first clone")
	write("vendor/lib/.git", "gitdir: elsewhere")
	write("vendor/lib/a.c", "")
	second := identity()
	write(".git/index", "second clone")
	write("vendor/lib/.git", "gitdir: other")
	if identity() != second {
		t.Fatal("image identity changed with Git metadata")
	}
	write("src/main.c", "two")
	if identity() == first || identity() == second {
		t.Fatal("image identity did not include source content")
	}
}

type fakeGit struct {
	repo       Repository
	operations []string
}

func (g *fakeGit) Refresh(_ context.Context, repositoryURL string) (Repository, error) {
	g.operations = append(g.operations, "refresh")
	repo := g.repo
	repo.URL = repositoryURL
	return repo, nil
}

func (g *fakeGit) EnsureCommit(_ context.Context, _, _ string) error {
	g.operations = append(g.operations, "ensure")
	return nil
}

func (g *fakeGit) Checkout(_ context.Context, _, _, destination string) error {
	g.operations = append(g.operations, "checkout")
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
	runs          []string
	events        []string
	builds        int
	nextID        int
	containers    map[string]*fakeDockerContainer
	failStage     string
	failBuild     bool
	existingImage bool
	readinessErr  error
}

type fakeDockerContainer struct {
	source string
	inbox  string
}

func (d *fakeDocker) CheckBuildReadiness(context.Context) error { return d.readinessErr }

func (d *fakeDocker) ImageExists(context.Context, string) (bool, error) {
	d.events = append(d.events, "image-check")
	return d.existingImage, nil
}

func (d *fakeDocker) Build(context.Context, string, string, string) (string, error) {
	d.events = append(d.events, "image-build")
	d.builds++
	if d.failBuild {
		return "image build output", os.ErrPermission
	}
	return "image build output", nil
}

func (d *fakeDocker) Start(_ context.Context, _, source, inbox string) (string, error) {
	d.events = append(d.events, "container-start")
	if d.containers == nil {
		d.containers = make(map[string]*fakeDockerContainer)
	}
	d.nextID++
	id := "container-" + strconv.Itoa(d.nextID)
	d.containers[id] = &fakeDockerContainer{source: source, inbox: inbox}
	return id, nil
}

func (d *fakeDocker) ReleaseWorkspace(context.Context, string) error {
	d.events = append(d.events, "workspace-release")
	return nil
}

func (d *fakeDocker) Exec(_ context.Context, container, command string) (string, error) {
	return "output of " + command, d.exec(container, command)
}

func (d *fakeDocker) exec(container, command string) error {
	current := d.containers[container]
	d.events = append(d.events, "stage-run")
	d.runs = append(d.runs, command)
	if command == d.failStage {
		return os.ErrPermission
	}
	if command == "build" {
		if _, err := os.Stat(filepath.Join(current.source, ".git", "HEAD")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(current.source, "app.bin"), []byte("build output"), 0o700)
	}
	inputRoot := filepath.Join(current.inbox, "binaries")
	input, err := os.ReadFile(filepath.Join(inputRoot, "app.bin"))
	if err != nil {
		return err
	}
	if string(input) != "build output" {
		return os.ErrInvalid
	}
	return os.WriteFile(filepath.Join(current.source, "installer.bin"), []byte("installer output"), 0o700)
}

func (d *fakeDocker) Remove(_ context.Context, container string) error {
	d.events = append(d.events, "container-remove")
	delete(d.containers, container)
	return nil
}

type memoryStore struct {
	repo   Repository
	runs   map[string]Run
	stages map[string]StageRun
}

func (s *memoryStore) SaveRepository(_ context.Context, repo Repository) error {
	s.repo = repo
	return nil
}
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

func TestAppendLogKeepsTheEndAndMarksTruncation(t *testing.T) {
	var stage StageRun
	stage.appendLog("stage_run", strings.Repeat("a", maxPhaseLog))
	stage.appendLog("stage_run", "last line")
	log := stage.Logs["stage_run"]
	if len(log) > maxPhaseLog || !strings.HasPrefix(log, "[earlier output truncated]\n") ||
		!strings.HasSuffix(log, "last line\n") {
		t.Fatalf("log length %d, head %q, tail %q", len(log), log[:40], log[len(log)-20:])
	}
}
