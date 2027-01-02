package build

import (
	"app/internal/imageargs"
	"app/internal/imagename"
	"app/internal/pipeline"
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"app/internal/artifact"
	"app/internal/packagestore"
	"app/internal/product"
	"app/internal/version"
)

func TestTriggerRunsDependenciesTransfersOutputsAndStoresArtifact(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}
	docker := &fakeDocker{}
	git := &fakeGit{repo: store.repo}
	git.repo.Branches = []Branch{{Name: "main", Head: strings.Repeat("b", 40)}}
	service := Service{
		Images:    fakeImages{},
		Workspace: workspace,
		Store:     store,
		Git:       git,
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: t.TempDir()},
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
		"image-check", "image-build", "container-start", "stage-run", "workspace-release", "outbox-collect",
		"container-remove",
		"image-check", "image-build", "container-start", "stage-run", "workspace-release", "outbox-collect",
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
	entry, err := service.Packages.Resolve(context.Background(), "acme/tool", "commit:"+commit)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"app.bin", "installer.bin"} {
		if _, err := os.Stat(filepath.Join(entry.Dir, file)); err != nil {
			t.Errorf("published file %q missing: %v", file, err)
		}
	}
	if entry.RunID != run.ID || len(store.used) != 2 || store.used[0].Role != PackageDeclared ||
		store.used[1].Role != PackagePublished || store.used[1].Digest != entry.Digest {
		t.Fatalf("records = %#v, entry = %#v, want the package declared, then published", store.used, entry)
	}
	// The commit is not the default branch's head, so the version did not move.
	if _, err := service.Packages.Resolve(context.Background(), "acme/tool", "1.0"); !errors.Is(err, packagestore.ErrNotFound) {
		t.Fatalf("version label of a non-head build: %v, want not found", err)
	}
}

func TestOutputsComeFromTheDirectoryTheRunnerCollectsThem(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}
	docker := &fakeDocker{remote: true}
	git := &fakeGit{repo: store.repo}
	service := Service{
		Images:    fakeImages{},
		Workspace: workspace,
		Store:     store,
		Git:       git,
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: t.TempDir()},
		Now:       func() time.Time { return time.Unix(1, 0).UTC() },
	}
	commit := strings.Repeat("a", 40)
	run, err := service.Trigger(context.Background(), "https://github.com/acme/tool", commit, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if run.Status != "succeeded" {
		t.Fatalf("run = %#v; a runner that keeps the workspace off the host must still deliver the outbox", run)
	}
	entry, err := service.Packages.Resolve(context.Background(), "acme/tool", "commit:"+commit)
	if err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"app.bin", "installer.bin"} {
		if _, err := os.Stat(filepath.Join(entry.Dir, file)); err != nil {
			t.Errorf("published file %q missing: %v", file, err)
		}
	}
}

func TestVersionLabelStaysWhenTheHeadMovesDuringTheRun(t *testing.T) {
	workspace := t.TempDir()
	commit := strings.Repeat("a", 40)
	repo := Repository{ID: "git:1", URL: "https://example.com/acme/tool", FullName: "acme/tool", DefaultBranch: "main",
		Branches: []Branch{{Name: "main", Head: commit}}}
	packages := packagestore.Local{Root: t.TempDir()}
	service := Service{
		Images: fakeImages{}, Workspace: workspace, Store: &memoryStore{repo: repo}, Docker: &fakeDocker{},
		Git:       &fakeGit{repo: repo, movedHead: strings.Repeat("b", 40)},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packages,
	}
	if _, err := service.Trigger(context.Background(), repo.URL, commit, "manual"); err != nil {
		t.Fatal(err)
	}
	if _, err := packages.Resolve(context.Background(), "acme/tool", "commit:"+commit); err != nil {
		t.Fatalf("package was not published: %v", err)
	}
	if _, err := packages.Resolve(context.Background(), "acme/tool", "1.0"); !errors.Is(err, packagestore.ErrNotFound) {
		t.Fatalf("version label of a superseded head: %v, want not found", err)
	}
}

