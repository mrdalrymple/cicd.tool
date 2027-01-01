package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"app/internal/artifact"
	"app/internal/packagestore"
	"app/internal/version"
)

// reuseFixture is a versioned repository whose pipeline builds one stage and
// publishes one package, with a clock that moves on with every reading.
type reuseFixture struct {
	commit   string
	repo     Repository
	store    *memoryStore
	git      *fakeGit
	docker   *fakeDocker
	packages packagestore.Local
	service  Service
}

func newReuseFixture(t *testing.T, head string) *reuseFixture {
	t.Helper()
	workspace := t.TempDir()
	f := &reuseFixture{commit: strings.Repeat("a", 40), docker: &fakeDocker{}, packages: packagestore.Local{Root: t.TempDir()}}
	if head == "" {
		head = f.commit
	}
	f.repo = Repository{ID: "git:1", URL: "https://example.com/acme/tool", FullName: "acme/tool", DefaultBranch: "main",
		Branches: []Branch{{Name: "main", Head: head}}}
	f.store = &memoryStore{repo: f.repo}
	f.git = &fakeGit{
		repo:    f.repo,
		files:   map[string]string{version.DefaultFile: "1.4.12\n"},
		version: version.Build{Number: version.Number{Major: 1, Minor: 4, Hotfix: 12}, Height: 7},
		spec: `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
packages:
  acme/tool:
    files: [{from: build/app.bin, to: /}]
`,
	}
	clock := time.Unix(1000, 0).UTC()
	f.service = Service{
		Images: fakeImages{}, Workspace: workspace, Store: f.store, Docker: f.docker, Git: f.git,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  f.packages,
		Now: func() time.Time {
			clock = clock.Add(time.Second)
			return clock
		},
	}
	return f
}

func (f *reuseFixture) trigger(t *testing.T) Run {
	t.Helper()
	run, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
	if err != nil {
		t.Fatal(err)
	}
	return run
}

func (f *reuseFixture) published(runID string) []RunPackage {
	var records []RunPackage
	for _, record := range f.store.used {
		if record.RunID == runID && record.Role == PackagePublished {
			records = append(records, record)
		}
	}
	return records
}

func TestTriggerReusesAnEarlierBuildOfTheSameInputs(t *testing.T) {
	f := newReuseFixture(t, "")
	first := f.trigger(t)
	second := f.trigger(t)
	if second.ID == first.ID || second.Status != "succeeded" || second.ReusedRun != first.ID {
		t.Fatalf("second run = %+v, want a succeeded reuse of %s", second, first.ID)
	}
	if second.EffectiveIdentity != first.EffectiveIdentity || second.Version != first.Version {
		t.Fatalf("reuse identity %s version %s, want %s %s", second.EffectiveIdentity, second.Version, first.EffectiveIdentity, first.Version)
	}
	if len(f.docker.runs) != 1 || f.docker.builds != 1 {
		t.Fatalf("stage runs %v, image builds %d: the reuse must not build", f.docker.runs, f.docker.builds)
	}
	if recorded := f.store.runs[second.ID]; recorded.ReusedRun != first.ID || recorded.FinishedAt.IsZero() {
		t.Fatalf("recorded reuse = %+v", recorded)
	}
	built, reused := f.published(first.ID), f.published(second.ID)
	if len(reused) != 1 || reused[0].Digest != built[0].Digest || reused[0].ProducerRunID != first.ID {
		t.Fatalf("reuse published %+v, want the first run's package %+v", reused, built)
	}
}

func TestTriggerBuildsAgainAfterAnInfrastructureOrKilledFailure(t *testing.T) {
	for name, status := range map[string]int{"engine failure": -1, "out of memory": 137} {
		t.Run(name, func(t *testing.T) {
			f := newReuseFixture(t, "")
			f.docker.failStage, f.docker.failStatus = "build", status
			first, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
			if err == nil {
				t.Fatal("first run succeeded, want the failure")
			}
			want := FailureInfrastructure
			if status > 0 {
				want = FailureKilled
			}
			if first.Failure == nil || first.Failure.Kind != want || f.store.runs[first.ID].Failure.Kind != want {
				t.Fatalf("failure = %+v, want %s", first.Failure, want)
			}
			f.docker.failStage = ""
			second := f.trigger(t)
			if second.ReusedRun != "" || len(f.docker.runs) != 2 {
				t.Fatalf("second run = %+v after stage runs %v, want a new build", second, f.docker.runs)
			}
		})
	}
}

