package build

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/packagestore"
	"app/internal/version"
)

// fakeFolder gives a local build the files that fakeGit checks out.
type fakeFolder struct {
	git  *fakeGit
	base *version.Build
}

func (f fakeFolder) Copy(ctx context.Context, destination string) error {
	return f.git.Checkout(ctx, "", "", destination)
}

func (f fakeFolder) BaseVersion(context.Context) (version.Build, error) {
	if f.base == nil {
		return version.Build{}, version.ErrNone
	}
	return *f.base, nil
}

// signedRelease publishes one package from what it builds and one from what it
// signs, and has a stage that needs a credential.
const signedRelease = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
  sign:
    sign: {certificate: release, from: build, files: [app.bin]}
  after-sign:
    container: {dockerfile: build/Dockerfile}
    inbox: {signed: sign}
    steps: [check]
  upload:
    container: {dockerfile: build/Dockerfile}
    credentials: [team/npm-token]
    steps: [upload]
packages:
  acme/tool:
    files: [{from: build/app.bin, to: /}]
  acme/signed:
    files: [{from: sign/app.bin, to: /}]
`

func (f *reuseFixture) local(t *testing.T, change func(*LocalRequest)) (*LocalBuild, error) {
	t.Helper()
	id, err := NewRunID()
	if err != nil {
		t.Fatal(err)
	}
	request := LocalRequest{
		RunID: id, Repository: Repository{ID: f.repo.ID, URL: f.repo.URL, FullName: f.repo.FullName},
		Commit: f.commit, Uncommitted: true, Files: fakeFolder{git: f.git, base: &f.git.version},
		Pipeline: strings.NewReader(f.git.spec), PipelineName: "pipeline.yaml",
		CheckCredentials: func(names []string) error { return fmt.Errorf("needs credential %s", names[0]) },
	}
	if change != nil {
		change(&request)
	}
	build, err := f.service.PrepareLocal(t.Context(), request)
	if err == nil {
		t.Cleanup(func() {
			if err := build.Close(); err != nil {
				t.Error(err)
			}
		})
	}
	return build, err
}

func TestALocalBuildRunsWhatItCanAndReportsTheRest(t *testing.T) {
	// The commit is not the default branch's head, and the same inputs built
	// before: neither matters to a local build.
	f := newReuseFixture(t, strings.Repeat("b", 40))
	f.git.spec = signedRelease
	progress := &recordedProgress{}
	f.service.Progress, f.service.Git = progress, nil
	var run Run
	for range 2 {
		local, err := f.local(t, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := local.Plan(t.Context()); err != nil {
			t.Fatal(err)
		}
		wantStages := []LocalStage{
			{Name: "build"},
			{Name: "sign", Skipped: `signing with certificate "release" needs a control repo`},
			{Name: "after-sign", Skipped: "needs stage sign, which is skipped"},
			{Name: "upload", Credentials: []string{"team/npm-token"}, Skipped: "needs credential team/npm-token"},
		}
		if fmt.Sprintf("%+v", local.Stages) != fmt.Sprintf("%+v", wantStages) {
			t.Fatalf("stages = %+v, want %+v", local.Stages, wantStages)
		}
		wantPackages := []LocalPackage{
			{Name: "acme/signed", Version: "1.4.12.7", NotMade: "needs stage sign, which is skipped"},
			{Name: "acme/tool", Version: "1.4.12.7"},
		}
		if !slices.Equal(local.Packages, wantPackages) {
			t.Fatalf("packages = %+v, want %+v", local.Packages, wantPackages)
		}
		if run, err = local.Run(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(f.docker.runs, []string{"build", "build"}) {
		t.Fatalf("steps run = %v, want the build each time", f.docker.runs)
	}
	if run.Status != "succeeded" || run.Trigger != TriggerLocalUncommitted || run.BaseIdentity != "" || run.Version != "1.4.12.7" {
		t.Fatalf("run = %+v", run)
	}
	for position, name := range []string{"build", "sign", "after-sign", "upload"} {
		stage := f.store.history[run.ID][name]
		want := "skipped"
		if name == "build" {
			want = "succeeded"
		}
		if stage.Status != want || stage.Position != position+1 {
			t.Errorf("stage %s is %s at %d, want %s at %d", name, stage.Status, stage.Position, want, position+1)
		}
	}
	entry, err := f.packages.Resolve(t.Context(), "acme/tool", "1.4.12.7")
	if err != nil {
		t.Fatal(err)
	}
	if !entry.Local || !entry.Uncommitted {
		t.Errorf("manifest = %+v, want a local build with uncommitted changes", entry.Manifest)
	}
	if _, err := f.packages.Load(t.Context(), "acme/signed"); !errors.Is(err, packagestore.ErrNotFound) {
		t.Errorf("the package that needs signing: %v, want not found", err)
	}
	if left, _ := filepath.Glob(filepath.Join(f.service.Workspace, "run-*")); len(left) != 0 {
		t.Errorf("left behind: %v", left)
	}
}

func TestSelectedStagesBringWhatTheyNeed(t *testing.T) {
	f := newInterruptFixture(t)
	local, err := f.local(t, func(r *LocalRequest) { r.Stages = []string{"build"} })
	if err != nil {
		t.Fatal(err)
	}
	if err := local.Plan(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(local.Stages) != 1 || local.Packages[0].NotMade != "needs stage installer, which was not asked for" {
		t.Fatalf("stages = %+v, packages = %+v", local.Stages, local.Packages)
	}
	if run, err := local.Run(t.Context()); err != nil || run.Status != "succeeded" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if local, err = f.local(t, func(r *LocalRequest) { r.Stages = []string{"installer"} }); err != nil || len(local.Stages) != 2 {
		t.Fatalf("installer brings %+v, %v; want build too", local, err)
	}
	if _, err = f.local(t, func(r *LocalRequest) { r.Stages = []string{"instaler"} }); err == nil || !strings.Contains(err.Error(), "build, installer") {
		t.Fatalf("an unknown stage: %v, want the stages there are", err)
	}
}

func TestALocalBuildThatCannotStartRecordsNothing(t *testing.T) {
	const consumer = `dependencies:
  greet: {package: acme/greet, version: "0.1.0"}
  unused: {package: acme/unused, version: "9"}
