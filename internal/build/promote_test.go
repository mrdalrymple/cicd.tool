package build

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/packagestore"
	"app/internal/pipeline"
	"app/internal/signing"
)

// releasePipeline signs a program, packs it, and signs the package. The docs
// stage depends on nothing.
const releasePipeline = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [compile]
    outbox: [app.bin]
  sign-app:
    sign: {certificate: release, from: build, files: ["*.bin"]}
  installer:
    container: {dockerfile: build/Dockerfile}
    inbox: {binaries: sign-app}
    steps: [pack]
    outbox: [packed.bin]
  sign-installer:
    sign: {certificate: release, from: installer, files: ["*.bin"]}
  docs:
    container: {dockerfile: build/Dockerfile}
    steps: [compile docs]
    outbox: [app.bin]
packages:
  acme/tool:
    files:
      - {from: sign-installer/packed.bin, to: /}
      - {from: docs/app.bin, to: docs/}
`

// packPipeline packs a library into an installer, and signs only that: the
// installer comes before any signing stage.
const packPipeline = `dependencies:
  lib: {package: acme/lib, version: "1.0"}
stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [compile]
    outbox: [app.bin]
  installer:
    container: {dockerfile: build/Dockerfile}
    inbox: {binaries: build, lib: dependency.lib}
    steps: [pack]
    outbox: [packed.bin]
  sign-installer:
    sign: {certificate: release, from: installer, files: ["*.bin"]}
packages:
  acme/tool:
    files: [{from: sign-installer/packed.bin, to: /}]
`

const unsignedPipeline = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [compile]
    outbox: [app.bin]
packages:
  acme/tool:
    files: [{from: build/app.bin, to: /}]
`

// packDocker runs stages whose outputs show what went into them. "compile"
// writes app.bin, "pack" joins every file of its inbox into packed.bin, and the
// signer appends the certificate's name to what it signs.
type packDocker struct {
	*fakeDocker
	// signature follows the certificate, as a time stamp would.
	signature string
	fail      string
}

func (d *packDocker) WithWorkspace(string) (Docker, error) { return packSigner{d}, nil }

func (d *packDocker) Exec(_ context.Context, id, script string, _ io.Writer) (string, error) {
	command := stageCommands(script)
	d.runs = append(d.runs, command)
	if d.fail == command {
		return d.result("", errors.New("exit status 1"))
	}
	container := d.containers[id]
	if command != "pack" {
		return "", os.WriteFile(filepath.Join(container.source, "app.bin"), []byte(command), 0o600)
	}
	var packed []string
	err := filepath.WalkDir(container.inbox, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		content, err := os.ReadFile(path)
		packed = append(packed, string(content))
		return err
	})
	return "", errors.Join(err, os.WriteFile(filepath.Join(container.source, "packed.bin"), []byte("pack("+strings.Join(packed, "+")+")"), 0o600))
}

type packSigner struct{ *packDocker }

func (d packSigner) ExecEnv(_ context.Context, id, _ string, env map[string]string, _ io.Writer) (string, error) {
	d.runs = append(d.runs, "sign")
	if d.fail == "sign" {
		return "", errors.New("the signing service is down")
	}
	container := d.containers[id]
	list, err := os.ReadFile(filepath.Join(container.inbox, "files.txt"))
	if err != nil {
		return "", err
	}
	for _, file := range strings.Fields(string(list)) {
		path := filepath.Join(container.source, file)
		content, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if err := os.WriteFile(path, []byte(string(content)+"["+env[signing.EnvCertificate]+d.signature+"]"), 0o600); err != nil {
			return "", err
		}
	}
	return "", nil
}

type promoteFixture struct {
	*reuseFixture
	docker *packDocker
	config *fakeSigning
}

