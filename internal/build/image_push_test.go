package build

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/imagename"
	"app/internal/pipeline"
)

type publishingImages struct {
	fakeImages
	push    imagename.Push
	enabled bool
	err     error
}

func (p publishingImages) ImagePush(context.Context) (imagename.Push, bool, error) {
	return p.push, p.enabled, p.err
}

type fakeLogins struct {
	user, password string
	err            error
	asked          []string
}

func (f *fakeLogins) RegistryLogin(_ context.Context, store, credential string) (string, string, error) {
	f.asked = append(f.asked, store+"/"+credential)
	return f.user, f.password, f.err
}

func pushFixture(t *testing.T) (Repository, string, pipeline.Stage, string) {
	t.Helper()
	dockerfile := filepath.Join(t.TempDir(), "Dockerfile.linux")
	if err := os.WriteFile(dockerfile, []byte("FROM scratch\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	commit := strings.Repeat("a", 40)
	repo := Repository{URL: "ssh://git@example.test/acme/tool", DefaultBranch: "main", Branches: []Branch{{Name: "main", Head: commit}}}
	return repo, dockerfile, pipeline.Stage{Dockerfile: "Dockerfile.linux", Platform: "linux/amd64"}, commit
}

func ensureWith(t *testing.T, service Service, docker *fakeDocker, commit string) (string, error) {
	t.Helper()
	repo, dockerfile, stage, defaultCommit := pushFixture(t)
	if commit == "" {
		commit = defaultCommit
	}
	repo.Branches[0].Head = defaultCommit
	_, detail, err := service.ensureImage(context.Background(), docker, repo, commit, stage, ".", dockerfile, &StageRun{Phases: newStagePhases("pending")})
	return detail, err
}

func TestNothingIsPushedUnlessTheControlRepoAsks(t *testing.T) {
	for name, images := range map[string]ImageNamer{
		"a namer that cannot push": fakeImages{},
		"push not configured":      publishingImages{},
	} {
		docker := &fakeDocker{}
		if _, err := ensureWith(t, Service{Images: images}, docker, ""); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if len(docker.pushed) != 0 {
			t.Errorf("%s: pushed %v; there is no default destination", name, docker.pushed)
		}
	}
}

func TestConfiguredPushSendsTheImageAndTheMovingTag(t *testing.T) {
	logins := &fakeLogins{user: "robot", password: "pw-12345"}
	service := Service{
		Images:   publishingImages{push: imagename.Push{Registry: "registry.example.com", Store: "internal", Credential: "registry-push"}, enabled: true},
		Registry: logins,
	}
	// A reused image is still pushed, so a registry that lacks it gets it.
	docker := &fakeDocker{existingImage: true, pushOutput: "pushed with pw-12345 echoed"}
	detail, err := ensureWith(t, service, docker, "")
	if err != nil {
		t.Fatal(err)
	}
	if len(docker.pushed) != 2 || !strings.HasSuffix(docker.pushed[1], ":latest-linux-amd64") {
		t.Fatalf("pushed %v, want the image then its latest tag", docker.pushed)
	}
	for _, login := range docker.logins {
		if login == nil || login.Server != "registry.example.com" || login.Username != "robot" || login.Password != "pw-12345" {
			t.Errorf("login = %+v", login)
		}
	}
	if !strings.Contains(detail, "Pushed") || strings.Contains(detail, "pw-12345") {
		t.Errorf("detail = %q", detail)
	}
	if len(logins.asked) != 1 || logins.asked[0] != "internal/registry-push" {
		t.Errorf("credential resolved %v, want once", logins.asked)
	}
}

func TestPushWithoutACredentialUsesNoLogin(t *testing.T) {
	service := Service{Images: publishingImages{push: imagename.Push{Registry: "localhost:5000"}, enabled: true}}
	docker := &fakeDocker{}
	if _, err := ensureWith(t, service, docker, strings.Repeat("b", 40)); err != nil {
		t.Fatal(err)
	}
	if len(docker.pushed) != 1 || docker.logins[0] != nil {
		t.Fatalf("pushed %v with logins %v; a branch build pushes only its image, without a login", docker.pushed, docker.logins)
	}
}

func TestPushFailuresAreErrorsAndNeverLeakThePassword(t *testing.T) {
	enabled := publishingImages{push: imagename.Push{Registry: "r.example.com", Store: "internal", Credential: "c"}, enabled: true}
	_, err := ensureWith(t, Service{Images: enabled, Registry: &fakeLogins{user: "u", password: "pw-12345"}},
		&fakeDocker{pushErr: errors.New("denied for pw-12345")}, "")
	if err == nil || strings.Contains(err.Error(), "pw-12345") || !strings.Contains(err.Error(), "push container image") {
		t.Errorf("push failure = %v", err)
	}
	if _, err := ensureWith(t, Service{Images: enabled}, &fakeDocker{}, ""); err == nil || !strings.Contains(err.Error(), "cannot resolve credentials") {
		t.Errorf("missing resolver = %v", err)
	}
	if _, err := ensureWith(t, Service{Images: enabled, Registry: &fakeLogins{err: errors.New("not set")}}, &fakeDocker{}, ""); err == nil ||
		!strings.Contains(err.Error(), "log in to r.example.com") {
		t.Errorf("failed login lookup = %v", err)
	}
	docker := &fakeDocker{}
	broken := publishingImages{err: errors.New("registry.yaml unreadable")}
	if _, err := ensureWith(t, Service{Images: broken}, docker, ""); err == nil || len(docker.pushed) != 0 {
		t.Errorf("unreadable push settings = %v, pushed %v; must fail, not skip", err, docker.pushed)
	}
}
