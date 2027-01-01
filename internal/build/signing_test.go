package build

import (
	"context"
	"crypto/sha256"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/artifact"
	"app/internal/credentials"
	"app/internal/imagename"
	"app/internal/packagestore"
	"app/internal/signing"
)

const signingPipeline = `stages:
  build:
    container: {dockerfile: build/Dockerfile}
    steps: [build]
    outbox: [app.bin]
  signed:
    sign: {certificate: release, from: build, files: ["*.bin"]}
packages:
  acme/tool:
    files:
      - from: signed/app.bin
`

// signDocker is an engine that can place files, whose signer appends to every
// file on its list.
type signDocker struct {
	*fakeDocker
	directory string
	env       map[string]string
	command   string
	err       error
	// extra runs in the signer's directory after signing.
	extra func(directory string)
}

func (d *signDocker) WithWorkspace(directory string) (Docker, error) {
	d.directory = directory
	return signerContainer{d}, nil
}

type signerContainer struct{ *signDocker }

func (d signerContainer) ExecEnv(_ context.Context, id, command string, env map[string]string, live io.Writer) (string, error) {
	d.command, d.env = command, env
	container := d.containers[id]
	list, err := os.ReadFile(filepath.Join(container.inbox, "files.txt"))
	if err != nil {
		return "", err
	}
	for _, file := range strings.Fields(string(list)) {
		target, err := os.OpenFile(filepath.Join(container.source, file), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			return "", err
		}
		_, err = target.WriteString(" signed")
		if err := errors.Join(err, target.Close()); err != nil {
			return "", err
		}
	}
	if d.extra != nil {
		d.extra(container.source)
	}
	return shownLive(live)("token "+env["SIGN_TOKEN"]+" for "+env[signing.EnvCertificate], d.err)
}

type fakeSigning struct {
	resolved signing.Resolved
	err      error
	ids      []string
	// promotions are what the control repo defines, and profile the one last
	// asked for.
	promotions map[string]signing.Promotion
	profile    string
}

func (f *fakeSigning) Promotions() (map[string]signing.Promotion, error) { return f.promotions, nil }

func (f *fakeSigning) ResolveSigning(_ context.Context, _ string, ids []string, profile, _ string) (map[string]signing.Resolved, error) {
	f.ids, f.profile = ids, profile
	resolved := f.resolved
	if profile != "" {
		resolved.Profile, resolved.Certificate = profile, "Acme "+profile
	}
	return map[string]signing.Resolved{"release": resolved}, f.err
}

func (*fakeSigning) SignerImageLocation(context.Context) (imagename.Location, error) {
	return imagename.Location{Prefix: "images", Layout: imagename.Nested, RepositoryPath: "signers"}, nil
}

func (*fakeSigning) SignerEnv(credentials.Consumer, []string) (map[string]string, error) {
	return map[string]string{"SIGN_TOKEN": credentialSecret}, nil
}

func signingService(t *testing.T) (*Service, *signDocker, *fakeSigning, *memoryStore) {
	t.Helper()
	workspace := t.TempDir()
	repo := Repository{ID: "git:1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
	store := &memoryStore{repo: repo}
	docker := &signDocker{fakeDocker: &fakeDocker{}}
	config := &fakeSigning{resolved: signing.Resolved{
		ID: "release", Profile: "preprod", Certificate: "Acme Preprod", Credentials: []string{"signing/token"},
		SignerName: "linux", Hash: strings.Repeat("a", 64),
		Signer: signing.Signer{Platform: "linux/amd64", Directory: "/files", Command: "sign"},
	}}
	return &Service{
		Images: fakeImages{}, Workspace: workspace, Store: store, Docker: docker,
		Git:       &fakeGit{repo: repo, spec: signingPipeline},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: t.TempDir()},
		Signing:   config, SignerCredentials: config,
	}, docker, config, store
}

func signRun(service *Service, commit string) (Run, error) {
	return service.Trigger(context.Background(), "https://github.com/acme/tool.git", strings.Repeat(commit, 40), "manual")
}