func newPromoteFixture(t *testing.T, spec string) *promoteFixture {
	t.Helper()
	f := &promoteFixture{reuseFixture: newReuseFixture(t, "")}
	f.git.spec, f.git.branches = spec, []string{"main"}
	f.docker = &packDocker{fakeDocker: f.reuseFixture.docker}
	f.config = &fakeSigning{
		resolved: signing.Resolved{
			ID: "release", Profile: "preprod", Certificate: "Acme preprod", SignerName: "linux", Hash: strings.Repeat("a", 64),
			Signer: signing.Signer{Platform: "linux/amd64", Command: "sign"},
		},
		promotions: map[string]signing.Promotion{
			"release": {Profile: "production", Eligible: signing.Eligible{ReachableFrom: []string{"main"}}},
		},
	}
	f.service.Docker, f.service.Signing, f.service.SignerCredentials = f.docker, f.config, f.config
	return f
}

func (f *promoteFixture) promote(ctx context.Context, runID string) (Run, error) {
	request, err := f.service.CheckPromotion(ctx, runID, "release")
	if err != nil {
		return Run{}, err
	}
	request.Ref = "refs/tags/v1.4.12.7"
	f.docker.runs = nil
	return f.service.TriggerRequest(ctx, request)
}

func (f *promoteFixture) mustPromote(t *testing.T, runID string) Run {
	t.Helper()
	run, err := f.promote(context.Background(), runID)
	if err != nil {
		t.Fatal(err)
	}
	return run
}

// released returns a file of the package released under a version.
func (f *promoteFixture) released(t *testing.T, file string) string {
	t.Helper()
	entry, err := f.packages.ResolveIn(context.Background(), "production", "acme/tool", "1.4.12.7")
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(entry.Dir, file))
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

func TestPromotionRunsOnlyWhatSigningChanges(t *testing.T) {
	f := newPromoteFixture(t, releasePipeline)
	built := f.trigger(t)
	run := f.mustPromote(t, built.ID)
	if run.Status != "succeeded" || run.Promotion != "release" || run.PromotedRun != built.ID || run.Version != built.Version {
		t.Fatalf("run = %+v", run)
	}
	if want := []string{"sign", "pack", "sign"}; !slices.Equal(f.docker.runs, want) {
		t.Errorf("ran %v, want %v", f.docker.runs, want)
	}
	// The signer got the unsigned program, not the one with a preprod signature.
	if got, want := f.released(t, "packed.bin"), "pack(compile[Acme production])[Acme production]"; got != want {
		t.Errorf("released %q, want %q", got, want)
	}
	if got := f.released(t, "docs/app.bin"); got != "compile docs" {
		t.Errorf("released docs %q", got)
	}
	positions := map[int]bool{}
	for name, stage := range f.store.history[run.ID] {
		positions[stage.Position] = true
		if kept := name == "build" || name == "docs"; kept != (stage.KeptFrom == built.ID) || stage.Status != "succeeded" {
			t.Errorf("stage %s: status %s, kept from %q", name, stage.Status, stage.KeptFrom)
		}
	}
	if len(positions) != 5 {
		t.Errorf("stage positions = %v, want five different ones", positions)
	}
	entry, err := f.packages.ResolveIn(context.Background(), "production", "acme/tool", "1.4.12.7")
	if err != nil {
		t.Fatal(err)
	}
	ordinary := f.published(built.ID)[0]
	if origin := entry.PromotedFrom[0]; entry.Profile != "production" || entry.RunID != run.ID || origin.RunID != built.ID || origin.Tag != "v1.4.12.7" ||
		origin.Entry != packagestore.EntryName(ordinary.Commit, ordinary.Digest, ordinary.Profile) {
		t.Errorf("released entry = %+v", entry.Manifest)
	}
	// The ordinary version still names the ordinary package, and is still what
	// the next build of the commit reuses.
	if entry, err := f.packages.Resolve(context.Background(), "acme/tool", "1.4.12.7"); err != nil || entry.Profile != "preprod" {
		t.Errorf("ordinary version = %+v, %v", entry.Manifest, err)
	}
	if next := f.trigger(t); next.ReusedRun != built.ID {
		t.Errorf("the next build = %+v, want a reuse of %s", next, built.ID)
	}
}

