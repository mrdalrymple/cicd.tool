package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"app/internal/imagename"
	"app/internal/signing"
)

// signCluster is a cluster with a signer: what it signs changes only in the pod.
type signCluster struct {
	*fakeCluster
	directory string
	placeErr  error
}

func (c *signCluster) ForPlatform(string) Docker { return c }

func (c *signCluster) WithWorkspace(directory string) (Docker, error) {
	c.directory = directory
	return signerPod{c}, c.placeErr
}

type signerPod struct{ *signCluster }

func (c signerPod) Launch(ctx context.Context, id, script string, env map[string]string) error {
	container := c.containers[id]
	pod := container.source + ".pod"
	if err := os.CopyFS(pod, os.DirFS(container.source)); err != nil {
		return err
	}
	list, err := os.ReadFile(filepath.Join(container.inbox, "files.txt"))
	if err != nil {
		return err
	}
	for _, file := range strings.Fields(string(list)) {
		if err := os.WriteFile(filepath.Join(pod, file), []byte("signed as "+env[signing.EnvCertificate]), 0o700); err != nil {
			return err
		}
	}
	return c.fakeCluster.Launch(ctx, id, script, env)
}

func (c signerPod) CollectOutbox(_ context.Context, id string, patterns []string) (string, error) {
	if !slices.Equal(patterns, []string{"*"}) {
		return "", errors.New("a signer's files are fetched whole")
	}
	return c.containers[id].source + ".pod", nil
}

type signClusterFixture struct {
	*continueFixture
	signers *signCluster
	config  *fakeSigning
}

func newSignClusterFixture(t *testing.T) *signClusterFixture {
	f := &signClusterFixture{continueFixture: newContinueFixture(t)}
	_, _, f.config, _ = signingService(t)
	f.signers = &signCluster{fakeCluster: f.cluster}
	f.git.spec = signingPipeline
	f.service.Docker, f.service.Signing, f.service.SignerCredentials = f.signers, f.config, f.config
	return f
}

func (f *signClusterFixture) again(t *testing.T) Run {
	t.Helper()
	run, err := f.service.TriggerRequest(context.Background(), f.request())
	if err != nil || run.Status != "succeeded" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if len(f.store.detached) != 0 || len(f.docker.containers) != 0 {
		t.Errorf("left over: records %v, pods %v", f.store.detached, f.docker.containers)
	}
	return run
}

func (f *signClusterFixture) wantPublished(t *testing.T, content string) {
	t.Helper()
	entry, err := f.packages.Resolve(context.Background(), "acme/tool", "commit:"+f.commit)
	if err != nil {
		t.Fatal(err)
	}
	got, err := os.ReadFile(filepath.Join(entry.Dir, "app.bin"))
	if err != nil || string(got) != content || entry.Profile != "preprod" {
		t.Errorf("published %q with profile %s, %v; want %q", got, entry.Profile, err, content)
	}
}

func TestWhatASignerChangedInAPodIsPublished(t *testing.T) {
	f := newSignClusterFixture(t)
	f.service.Images = publishingImages{push: imagename.Push{Registry: "registry.example"}, enabled: true}
	f.again(t)
	f.wantPublished(t, "signed as Acme Preprod")
	if f.signers.directory != "/files" {
		t.Errorf("files placed at %q", f.signers.directory)
	}
	// The cluster can only pull a signer that was pushed.
	if !slices.ContainsFunc(f.docker.pushed, func(image string) bool { return strings.Contains(image, "signers/linux") }) {
		t.Errorf("pushed %v, want the signer's image too", f.docker.pushed)
	}
}

func TestABuildStageOfASigningPipelineIsContinuedAndThenSigned(t *testing.T) {
	f := newSignClusterFixture(t)
	first := f.leave(t, "build")
	if second := f.again(t); second.ID != first.ID {
		t.Errorf("run %s, want %s continued", second.ID, first.ID)
	}
	f.wantRan(t, "build", "sign")
	f.wantPublished(t, "signed as Acme Preprod")
}