func TestSigningStagePublishesWhatTheSignerMade(t *testing.T) {
	service, docker, _, store := signingService(t)
	if _, err := signRun(service, "a"); err != nil {
		t.Fatal(err)
	}
	entry, err := service.Packages.Resolve(context.Background(), "acme/tool", "commit:"+strings.Repeat("a", 40))
	if err != nil {
		t.Fatal(err)
	}
	content, err := os.ReadFile(filepath.Join(entry.Dir, "app.bin"))
	if err != nil || !strings.HasSuffix(string(content), " signed") {
		t.Fatalf("published file = %q, %v", content, err)
	}
	if entry.Profile != "preprod" {
		t.Errorf("recorded profile = %q", entry.Profile)
	}
	original, err := os.ReadFile(filepath.Join(service.Workspace, "artifacts", entry.RunID, "stages", "build", "app.bin"))
	if err != nil || strings.HasSuffix(string(original), " signed") {
		t.Errorf("the unsigned output = %q, %v; it must stay as it was", original, err)
	}
	if docker.directory != "/files" || docker.command != "sign" || docker.env[signing.EnvFiles] != "/inbox/files.txt" ||
		docker.env[signing.EnvCertificate] != "Acme Preprod" || docker.env[signing.EnvProfile] != "preprod" {
		t.Errorf("signer ran %q in %q with %v", docker.command, docker.directory, docker.env)
	}
	log := store.stages["signed"].Logs["stage_run"]
	if strings.Contains(log, credentialSecret) || !strings.Contains(log, "token *** for Acme Preprod") {
		t.Errorf("log = %q; only the credential must be hidden", log)
	}
	if len(docker.containers) != 0 && docker.events[len(docker.events)-1] != "container-remove" {
		t.Errorf("events = %v, want the signer's container removed", docker.events)
	}
}

func TestFailedSignerIsTriedAgain(t *testing.T) {
	service, docker, _, _ := signingService(t)
	docker.err = errors.New("signing service is down")
	run, err := signRun(service, "a")
	if err == nil || run.Failure == nil || run.Failure.Kind != FailureInfrastructure || run.Failure.Stage != "signed" {
		t.Fatalf("run = %+v, %v", run, err)
	}
	docker.err = nil
	if run, err := signRun(service, "a"); err != nil || run.ReusedRun != "" {
		t.Fatalf("the next trigger = %+v, %v; it must sign again", run, err)
	}
}

func TestPatternThatMatchesNothingIsThePipelinesFault(t *testing.T) {
	service, docker, _, _ := signingService(t)
	service.Git.(*fakeGit).spec = strings.Replace(signingPipeline, `"*.bin"`, `"*.exe"`, 1)
	run, err := signRun(service, "a")
	if err == nil || run.Failure == nil || run.Failure.Kind != FailureBuild || !strings.Contains(err.Error(), `"*.exe" matched none`) {
		t.Fatalf("run = %+v, %v", run, err)
	}
	if docker.command != "" {
		t.Error("the signer ran although there was nothing to sign")
	}
}

func TestUnresolvedSigningHoldsTheBuild(t *testing.T) {
	service, docker, config, store := signingService(t)
	config.err = errors.New(`no signing certificate "release"`)
	if _, err := signRun(service, "a"); !errors.Is(err, ErrInfrastructureUnavailable) || !strings.Contains(err.Error(), "release") {
		t.Fatalf("error = %v", err)
	}
	if len(store.runs) != 0 || len(docker.events) != 0 {
		t.Errorf("runs = %v, engine events = %v; nothing may start", store.runs, docker.events)
	}
	config.err = nil
	// A backend that cannot place files.
	service.Docker = docker.fakeDocker
	if _, err := signRun(service, "a"); !errors.Is(err, ErrInfrastructureUnavailable) || !strings.Contains(err.Error(), "cannot run signing stages") {
		t.Fatalf("error on another backend = %v", err)
	}
	if len(docker.runs) != 0 {
		t.Errorf("stages %v ran before the build was held", docker.runs)
	}
}