stages:
  build:
    container: {dockerfile: build/Dockerfile}
    inbox: {greet: dependency.greet}
    steps: [build]
`
	f := newReuseFixture(t, "")
	f.git.spec = consumer
	local, err := f.local(t, nil)
	if err != nil {
		t.Fatal(err)
	}
	var missing *MissingPackagesError
	if err := local.Plan(t.Context()); !errors.As(err, &missing) || !slices.Equal(missing.Packages, []string{"acme/greet@0.1.0"}) {
		t.Fatalf("plan = %v, want only the package that a stage takes to be missing", err)
	}
	f.docker.readinessErr = errors.New("no engine")
	if err := local.Plan(t.Context()); !errors.Is(err, ErrNothingToRun) || local.Stages[0].Skipped != "no engine" {
		t.Fatalf("plan without an engine = %v, %+v", err, local.Stages)
	}
	if len(f.store.runs) != 0 || len(f.docker.runs) != 0 {
		t.Fatalf("recorded %v, ran %v", f.store.runs, f.docker.runs)
	}
}

func TestTheVersionOfFilesCountsOnlyWhenTheyKeepIt(t *testing.T) {
	for name, test := range map[string]struct {
		file string
		base *version.Build
		want string
	}{
		"kept":         {"1.4.12", &version.Build{Number: version.Number{Major: 1, Minor: 4, Hotfix: 12}, Height: 7}, "1.4.12.7+aaaaaaaaaaaa.local"},
		"changed":      {"1.5.0", &version.Build{Number: version.Number{Major: 1, Minor: 4, Hotfix: 12}, Height: 7}, "1.5.0.0+aaaaaaaaaaaa.local"},
		"never stated": {"1.5.0", nil, "1.5.0.0+aaaaaaaaaaaa.local"},
	} {
		f := newReuseFixture(t, "")
		f.git.files[version.DefaultFile] = test.file
		local, err := f.local(t, func(r *LocalRequest) { r.Files = fakeFolder{git: f.git, base: test.base} })
		if err != nil {
			t.Fatal(err)
		}
		if got := local.Version.Full(); got != test.want {
			t.Errorf("%s: version %s, want %s", name, got, test.want)
		}
	}
}

func TestALocalBuildEndsTheOneThatWasKilled(t *testing.T) {
	f := newReuseFixture(t, "")
	dead := Run{ID: strings.Repeat("d", 32), Repository: f.repo.ID, Status: "running"}
	other := Run{ID: strings.Repeat("e", 32), Repository: "git:2", Status: "running"}
	f.store.runs = map[string]Run{dead.ID: dead, other.ID: other}
	// Left by one that was killed before it had a run, too.
	left := filepath.Join(f.service.Workspace, localDirectory(f.repo.ID)+"1")
	others := filepath.Join(f.service.Workspace, localDirectory(other.Repository)+"1")
	for _, folder := range []string{left, others} {
		if err := os.MkdirAll(folder, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.local(t, nil); err != nil {
		t.Fatal(err)
	}
	if got := f.store.runs[dead.ID].Status; got != StatusInterrupted {
		t.Errorf("the killed run is %s, want interrupted", got)
	}
	if got := f.store.runs[other.ID].Status; got != "running" {
		t.Errorf("another repository's run is %s, want running", got)
	}
	if _, err := os.Stat(left); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("its folder is still there: %v", err)
	}
	if _, err := os.Stat(others); err != nil {
		t.Errorf("the folder of another repository's build is gone: %v", err)
	}
}