func TestPackagesPassFromOneRepositoryToAnother(t *testing.T) {
	ctx := context.Background()
	packages := packagestore.Local{Root: t.TempDir()}
	commit := strings.Repeat("a", 40)
	build := func(url, spec string) (*memoryStore, *fakeDocker, Run, error) {
		workspace := t.TempDir()
		repo := Repository{ID: url, URL: url, FullName: url}
		repo.DefaultBranch = "main"
		repo.Branches = []Branch{{Name: "main", Head: commit}}
		store := &memoryStore{repo: repo}
		docker := &fakeDocker{}
		service := Service{
			Images: fakeImages{}, Workspace: workspace, Store: store, Docker: docker,
			Git:       &fakeGit{repo: repo, spec: spec},
			Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
			Packages:  packages,
		}
		run, err := service.Trigger(ctx, url, commit, "manual")
		return store, docker, run, err
	}
	const producer = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
packages:
  acme/lib:
    version: "1.0"
    files: [{from: build/app.bin, to: lib/}]
`
	const consumer = `dependencies:
  lib: {package: acme/lib, version: "1.0"}
stages:
  build:
    container: {dockerfile: build/Dockerfile}
    inbox: {lib: dependency.lib}
    steps: ["build ${{ inbox.lib }}"]
`
	store, docker, _, err := build("https://example.com/acme/app", consumer)
	if !errors.Is(err, ErrDependencyUnavailable) || !strings.Contains(err.Error(), "acme/lib@1.0") {
		t.Fatalf("build before publication = %v, want a missing dependency", err)
	}
	if len(store.runs) != 0 || len(docker.runs) != 0 {
		t.Fatalf("a blocked build recorded runs %v and ran %v", store.runs, docker.runs)
	}

	if _, _, _, err := build("https://example.com/acme/lib", producer); err != nil {
		t.Fatal(err)
	}
	store, _, run, err := build("https://example.com/acme/app", consumer)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(run.EffectiveIdentity, "sha256:") || store.runs[run.ID].EffectiveIdentity != run.EffectiveIdentity {
		t.Fatalf("run identity = %q, recorded %q", run.EffectiveIdentity, store.runs[run.ID].EffectiveIdentity)
	}
	if len(store.used) != 1 || store.used[0].Role != PackageConsumed || store.used[0].Selector != "1.0" ||
		store.used[0].RunID != run.ID || store.used[0].Commit != commit || store.used[0].Digest == "" {
		t.Fatalf("consumed records = %#v", store.used)
	}
	logs := store.stages["build"].Logs
	if got := logs["inbox_transfer"]; !strings.Contains(got, "package acme/lib@1.0, "+store.used[0].Digest) || !strings.Contains(got, "lib/app.bin") {
		t.Fatalf("inbox log = %q", got)
	}
	if got := logs["stage_run"]; !strings.Contains(got, "$ build /inbox/lib") {
		t.Fatalf("stage log = %q", got)
	}

	if _, _, _, err := build("https://example.com/acme/fork", producer); err == nil || !strings.Contains(err.Error(), "owned by") {
		t.Fatalf("publish from another repository = %v, want an ownership error", err)
	}
}

func TestTriggerRecordsFailedRunAndStage(t *testing.T) {
	workspace := t.TempDir()
	store := &memoryStore{repo: Repository{ID: "git:123", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}
	docker := &fakeDocker{failStage: "build"}
	service := Service{
		Images:    fakeImages{},
		Workspace: workspace,
		Store:     store,
		Git:       &fakeGit{repo: store.repo},
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: t.TempDir()},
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
				Images:    fakeImages{},
				Workspace: workspace,
				Store:     store,
				Git:       &fakeGit{repo: repo},
				Docker:    testCase.docker,
				Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
				Packages:  packagestore.Local{Root: t.TempDir()},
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
		Images:    fakeImages{},
		Workspace: workspace,
		Store:     store,
		Git:       &fakeGit{repo: repo},
		Docker:    docker,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: t.TempDir()},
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
		Images:    fakeImages{},
		Store:     store,
		Git:       &fakeGit{repo: store.repo},
		Docker:    &fakeDocker{},
		Artifacts: artifact.Local{Root: t.TempDir()},
		Packages:  packagestore.Local{Root: t.TempDir()},
	}
	if _, err := service.Trigger(context.Background(), "url", "main", "manual"); err == nil {
		t.Fatal("Trigger accepted a branch name instead of a full commit SHA")
	}
}

type fakeImages struct{}

func (fakeImages) ImageLocation(context.Context, string) (imagename.Location, error) {
	return imagename.Location{Prefix: "images", Layout: imagename.Nested, RepositoryPath: "acme/tool"}, nil
}

type fakeImageUses struct{ references []string }

func (f *fakeImageUses) RecordImageUse(_ context.Context, reference, _ string, _ time.Time) error {
	f.references = append(f.references, reference)
	return nil
}

func TestEnsureImageNamesReusesAndMovesLatest(t *testing.T) {
	dockerfile := filepath.Join(t.TempDir(), "Dockerfile.linux")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash, err := hashImageInput(dockerfile, "linux/amd64")
	if err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	repo := Repository{
		URL:           "ssh://git@example.test/acme/tool",
		DefaultBranch: "main",
		Branches:      []Branch{{Name: "main", Head: commit}},
	}
	stage := pipeline.Stage{Dockerfile: "Dockerfile.linux", Platform: "linux/amd64"}
	uses := &fakeImageUses{}
	service := Service{Images: fakeImages{}, ImageUses: uses}
	ensure := func(docker *fakeDocker, commit string, stage pipeline.Stage) string {
		t.Helper()
		image, _, err := service.ensureImage(context.Background(), docker, repo, commit, stage, ".", dockerfile, &StageRun{Phases: newStagePhases("pending")})
		if err != nil {
			t.Fatal(err)
		}
		return image
	}

	docker := &fakeDocker{}
	want := "images/acme/tool/linux:linux-amd64-" + hash[:12]
	if image := ensure(docker, commit, stage); image != want || docker.image != want || docker.builds != 1 {
		t.Fatalf("image = %q, looked up %q, builds %d; want %q", image, docker.image, docker.builds, want)
	}
	if got := docker.labels[imageSourceLabel]; got != "ssh://example.test/acme/tool" {
		t.Fatalf("source label = %q", got)
	}
	if docker.labels[ImageHashLabel] != hash || docker.labels[imageRevisionLabel] != commit {
		t.Fatalf("labels = %v", docker.labels)
	}
	if len(docker.tags) != 1 || docker.tags[0] != "images/acme/tool/linux:latest-linux-amd64" {
		t.Fatalf("tags = %v", docker.tags)
	}

	if used := []string{want, docker.tags[0]}; !reflect.DeepEqual(uses.references, used) {
		t.Fatalf("recorded uses = %q, want %q", uses.references, used)
	}

	reused := &fakeDocker{existingImage: true}
	ensure(reused, commit, stage)
	if reused.builds != 0 || len(reused.tags) != 1 {
		t.Fatalf("reuse built %d times and tagged %v", reused.builds, reused.tags)
	}

	older := &fakeDocker{existingImage: true}
	stage.Name = "toolchain"
	image := ensure(older, strings.Repeat("b", 40), stage)
	if !strings.HasPrefix(image, "images/acme/tool/toolchain:") || len(older.tags) != 0 {
		t.Fatalf("image = %q, tags = %v", image, older.tags)
	}
}

type argumentImages struct {
	fakeImages
	settings imageargs.Settings
}

func (a argumentImages) ImageArguments(context.Context) (imageargs.Settings, error) {
	return a.settings, nil
}

func TestImagesAreBuiltWithTheArgumentsTheyDeclare(t *testing.T) {
	dockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("ARG BASE=\nFROM ${BASE}debian\nARG INDEX\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ensure := func(registry, index string) (string, *fakeDocker, string) {
		t.Helper()
		settings, err := imageargs.New(map[string]string{"BASE": registry}, map[string]string{"INDEX": index, "UNDECLARED": "x"})
		if err != nil {
			t.Fatal(err)
		}
		service, docker := Service{Images: argumentImages{settings: settings}}, &fakeDocker{}
		stageRun := &StageRun{Phases: newStagePhases("pending")}
		image, _, err := service.ensureImage(context.Background(), docker, Repository{}, "", pipeline.Stage{Dockerfile: "Dockerfile"}, ".", dockerfile, stageRun)
		if err != nil {
			t.Fatal(err)
		}
		return image, docker, fmt.Sprintf("%+v", *stageRun)
	}
	first, docker, record := ensure("a.example", "1")
	if want := map[string]string{"BASE": "a.example/", "INDEX": "1"}; !reflect.DeepEqual(docker.args, want) {
		t.Fatalf("arguments = %v, want %v", docker.args, want)
	}
	if !strings.Contains(record, "Base registry BASE=a.example/") {
		t.Errorf("the stage's record does not say where the base image came from: %s", record)
	}
	if moved, _, _ := ensure("b.example", "1"); moved != first {
		t.Errorf("another registry gives another image: %s and %s", first, moved)
	}
	if changed, _, _ := ensure("a.example", "2"); changed == first {
		t.Error("another build argument reuses the image")
	}
}

func TestEnsureImageRequiresImageNaming(t *testing.T) {
	service := Service{}
	_, _, err := service.ensureImage(context.Background(), &fakeDocker{}, Repository{}, "", pipeline.Stage{}, ".", "Dockerfile", &StageRun{})
	if err == nil || !strings.Contains(err.Error(), "control repo") {
		t.Fatalf("expected a control repo error, got %v", err)
	}
}

func TestImageInputIdentityIsDockerfileContentAndPlatform(t *testing.T) {
	dockerfile := filepath.Join(t.TempDir(), "Dockerfile")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	hash := func(platform string) string {
		t.Helper()
		value, err := hashImageInput(dockerfile, platform)
		if err != nil {
			t.Fatal(err)
		}
		return value
	}
	first := hash("")
	if hash("") != first {
		t.Fatal("image identity is not stable for unchanged input")
	}
	if hash("linux/amd64") == hash("windows/amd64") {
		t.Fatal("image identity did not include the target platform")
	}
	if err := os.WriteFile(dockerfile, []byte("FROM alpine\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if hash("") == first {
		t.Fatal("image identity did not include Dockerfile content")
	}
}

type fakeGit struct {
	repo       Repository
	operations []string
	spec       string
	// movedHead, when set, is the default branch's head after the first refresh.
	movedHead string
	// files are written into every checkout, by repository-relative path.
	files map[string]string
	// version is what BuildVersion returns.
	version version.Build
	// branches is what BranchesContaining returns.
	branches []string
}

func (g *fakeGit) BranchesContaining(context.Context, string, string) ([]string, error) {
	return g.branches, nil
}

func (g *fakeGit) BuildVersion(_ context.Context, _, commit string) (version.Build, error) {
	g.operations = append(g.operations, "version")
	resolved := g.version
	resolved.Commit = commit
	return resolved, nil
}

func (g *fakeGit) Refresh(_ context.Context, repositoryURL string) (Repository, error) {
	g.operations = append(g.operations, "refresh")
	repo := g.repo
	repo.URL = repositoryURL
	if g.movedHead != "" && slices.Index(g.operations, "checkout") >= 0 {
		repo.Branches = []Branch{{Name: repo.DefaultBranch, Head: g.movedHead}}
	}
	return repo, nil
}

func (g *fakeGit) EnsureCommit(_ context.Context, _, _ string) error {
	g.operations = append(g.operations, "ensure")
	return nil
}

func (g *fakeGit) Checkout(_ context.Context, _, _, destination string) error {
	g.operations = append(g.operations, "checkout")
	for _, directory := range []string{product.RepoDir, ".git", "build"} {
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
packages:
  acme/tool:
    version: "1.0"
    files:
      - from: build/app.bin
        to: /
      - from: installer/installer.bin
        to: /
`
	if g.spec != "" {
		spec = g.spec
	}
	for name, content := range g.files {
		file := filepath.Join(destination, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
			return err
		}
		if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
			return err
		}
	}
	return os.WriteFile(filepath.Join(destination, product.RepoDir, "pipeline.yaml"), []byte(spec), 0o600)
}