func TestABuildFailureIsRepeatedUntilARebuildPasses(t *testing.T) {
	f := newReuseFixture(t, "")
	f.docker.failStage = "build"
	first, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
	if err == nil {
		t.Fatal("first run succeeded, want the failure")
	}
	want := Failure{Kind: FailureBuild, Stage: "build", Phase: "stage_run", Step: 1, Command: "build", ExitStatus: 1}
	got := *first.Failure
	got.Excerpt = ""
	if got != want || !strings.Contains(first.Failure.Excerpt, "output of build") || strings.Contains(first.Failure.Excerpt, stepMarker) {
		t.Fatalf("failure = %+v, want %+v with the step's output", *first.Failure, want)
	}
	if log := f.store.stages["build"].Logs["stage_run"]; strings.Contains(log, stepMarker) {
		t.Fatalf("the stage log shows the marker: %q", log)
	}

	// Nothing changed, so the same inputs are not run again.
	f.docker.failStage = ""
	second, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
	if !errors.Is(err, ErrSameInputsFailed) || second.Status != "failed" || second.ReusedRun != first.ID ||
		second.Failure == nil || second.Failure.Kind != FailureBuild || len(f.docker.runs) != 1 {
		t.Fatalf("second run = %+v, %v after stage runs %v; want the failure repeated without running", second, err, f.docker.runs)
	}

	// A rebuild passes: the failure did not come from the inputs.
	rebuild, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "flaky test"})
	if err != nil || rebuild.Status != "succeeded" {
		t.Fatalf("rebuild = %+v, %v", rebuild, err)
	}
	if passed := f.store.runs[first.ID].PassedOnRetry; passed != rebuild.ID {
		t.Fatalf("first run passed on retry = %q, want %s", passed, rebuild.ID)
	}
	if repeated := f.store.runs[second.ID].PassedOnRetry; repeated != "" {
		t.Fatalf("the repeat record was marked too: %q", repeated)
	}
	if next := f.trigger(t); next.ReusedRun != rebuild.ID {
		t.Fatalf("next run reused %q, want the rebuild %s", next.ReusedRun, rebuild.ID)
	}
}

func TestTriggerBuildsAgainWhenAnEarlierPackageIsGone(t *testing.T) {
	f := newReuseFixture(t, "")
	first := f.trigger(t)
	record := f.published(first.ID)[0]
	entry, err := f.packages.Entry(context.Background(), record.Package, packagestore.EntryName(record.Commit, record.Digest, record.Profile))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.RemoveAll(filepath.Dir(entry.Dir)); err != nil {
		t.Fatal(err)
	}
	if _, err := f.packages.Entry(context.Background(), record.Package, entry.Name); err == nil {
		t.Fatal("the entry is still there; the test removed the wrong directory")
	}
	second := f.trigger(t)
	if second.ReusedRun != "" || len(f.docker.runs) != 2 {
		t.Fatalf("second run = %+v after stage runs %v, want a new build", second, f.docker.runs)
	}
}

func TestReuseAtTheDefaultBranchHeadMovesTheVersionLabel(t *testing.T) {
	f := newReuseFixture(t, strings.Repeat("b", 40))
	first := f.trigger(t)
	if _, err := f.packages.Resolve(context.Background(), "acme/tool", "1.4.12.7"); err == nil {
		t.Fatal("a build away from the default branch head moved the label")
	}
	// The commit reaches the default branch, for example by a fast-forward.
	f.git.repo.Branches = []Branch{{Name: "main", Head: f.commit}}
	second := f.trigger(t)
	if second.ReusedRun != first.ID {
		t.Fatalf("second run = %+v, want a reuse of %s", second, first.ID)
	}
	labelled, err := f.packages.Resolve(context.Background(), "acme/tool", "1.4.12.7")
	if err != nil {
		t.Fatalf("the reuse did not move the label: %v", err)
	}
	if built := f.published(first.ID)[0]; labelled.Digest != built.Digest || labelled.Commit != f.commit {
		t.Fatalf("label points at %s %s, want the first run's entry", labelled.Commit, labelled.Digest)
	}
	if reused := f.published(second.ID); len(reused) != 1 || reused[0].Selector != "1.4.12.7" {
		t.Fatalf("reuse published %+v, want the moved label recorded", reused)
	}
	if !slices.Equal(f.docker.runs, []string{"build"}) {
		t.Fatalf("stage runs %v, want one", f.docker.runs)
	}
}