func TestPromotingAgain(t *testing.T) {
	f := newPromoteFixture(t, releasePipeline)
	built := f.trigger(t)
	first := f.mustPromote(t, built.ID)
	again := f.mustPromote(t, built.ID)
	if again.ReusedRun != first.ID || len(f.docker.runs) != 0 {
		t.Fatalf("the same promotion ran %v: %+v", f.docker.runs, again)
	}
	f.config.resolved.Fingerprint, f.docker.signature = "sha256:renewed", " 2"
	renewed := f.mustPromote(t, built.ID)
	if renewed.ReusedRun != "" || slices.Contains(f.docker.runs, "compile") {
		t.Fatalf("a renewed certificate ran %v: %+v", f.docker.runs, renewed)
	}
	if got := f.released(t, "packed.bin"); got != "pack(compile[Acme production 2])[Acme production 2]" {
		t.Errorf("the version names %q, want what the renewed certificate signed", got)
	}
}

func TestPromotionOfAReuseIsOfTheBuildItReused(t *testing.T) {
	f := newPromoteFixture(t, releasePipeline)
	built := f.trigger(t)
	reuse := f.trigger(t)
	if reuse.ReusedRun != built.ID {
		t.Fatalf("second build = %+v", reuse)
	}
	if run := f.mustPromote(t, reuse.ID); run.PromotedRun != built.ID {
		t.Errorf("promoted %s, want %s", run.PromotedRun, built.ID)
	}
}

func TestPromotionWithoutSigningRunsNothing(t *testing.T) {
	f := newPromoteFixture(t, unsignedPipeline)
	built := f.trigger(t)
	f.docker.readinessErr = errors.New("no engine")
	run := f.mustPromote(t, built.ID)
	if run.Status != "succeeded" || len(f.docker.runs) != 0 {
		t.Fatalf("run = %+v ran %v", run, f.docker.runs)
	}
	before, after := f.published(built.ID)[0], f.published(run.ID)[0]
	if after.Digest != before.Digest || before.Profile != packagestore.ProfileNone || after.Profile != "production" || after.Selector != "1.4.12.7" {
		t.Errorf("published %+v, then %+v", before, after)
	}
}