type fakeDocker struct {
	runs       []string
	events     []string
	builds     int
	nextID     int
	containers map[string]*fakeDockerContainer
	failStage  string
	// failStatus is the exit status of a failing step; 1 when unset, and -1
	// for the engine failing instead of a step.
	failStatus    int
	failBuild     bool
	existingImage bool
	image         string
	labels        map[string]string
	args          map[string]string
	tags          []string
	pushed        []string
	logins        []*RegistryLogin
	pushOutput    string
	pushErr       error
	readinessErr  error
	// machine is where the engine says it runs; locateErr comes with it.
	machine   string
	locateErr error
	startErr  error
	// envSeen holds the environment of each ExecEnv call.
	envSeen []map[string]string
	// onRun, when set, is called with each command before it runs.
	onRun func(command string)
	// remote makes the stages write somewhere other than the host source, as a
	// pod does, so outputs reach the host only through CollectOutbox.
	remote bool
}

type fakeDockerContainer struct {
	source string
	inbox  string
}

func (d *fakeDocker) CheckBuildReadiness(context.Context) error { return d.readinessErr }

func (d *fakeDocker) ImageExists(_ context.Context, image string) (bool, error) {
	d.events = append(d.events, "image-check")
	d.image = image
	return d.existingImage, nil
}