func TestRebuildBuildsAgainWithAMarkedIdentity(t *testing.T) {
	f := newReuseFixture(t, "")
	first := f.trigger(t)
	rebuild := func() Run {
		t.Helper()
		run, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
			RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: " base image patched "})
		if err != nil {
			t.Fatal(err)
		}
		return run
	}
	second, third := rebuild(), rebuild()
	if len(f.docker.runs) != 3 {
		t.Fatalf("stage runs %v, want every rebuild to build", f.docker.runs)
	}
	for _, run := range []Run{first, second, third} {
		if run.Inputs == nil || fingerprintOf(t, *run.Inputs) != run.EffectiveIdentity {
			t.Errorf("inputs %+v do not have the identity of run %s", run.Inputs, run.ID)
		}
		packages, err := f.store.RunPackages(context.Background(), run.ID)
		if err != nil {
			t.Fatal(err)
		}
		recovered := RecoverInputs(run, packages)
		if recovered == nil || fingerprintOf(t, *recovered) != run.EffectiveIdentity {
			t.Errorf("inputs of run %s were not recovered: %+v", run.ID, recovered)
		}
		run.Commit = "another"
		if RecoverInputs(run, nil) != nil {
			t.Error("inputs with another identity were given as the run's")
		}
	}
	for _, run := range []Run{second, third} {
		if run.ReusedRun != "" || run.RebuildReason != "base image patched" || run.BaseIdentity != first.EffectiveIdentity {
			t.Fatalf("rebuild = %+v, want a build with the reason and the first run's base identity", run)
		}
	}
	if second.EffectiveIdentity == first.EffectiveIdentity || third.EffectiveIdentity == second.EffectiveIdentity {
		t.Fatalf("identities %s %s %s, want every rebuild distinct", first.EffectiveIdentity, second.EffectiveIdentity, third.EffectiveIdentity)
	}
	if first.BaseIdentity != first.EffectiveIdentity {
		t.Fatalf("ordinary run base %s effective %s, want them equal", first.BaseIdentity, first.EffectiveIdentity)
	}
	// An ordinary trigger afterwards reuses the newest build, the last rebuild.
	if next := f.trigger(t); next.ReusedRun != third.ID {
		t.Fatalf("next run reused %q, want the newest rebuild %s", next.ReusedRun, third.ID)
	}
}

func TestRebuildNeedsAReason(t *testing.T) {
	for _, reason := range []string{"  ", "two\nlines", strings.Repeat("x", maxRebuildReason+1)} {
		if _, err := CheckRebuildReason(reason); err == nil {
			t.Errorf("reason %q accepted", reason)
		}
	}
	if reason, err := CheckRebuildReason("  signer renewed "); err != nil || reason != "signer renewed" {
		t.Fatalf("reason = %q, %v", reason, err)
	}
}

func TestAFailureThatPassedOnRetryIsNotRepeated(t *testing.T) {
	f := newReuseFixture(t, "")
	f.docker.failStage = "build"
	if _, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual"); err == nil {
		t.Fatal("first run succeeded")
	}
	f.docker.failStage = ""
	rebuild, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "flaky test"})
	if err != nil {
		t.Fatal(err)
	}
	// The run that passed is deleted; the link still says the inputs can pass.
	delete(f.store.runs, rebuild.ID)
	next := f.trigger(t)
	if next.Status != "succeeded" || next.ReusedRun != "" || len(f.docker.runs) != 3 {
		t.Fatalf("next run = %+v after stage runs %v, want a new build", next, f.docker.runs)
	}
}

func TestARunRecordsThePackagesItIsToPublish(t *testing.T) {
	f := newReuseFixture(t, "")
	unpublished := func(runID string) string {
		t.Helper()
		records, err := f.store.RunPackages(context.Background(), runID)
		if err != nil {
			t.Fatal(err)
		}
		var names []string
		for _, record := range UnpublishedPackages(records) {
			names = append(names, record.Package+" "+record.Profile)
		}
		return strings.Join(names, ",")
	}
	const declared = "acme/tool " + packagestore.ProfileNone
	f.docker.failStage, f.docker.failStatus = "build", 1
	failed, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
	if err == nil {
		t.Fatal("the build succeeded, want its stage to fail")
	}
	if got := unpublished(failed.ID); got != declared {
		t.Errorf("a failed build did not publish %q, want %q", got, declared)
	}
	repeated, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual")
	if !errors.Is(err, ErrSameInputsFailed) {
		t.Fatalf("building the same inputs again: %v", err)
	}
	if got := unpublished(repeated.ID); got != declared {
		t.Errorf("a repeated failure did not publish %q, want %q", got, declared)
	}
	f.docker.failStage = ""
	built, err := f.service.TriggerRequest(context.Background(), TriggerRequest{RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "fixed"})
	if err != nil {
		t.Fatal(err)
	}
	if got := unpublished(built.ID); got != "" {
		t.Errorf("a finished build is still to publish %q", got)
	}
	if reused := f.trigger(t); reused.ReusedRun != built.ID || unpublished(reused.ID) != "" {
		t.Errorf("a reuse of %q is still to publish %q", reused.ReusedRun, unpublished(reused.ID))
	}
}