// publishLib publishes a library; promoted from an entry when that is given.
func (f *promoteFixture) publishLib(t *testing.T, content string, from *packagestore.Entry) packagestore.Entry {
	t.Helper()
	source := t.TempDir()
	if err := os.WriteFile(filepath.Join(source, "lib"), []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	publication := packagestore.Publication{
		Package: "acme/lib", Repository: "https://example.com/acme/lib", Commit: strings.Repeat("b", 40), RunID: "lib", Source: source,
	}
	if from != nil {
		publication.Profile, publication.LabelSet, publication.Origin = "production", "production", &packagestore.Origin{Entry: from.Name}
	}
	entry, err := f.packages.Publish(context.Background(), publication)
	if err != nil {
		t.Fatal(err)
	}
	return entry
}

func TestPromotionReplacesDependencies(t *testing.T) {
	for name, test := range map[string]struct {
		released string
		runs     []string
		want     string
	}{
		// The installer stage signs nothing and depends on no signing stage, and
		// still must not ship the library's preprod signature.
		"signed library":   {"lib[production]", []string{"pack", "sign"}, "pack(compile+lib[production])[Acme production]"},
		"unsigned library": {"lib", []string{"sign"}, "pack(compile+lib)[Acme production]"},
	} {
		t.Run(name, func(t *testing.T) {
			ctx := context.Background()
			f := newPromoteFixture(t, packPipeline)
			library := f.publishLib(t, "lib", nil)
			if err := f.packages.SetLabel(ctx, "acme/lib", "1.0", library.Name); err != nil {
				t.Fatal(err)
			}
			built := f.trigger(t)
			if _, err := f.promote(ctx, built.ID); !errors.Is(err, ErrPromotionRefused) || !strings.Contains(err.Error(), "promote these first: acme/lib (1.0") {
				t.Fatalf("with an unreleased library: %v", err)
			}
			// The label moves on; the release still takes what was tested.
			if err := f.packages.SetLabel(ctx, "acme/lib", "1.0", f.publishLib(t, "newer", nil).Name); err != nil {
				t.Fatal(err)
			}
			released := f.publishLib(t, test.released, &library)
			run := f.mustPromote(t, built.ID)
			if !slices.Equal(f.docker.runs, test.runs) {
				t.Errorf("ran %v, want %v", f.docker.runs, test.runs)
			}
			if got := f.released(t, "packed.bin"); got != test.want {
				t.Errorf("released %q, want %q", got, test.want)
			}
			records, err := f.store.RunPackages(ctx, run.ID)
			if err != nil || records[0].Role != PackageConsumed || records[0].Digest != released.Digest || records[0].Profile != "production" {
				t.Errorf("recorded packages = %+v, %v", records, err)
			}
		})
	}
}

func TestRefusedPromotionsRunNothing(t *testing.T) {
	for want, change := range map[string]func(t *testing.T, f *promoteFixture, built *Run){
		"does not define promotion \"release\"": func(_ *testing.T, f *promoteFixture, _ *Run) { f.config.promotions = nil },
		"must be on a branch matching main":     func(_ *testing.T, f *promoteFixture, _ *Run) { f.git.branches = []string{"feature"} },
		"no record of run missing":              func(_ *testing.T, _ *promoteFixture, built *Run) { built.ID = "missing" },
		"is itself a promotion":                 func(t *testing.T, f *promoteFixture, built *Run) { *built = f.mustPromote(t, built.ID) },
		"did not succeed": func(_ *testing.T, f *promoteFixture, built *Run) {
			built.Status = "failed"
			f.store.runs[built.ID] = *built
		},
		"outputs of stage build of run": func(t *testing.T, f *promoteFixture, built *Run) {
			output := filepath.Join(f.service.Workspace, "artifacts", built.ID, "stages", "build", "app.bin")
			if err := os.WriteFile(output, []byte("changed"), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		"already been released from another commit": func(t *testing.T, f *promoteFixture, built *Run) {
			f.mustPromote(t, built.ID)
			f.commit = strings.Repeat("c", 40)
			*built = f.trigger(t)
		},
	} {
		t.Run(want, func(t *testing.T) {
			f := newPromoteFixture(t, releasePipeline)
			built := f.trigger(t)
			change(t, f, &built)
			f.docker.runs = nil
			recorded := len(f.store.runs)
			_, checkErr := f.service.CheckPromotion(context.Background(), built.ID, "release")
			_, runErr := f.service.TriggerRequest(context.Background(), TriggerRequest{
				RepositoryURL: f.repo.URL, Commit: f.commit, Promotion: "release", PromotedRun: built.ID,
			})
			for _, err := range []error{checkErr, runErr} {
				if !errors.Is(err, ErrPromotionRefused) || !strings.Contains(err.Error(), want) {
					t.Errorf("error = %v, want %q", err, want)
				}
			}
			if len(f.docker.runs) != 0 || len(f.store.runs) != recorded {
				t.Errorf("ran %v and recorded %d runs", f.docker.runs, len(f.store.runs)-recorded)
			}
		})
	}
}

func TestFailedPromotionCanBeTriedAgain(t *testing.T) {
	for _, step := range []string{"pack", "sign"} {
		t.Run(step, func(t *testing.T) {
			f := newPromoteFixture(t, releasePipeline)
			built := f.trigger(t)
			f.docker.fail = step
			if run, err := f.promote(context.Background(), built.ID); err == nil || run.Status != "failed" {
				t.Fatalf("run = %+v, %v", run, err)
			}
			if _, err := f.packages.ResolveIn(context.Background(), "production", "acme/tool", "1.4.12.7"); !errors.Is(err, packagestore.ErrNotFound) {
				t.Errorf("a failed promotion released the version: %v", err)
			}
			f.docker.fail = ""
			if run := f.mustPromote(t, built.ID); run.Status != "succeeded" || run.ReusedRun != "" {
				t.Errorf("second try = %+v", run)
			}
		})
	}
}

func TestInterruptedPromotionKeepsItsStages(t *testing.T) {
	f := newPromoteFixture(t, releasePipeline)
	built := f.trigger(t)
	ctx, cancel := context.WithCancel(context.Background())
	f.docker.fail = "pack"
	request, err := f.service.CheckPromotion(ctx, built.ID, "release")
	if err != nil {
		t.Fatal(err)
	}
	f.service.Docker = cancellingDocker{f.docker, cancel}
	if run, err := f.service.TriggerRequest(ctx, request); err == nil || run.Status != StatusInterrupted {
		t.Fatalf("run = %+v, %v", run, err)
	}
	f.service.Docker, f.docker.fail = f.docker, ""
	f.mustPromote(t, built.ID)
	if want := []string{"pack", "sign"}; !slices.Equal(f.docker.runs, want) {
		t.Errorf("ran %v, want %v", f.docker.runs, want)
	}
}

// cancellingDocker stops the server while a build step runs.
type cancellingDocker struct {
	*packDocker
	cancel context.CancelFunc
}

func (d cancellingDocker) Exec(ctx context.Context, id, script string, live io.Writer) (string, error) {
	d.cancel()
	return d.packDocker.Exec(ctx, id, script, live)
}

func TestStagesThatRunAgain(t *testing.T) {
	again, changed := map[string]bool{"signed": true, "plain": false}, map[string]bool{"lib": true, "same": false}
	for source, want := range map[string]bool{"signed": true, "plain": false, "dependency.lib": true, "dependency.same": false} {
		if got := runsAgain(pipeline.Stage{Inbox: map[string]string{"in": source}}, again, changed); got != want {
			t.Errorf("a stage that takes %s runs again = %v", source, got)
		}
	}
}

// A server that crashes leaves a promotion's stage recorded. The job comes back
// to a new run that keeps the finished stages, and never picks the stage up.
func TestCrashedPromotionStartsANewRun(t *testing.T) {
	f := newPromoteFixture(t, releasePipeline)
	built := f.trigger(t)
	f.docker.fail = "pack"
	first, err := f.promote(context.Background(), built.ID)
	if err == nil {
		t.Fatal("the promotion succeeded")
	}
	first.Status, first.Failure = "running", nil
	f.store.runs[first.ID] = first
	stage := f.store.history[first.ID]["installer"]
	stage.Status = "running"
	f.store.history[first.ID]["installer"] = stage
	f.store.detached = []DetachedStage{{RunID: first.ID, Stage: "installer", EventID: job, Handle: "handle"}}

	f.docker.fail, f.docker.runs = "", nil
	second, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, Promotion: "release", PromotedRun: built.ID, EventID: job, Returns: true,
	})
	if err != nil || second.ID == first.ID {
		t.Fatalf("second run = %+v, %v", second, err)
	}
	if got := f.store.runs[first.ID].Status; got != StatusInterrupted || len(f.store.detached) != 0 {
		t.Errorf("the crashed run is %s with records %v", got, f.store.detached)
	}
	if want := []string{"pack", "sign"}; !slices.Equal(f.docker.runs, want) {
		t.Errorf("ran %v, want %v", f.docker.runs, want)
	}
}

// A build that pinned a released library already has what a release takes.
func TestPromotionKeepsAReleasedDependency(t *testing.T) {
	library := func(f *promoteFixture) packagestore.Entry {
		ordinary := f.publishLib(t, "lib", nil)
		return f.publishLib(t, "lib[production]", &ordinary)
	}
	// The digest covers only the contents, so another store gives the same one.
	digest := library(newPromoteFixture(t, packPipeline)).Digest
	f := newPromoteFixture(t, strings.Replace(packPipeline, `"1.0"`, `"`+digest+`"`, 1))
	library(f)
	f.mustPromote(t, f.trigger(t).ID)
	if want := []string{"sign"}; !slices.Equal(f.docker.runs, want) {
		t.Errorf("ran %v, want %v", f.docker.runs, want)
	}
	if got, want := f.released(t, "packed.bin"), "pack(compile+lib[production])[Acme production]"; got != want {
		t.Errorf("released %q, want %q", got, want)
	}
}