func (d *fakeDocker) Tag(_ context.Context, _, reference string) error {
	d.tags = append(d.tags, reference)
	return nil
}

func (d *fakeDocker) Push(_ context.Context, image string, login *RegistryLogin) (string, error) {
	d.pushed = append(d.pushed, image)
	d.logins = append(d.logins, login)
	return d.pushOutput, d.pushErr
}

func (d *fakeDocker) Build(_ context.Context, _, _, _ string, labels, args map[string]string, live io.Writer) (string, error) {
	_, _ = io.WriteString(live, "image build output")
	d.args = args
	d.events = append(d.events, "image-build")
	d.labels = labels
	d.builds++
	if d.failBuild {
		return "image build output", os.ErrPermission
	}
	return "image build output", nil
}

func (d *fakeDocker) Locate(_ context.Context, id string) (StageHost, error) {
	if d.machine == "" {
		return StageHost{}, d.locateErr
	}
	return StageHost{Machine: d.machine, Container: id}, d.locateErr
}

func (d *fakeDocker) Start(_ context.Context, _, source, inbox string) (string, error) {
	d.events = append(d.events, "container-start")
	if d.startErr != nil {
		return "", d.startErr
	}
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

func (d *fakeDocker) CollectOutbox(_ context.Context, container string, patterns []string) (string, error) {
	d.events = append(d.events, "outbox-collect")
	if !d.remote {
		return "", nil
	}
	current := d.containers[container]
	root := current.source + ".outbox"
	if err := os.MkdirAll(root, 0o700); err != nil {
		return "", err
	}
	for _, name := range patterns {
		content, err := os.ReadFile(filepath.Join(current.source+".pod", name))
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(filepath.Join(root, name), content, 0o700); err != nil {
			return "", err
		}
	}
	return root, nil
}

func (d *fakeDocker) Exec(_ context.Context, container, script string, live io.Writer) (string, error) {
	command := stageCommands(script)
	return shownLive(live)(d.result("output of "+command, d.exec(container, command)))
}

// shownLive writes output to live a byte at a time, the hardest way to split it.
func shownLive(live io.Writer) func(string, error) (string, error) {
	return func(output string, err error) (string, error) {
		for index := range len(output) {
			_, _ = io.WriteString(live, output[index:index+1])
		}
		return output, err
	}
}

// result adds the marker a stage script prints when a step fails, as a shell
// running it would: a fake step failure is step 1 exiting with status 1, or
// d.failStatus when set. A failStatus of -1 is the engine failing rather than
// a step, which prints no marker.
func (d *fakeDocker) result(output string, err error) (string, error) {
	if err == nil || d.failStatus < 0 {
		return output, err
	}
	status := 1
	if d.failStatus != 0 {
		status = d.failStatus
	}
	return output + "\n" + stepMarker + " 1 " + strconv.Itoa(status) + "\n", err
}

// stageCommands recovers the steps from a stage script built by stageScript.
func stageCommands(script string) string {
	var commands []string
	for _, line := range strings.Split(strings.TrimSuffix(script, "\n"), "\n") {
		if strings.HasPrefix(line, "trap ") || strings.HasPrefix(line, stepVariable+"=") {
			continue
		}
		commands = append(commands, line)
	}
	return strings.Join(commands, "\n")
}

func (d *fakeDocker) exec(container, command string) error {
	current := d.containers[container]
	written := current.source
	if d.remote {
		written = current.source + ".pod"
		if err := os.MkdirAll(written, 0o700); err != nil {
			return err
		}
	}
	d.events = append(d.events, "stage-run")
	d.runs = append(d.runs, command)
	if d.onRun != nil {
		d.onRun(command)
	}
	if command == d.failStage {
		return os.ErrPermission
	}
	if command == "build" {
		if _, err := os.Stat(filepath.Join(current.source, ".git", "HEAD")); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(written, "app.bin"), []byte("build output"), 0o700)
	}
	if command != "installer" {
		return nil
	}
	inputRoot := filepath.Join(current.inbox, "binaries")
	input, err := os.ReadFile(filepath.Join(inputRoot, "app.bin"))
	if err != nil {
		return err
	}
	if string(input) != "build output" {
		return os.ErrInvalid
	}
	return os.WriteFile(filepath.Join(written, "installer.bin"), []byte("installer output"), 0o700)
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
	// history keeps the stages of every run; stages has the latest by name.
	history map[string]map[string]StageRun
	used    []RunPackage
	// detached holds the recorded stages, and ended the jobs that are over:
	// true for a cancelled one.
	detached []DetachedStage
	ended    map[string]bool
}