func TestCertificateAndSignerAreBuildInputs(t *testing.T) {
	_, _, config, _ := signingService(t)
	print := func(change func(*signing.Resolved)) string {
		resolved := config.resolved
		change(&resolved)
		var run Run
		if err := identify(Repository{ID: "r"}, &run, preparedRun{signing: map[string]signing.Resolved{"release": resolved}}); err != nil {
			t.Fatal(err)
		}
		return run.EffectiveIdentity
	}
	base := print(func(*signing.Resolved) {})
	for name, change := range map[string]func(*signing.Resolved){
		"certificate": func(r *signing.Resolved) { r.Certificate = "Other" },
		"renewal":     func(r *signing.Resolved) { r.Fingerprint = "sha256:1" },
		"signer":      func(r *signing.Resolved) { r.Hash = strings.Repeat("b", 64) },
		"command":     func(r *signing.Resolved) { r.Signer.Command = "other" },
	} {
		if print(change) == base {
			t.Errorf("a changed %s keeps the build's identity", name)
		}
	}
	if print(func(r *signing.Resolved) { r.Credentials = []string{"signing/renamed"} }) != base {
		t.Error("the name of a credential is not a build input")
	}
}

func TestOnlyAllowedChangesAreAccepted(t *testing.T) {
	for name, test := range map[string]struct {
		change func(directory string)
		want   string
	}{
		"detached signature": {func(d string) { put(t, d, "sub/a.exe.asc", "sig") }, ""},
		"unlisted file":      {func(d string) { put(t, d, "notes.txt", "x") }, "changed notes.txt"},
		"left a file":        {func(d string) { put(t, d, "sign.log", "x") }, "added sign.log"},
		"removed a file":     {func(d string) { _ = os.Remove(filepath.Join(d, "notes.txt")) }, "removed notes.txt"},
	} {
		t.Run(name, func(t *testing.T) {
			original, signed, destination := t.TempDir(), t.TempDir(), filepath.Join(t.TempDir(), "out")
			for _, directory := range []string{original, signed} {
				put(t, directory, "sub/a.exe", "program")
				put(t, directory, "notes.txt", "notes")
			}
			before, err := fileDigests(original)
			if err != nil {
				t.Fatal(err)
			}
			put(t, signed, "sub/a.exe", "signed program")
			test.change(signed)
			added, unchanged, err := collectSigned(original, signed, destination, before, []string{"sub/a.exe"}, []string{"*.asc"})
			if test.want != "" {
				if err == nil || !strings.Contains(err.Error(), test.want) {
					t.Fatalf("error = %v, want %q", err, test.want)
				}
				return
			}
			if err != nil || len(added) != 1 || len(unchanged) != 0 {
				t.Fatalf("added %v, unchanged %v, %v", added, unchanged, err)
			}
			for file, want := range map[string]string{"sub/a.exe": "signed program", "sub/a.exe.asc": "sig", "notes.txt": "notes"} {
				if got, err := os.ReadFile(filepath.Join(destination, file)); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v", file, got, err)
				}
			}
		})
	}
}

func TestSelectFilesRefusesNamesThatReadAsOptions(t *testing.T) {
	files := map[string][sha256.Size]byte{"-key.exe": {}, "sub/a.exe": {}}
	if _, err := selectFiles(files, []string{"*.exe"}, "build"); err == nil || !strings.Contains(err.Error(), "hyphen") {
		t.Errorf("error = %v", err)
	}
	if got, err := selectFiles(files, []string{"sub/*.exe"}, "build"); err != nil || len(got) != 1 || got[0] != "sub/a.exe" {
		t.Errorf("selected %v, %v", got, err)
	}
}

func put(t *testing.T, root, name, content string) {
	t.Helper()
	target := filepath.Join(root, filepath.FromSlash(name))
	if err := os.MkdirAll(filepath.Dir(target), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(target, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}