func TestARunIsNotContinuedWithAnotherCertificate(t *testing.T) {
	f := newSignClusterFixture(t)
	first := f.leave(t, "build")
	f.config.resolved.Certificate = "Acme Renamed"
	if second := f.again(t); second.ID == first.ID || f.store.runs[first.ID].Status != StatusInterrupted {
		t.Errorf("second run %s, first %+v; want a new run", second.ID, f.store.runs[first.ID])
	}
	if len(f.cluster.discarded) != 1 {
		t.Errorf("discarded %v, want the first pod", f.cluster.discarded)
	}
	f.wantPublished(t, "signed as Acme Renamed")
}

func TestARunWhoseCertificateIsGoneIsHeldNotFailed(t *testing.T) {
	f := newSignClusterFixture(t)
	first := f.leave(t, "build")
	f.config.err = errors.New("certificate release is not defined")
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); !errors.Is(err, ErrInfrastructureUnavailable) {
		t.Fatalf("err = %v, want the build held", err)
	}
	if len(f.store.runs) != 1 || f.store.runs[first.ID].Status != StatusInterrupted {
		t.Errorf("runs = %+v", f.store.runs)
	}
}

// A signer's pod holds credentials, so a server that stops does not leave it.
func TestAStoppedServerEndsTheSignerAndSignsAgain(t *testing.T) {
	f := newSignClusterFixture(t)
	first, err := f.stopDuring(t, "sign", f.request(), nil)
	if err == nil || errors.Is(err, ErrLeftRunning) || f.store.runs[first.ID].Status != StatusInterrupted {
		t.Fatalf("run = %+v, %v; want it interrupted", f.store.runs[first.ID], err)
	}
	if len(f.docker.containers) != 0 || len(f.store.detached) != 0 {
		t.Fatalf("pods %v records %v, want the signer gone", f.docker.containers, f.store.detached)
	}
	f.again(t)
	f.wantRan(t, "build", "sign", "sign") // the build stage is kept
	f.wantPublished(t, "signed as Acme Preprod")
}

func TestASignerLeftByACrashIsRemovedAndRunsAgain(t *testing.T) {
	f := newSignClusterFixture(t)
	var run Run
	var stage StageRun
	var record DetachedStage
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.cluster.running, f.cluster.onFollow = "sign", func() {
		record = f.store.detached[0]
		run, stage = f.store.runs[record.RunID], f.store.history[record.RunID]["signed"]
		cancel()
	}
	if _, err := f.service.TriggerRequest(ctx, f.request()); err == nil {
		t.Fatal("want it stopped")
	}
	f.cluster.running, f.cluster.onFollow = "", nil
	// A crash records nothing more than what was there while the signer ran.
	f.store.runs[run.ID], f.store.history[run.ID]["signed"], f.store.detached = run, stage, []DetachedStage{record}
	if second := f.again(t); second.ID == run.ID {
		t.Error("the signing stage was continued")
	}
	if len(f.cluster.discarded) != 1 {
		t.Errorf("discarded %v, want the signer's pod", f.cluster.discarded)
	}
	f.wantRan(t, "build", "sign", "sign")
	f.wantPublished(t, "signed as Acme Preprod")
}

func TestASignerTheBackendCannotRunHoldsTheBuild(t *testing.T) {
	f := newSignClusterFixture(t)
	f.signers.placeErr = errors.New("no Windows signers here")
	if _, err := f.service.TriggerRequest(context.Background(), f.request()); !errors.Is(err, ErrInfrastructureUnavailable) || !strings.Contains(err.Error(), "no Windows signers") {
		t.Fatalf("err = %v, want the build held with the reason", err)
	}
	if len(f.store.runs) != 0 || len(f.docker.runs) != 0 {
		t.Errorf("runs %v, commands %v; want nothing recorded or run", f.store.runs, f.docker.runs)
	}
}