func (s *memoryStore) SaveDetachedStage(_ context.Context, stage DetachedStage) error {
	s.detached = append(s.detached, stage)
	return nil
}

func (s *memoryStore) DetachedStage(_ context.Context, eventID string) (DetachedStage, bool, error) {
	for _, stage := range slices.Backward(s.detached) {
		if stage.EventID == eventID {
			return stage, true, nil
		}
	}
	return DetachedStage{}, false, nil
}

func (s *memoryStore) DeleteDetachedStage(_ context.Context, runID, stage string) error {
	s.detached = slices.DeleteFunc(s.detached, func(d DetachedStage) bool { return d.RunID == runID && d.Stage == stage })
	return nil
}

func (s *memoryStore) AbandonedStages(context.Context) ([]AbandonedStage, error) {
	var abandoned []AbandonedStage
	for _, stage := range s.detached {
		if cancelled, ended := s.ended[stage.EventID]; ended {
			abandoned = append(abandoned, AbandonedStage{DetachedStage: stage, Cancelled: cancelled})
		}
	}
	return abandoned, nil
}

func (s *memoryStore) CloseRun(_ context.Context, runID string, cancelled bool, at time.Time) (Run, bool, error) {
	run, found := s.runs[runID]
	if !found || run.Status != "running" {
		return Run{}, false, nil
	}
	run.Status, run.FinishedAt, run.Error, run.Failure = StatusInterrupted, at, InterruptedMessage, &Failure{Kind: FailureInterrupted}
	if cancelled {
		run.Status, run.Error, run.Failure = "failed", CancelledMessage, &Failure{Kind: FailureKilled}
	}
	s.runs[runID] = run
	return run, true, nil
}

func (s *memoryStore) StageLogs(_ context.Context, runID, stage string) (map[string]string, bool, error) {
	recorded, found := s.history[runID][stage]
	return maps.Clone(recorded.Logs), found, nil
}

func (s *memoryStore) SaveRunPackage(_ context.Context, record RunPackage) error {
	s.used = append(s.used, record)
	return nil
}
func (*memoryStore) IndexPackage(context.Context, packagestore.Package) error { return nil }

func (s *memoryStore) Outcomes(_ context.Context, identity string) ([]Run, error) {
	var built []Run
	for _, run := range s.runs {
		if identity != "" && run.BaseIdentity == identity && (run.Status == "succeeded" || run.Status == "failed" || run.Status == StatusInterrupted) && run.ReusedRun == "" {
			built = append(built, run)
		}
	}
	slices.SortFunc(built, func(a, b Run) int { return b.StartedAt.Compare(a.StartedAt) })
	return built, nil
}

func (s *memoryStore) MarkPassedOnRetry(_ context.Context, identity, runID string, _ bool) error {
	for id, run := range s.runs {
		if id != runID && run.BaseIdentity == identity && run.Status == "failed" && run.ReusedRun == "" &&
			run.PassedOnRetry == "" && run.Failure != nil && run.Failure.Kind == FailureBuild {
			run.PassedOnRetry = runID
			s.runs[id] = run
		}
	}
	return nil
}

func (s *memoryStore) RunPackages(_ context.Context, runID string) ([]RunPackage, error) {
	var records []RunPackage
	for _, record := range s.used {
		if record.RunID == runID {
			records = append(records, record)
		}
	}
	return records, nil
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
	// Like the database, which does not keep the default branch.
	repo := s.repo
	repo.DefaultBranch = ""
	return repo, nil
}
func (s *memoryStore) SaveRun(_ context.Context, run Run) error {
	if s.runs == nil {
		s.runs = make(map[string]Run)
	}
	s.runs[run.ID] = run
	return nil
}
func (s *memoryStore) SaveStage(ctx context.Context, stage StageRun) error {
	// Like the database, refuse to write for a cancelled caller.
	if err := ctx.Err(); err != nil {
		return err
	}
	if s.stages == nil {
		s.stages = make(map[string]StageRun)
		s.history = make(map[string]map[string]StageRun)
	}
	if s.history[stage.RunID] == nil {
		s.history[stage.RunID] = make(map[string]StageRun)
	}
	// Like the database, keep what the stage was planned with.
	if planned, found := s.history[stage.RunID][stage.Name]; found {
		stage.Needs = planned.Needs
	}
	// The caller goes on changing its phases.
	stage.Phases, stage.Logs = slices.Clone(stage.Phases), maps.Clone(stage.Logs)
	s.stages[stage.Name] = stage
	s.history[stage.RunID][stage.Name] = stage
	return nil
}

func (s *memoryStore) CloseInterrupted(_ context.Context, repositoryID, commit string, at time.Time) ([]Run, error) {
	var closed []Run
	for id, run := range s.runs {
		if run.Repository != repositoryID || run.Commit != commit || run.Status != "running" {
			continue
		}
		run.Status, run.FinishedAt, run.Error, run.ReusedRun = StatusInterrupted, at, InterruptedMessage, ""
		run.Failure = &Failure{Kind: FailureInterrupted}
		for name, stage := range s.history[id] {
			if stage.Status == "running" {
				stage.Status, stage.FinishedAt, stage.Error = StatusInterrupted, at, InterruptedMessage
				run.Failure.Stage = name
				s.history[id][name] = stage
			}
		}
		s.runs[id] = run
		closed = append(closed, run)
	}
	return closed, nil
}
func (s *memoryStore) Runs(_ context.Context, id string) ([]Run, error) {
	if id == "" {
		return slices.Collect(maps.Values(s.runs)), nil
	}
	if run, found := s.runs[id]; found {
		return []Run{run}, nil
	}
	return nil, nil
}
func (s *memoryStore) Stages(ctx context.Context, runID string) ([]StageRun, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	var stages []StageRun
	for _, stage := range s.history[runID] {
		// Like the database, listings leave the logs out.
		stage.Logs = nil
		stages = append(stages, stage)
	}
	slices.SortFunc(stages, func(a, b StageRun) int { return a.Position - b.Position })
	return stages, nil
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

func TestBuildVersionReachesStepsIdentityAndLabels(t *testing.T) {
	workspace := t.TempDir()
	commit := strings.Repeat("a", 40)
	repo := Repository{ID: "git:1", URL: "https://example.com/acme/tool", FullName: "acme/tool", DefaultBranch: "main",
		Branches: []Branch{{Name: "main", Head: commit}}}
	store := &memoryStore{repo: repo}
	packages := packagestore.Local{Root: t.TempDir()}
	git := &fakeGit{
		repo:    repo,
		files:   map[string]string{version.DefaultFile: "1.4.12\n"},
		version: version.Build{Number: version.Number{Major: 1, Minor: 4, Hotfix: 12}, Height: 7},
		spec: `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
  stamp:
    container: {dockerfile: build/Dockerfile}
    steps: ["stamp ${{ build.version }} ${{ build.version_full }}"]
packages:
  acme/tool:
    files: [{from: build/app.bin, to: /}]
`,
	}
	service := Service{
		Images: fakeImages{}, Workspace: workspace, Store: store, Docker: &fakeDocker{}, Git: git,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packages,
	}
	run, err := service.Trigger(context.Background(), repo.URL, commit, "manual")
	if err != nil {
		t.Fatal(err)
	}
	if run.Version != "1.4.12.7" || store.runs[run.ID].Version != "1.4.12.7" {
		t.Fatalf("run version = %q, recorded %q", run.Version, store.runs[run.ID].Version)
	}
	if got := store.stages["stamp"].Logs["stage_run"]; !strings.Contains(got, "$ stamp 1.4.12.7 1.4.12.7+aaaaaaaaaaaa") {
		t.Fatalf("stage log = %q", got)
	}
	want, err := NewManifest(repo.ID, commit, "1.4.12.7", nil).Fingerprint()
	if err != nil {
		t.Fatal(err)
	}
	if run.EffectiveIdentity != want {
		t.Fatalf("identity = %s, want the fingerprint with the version, %s", run.EffectiveIdentity, want)
	}
	if _, err := packages.Resolve(context.Background(), "acme/tool", "1.4.12.7"); err != nil {
		t.Fatalf("the default branch head did not move the build version's label: %v", err)
	}
	if !slices.Contains(git.operations, "version") {
		t.Fatalf("Git operations = %v, want the version worked out", git.operations)
	}
}

func TestLoadPipelineChecksVersioning(t *testing.T) {
	const stage = "stages:\n  build:\n    container: {dockerfile: Dockerfile}\n"
	checkout := func(t *testing.T, files map[string]string) string {
		t.Helper()
		root := t.TempDir()
		files["Dockerfile"] = "FROM scratch\n"
		for name, content := range files {
			file := filepath.Join(root, filepath.FromSlash(name))
			if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(file, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		return root
	}
	for name, test := range map[string]struct {
		files map[string]string
		want  string
	}{
		"a named file that is missing": {
			files: map[string]string{product.PipelineFile: "versioning: {file: VERSION}\n" + stage},
			want:  `versioning.file "VERSION" does not exist`,
		},
		"a version that does not parse": {
			files: map[string]string{product.PipelineFile: stage, version.DefaultFile: "1.4\n"},
			want:  "must be major.minor.hotfix",
		},
		"a package version beside a version file": {
			files: map[string]string{version.DefaultFile: "1.0.0\n", product.PipelineFile: stage +
				"    outbox: [app]\npackages:\n  acme/app:\n    version: \"2.0\"\n    files: [{from: build/app}]\n"},
			want: `package "acme/app" sets version`,
		},
		"a step that uses the version without a version file": {
			files: map[string]string{product.PipelineFile: stage + "    steps: [\"make VERSION=${{ build.version }}\"]\n"},
			want:  "there is no version file in this commit",
		},
	} {
		_, _, err := LoadPipeline(checkout(t, test.files))
		var validation *PipelineValidationError
		if !errors.As(err, &validation) || !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s: error = %v, want a validation error containing %q", name, err, test.want)
		}
	}
	for name, files := range map[string]map[string]string{
		"no version file":  {product.PipelineFile: stage},
		"the default file": {product.PipelineFile: stage, version.DefaultFile: "1.0.0\n"},
		"a named file":     {product.PipelineFile: "versioning: {file: build/VERSION}\n" + stage, "build/VERSION": "1.0.0"},
	} {
		if _, _, err := LoadPipeline(checkout(t, files)); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}
