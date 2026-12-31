package build

import (
	"context"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"testing"

	"app/internal/artifact"
	"app/internal/credentials"
	"app/internal/packagestore"
	"app/internal/pipeline"
)

const credentialSecret = "s3cr3t-token-value"

// ExecEnv makes fakeDocker a backend that can inject credentials. The step
// output echoes the value so the test can see whether it is masked.
func (d *fakeDocker) ExecEnv(_ context.Context, container, script string, env map[string]string, live io.Writer) (string, error) {
	d.envSeen = append(d.envSeen, env)
	command := stageCommands(script)
	return shownLive(live)(d.result("using "+env["PUBLISH_TOKEN"], d.exec(container, command)))
}

type fakeCredentials struct {
	allowed bool
	seen    []credentials.Consumer
}

func (f *fakeCredentials) StageEnv(consumer credentials.Consumer, names []string) (map[string]string, error) {
	f.seen = append(f.seen, consumer)
	if !f.allowed {
		return nil, fmt.Errorf("credential %q may not be used by repo %q", names[0], consumer.Repo)
	}
	return map[string]string{"PUBLISH_TOKEN": credentialSecret}, nil
}

// withoutEnv hides ExecEnv, like a backend that cannot inject credentials.
type withoutEnv struct{ Docker }

const credentialPipeline = `stages:
  publish:
    container: {dockerfile: build/Dockerfile}
    credentials: [team/publish-token]
    steps: [publish]
`

func runCredentialStage(t *testing.T, docker Docker, resolver StageCredentials) (*memoryStore, error) {
	t.Helper()
	workspace := t.TempDir()
	repo := Repository{ID: "git:1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}
	store := &memoryStore{repo: repo}
	service := Service{
		Images: fakeImages{}, Workspace: workspace, Store: store, Docker: docker,
		Git:         &fakeGit{repo: repo, spec: credentialPipeline},
		Artifacts:   artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:    packagestore.Local{Root: t.TempDir()},
		Credentials: resolver,
	}
	_, err := service.Trigger(context.Background(), repo.URL, strings.Repeat("a", 40), "manual")
	return store, err
}

func TestStageReceivesRequestedCredentialsAndOutputIsMasked(t *testing.T) {
	docker := &fakeDocker{}
	resolver := &fakeCredentials{allowed: true}
	store, err := runCredentialStage(t, docker, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if len(docker.envSeen) != 1 || docker.envSeen[0]["PUBLISH_TOKEN"] != credentialSecret {
		t.Fatalf("environment given to the stage = %v", docker.envSeen)
	}
	if len(resolver.seen) != 1 || resolver.seen[0].Repo != "https://github.com/acme/tool.git" || resolver.seen[0].RepoName != "acme/tool" || resolver.seen[0].Stage != "publish" {
		t.Fatalf("consumer = %+v", resolver.seen)
	}
	stage := store.stages["publish"]
	for phase, log := range stage.Logs {
		if strings.Contains(log, credentialSecret) {
			t.Fatalf("phase %s log holds the credential: %q", phase, log)
		}
	}
	if got := stage.Logs["stage_run"]; !strings.Contains(got, "using ***") {
		t.Fatalf("stage log = %q, want the value masked", got)
	}
}

func TestStageThatRequestsNothingNeverAsksForCredentials(t *testing.T) {
	resolver := &fakeCredentials{allowed: true}
	service := Service{Credentials: resolver}
	env, err := service.resolveStageCredentials(Repository{}, Run{}, "s", pipeline.Stage{})
	if err != nil || env != nil || len(resolver.seen) != 0 {
		t.Fatalf("env = %v, err = %v, resolver asked %d times", env, err, len(resolver.seen))
	}
}

func TestDeniedCredentialFailsTheStageBeforeAnythingRuns(t *testing.T) {
	docker := &fakeDocker{}
	store, err := runCredentialStage(t, docker, &fakeCredentials{allowed: false})
	if err == nil || !strings.Contains(err.Error(), "may not be used") {
		t.Fatalf("Trigger = %v, want the denial", err)
	}
	if got := store.stages["publish"].Phases[0]; got.Name != "container_setup" || got.Status != "failed" {
		t.Fatalf("first phase = %+v", got)
	}
	for _, event := range docker.events {
		if event == "image-build" || event == "container-start" || event == "stage-run" {
			t.Fatalf("%s ran although the credential was denied (events %v)", event, docker.events)
		}
	}
}

func TestStageRequestingCredentialsFailsWithoutAResolver(t *testing.T) {
	docker := &fakeDocker{}
	_, err := runCredentialStage(t, docker, nil)
	if err == nil || !strings.Contains(err.Error(), "none are configured") {
		t.Fatalf("Trigger = %v", err)
	}
	if len(docker.runs) != 0 {
		t.Fatalf("stage ran without its credentials: %v", docker.runs)
	}
}

func TestBackendThatCannotInjectFailsInsteadOfRunningWithoutCredentials(t *testing.T) {
	docker := &fakeDocker{}
	_, err := runCredentialStage(t, withoutEnv{docker}, &fakeCredentials{allowed: true})
	if err == nil || !strings.Contains(err.Error(), "cannot give a stage its credentials") {
		t.Fatalf("Trigger = %v", err)
	}
	if len(docker.runs) != 0 {
		t.Fatalf("steps ran without credentials: %v", docker.runs)
	}
}

func TestMaskValuesHidesLongestFirstAndKeepsErrorChains(t *testing.T) {
	env := map[string]string{"A": "abc", "B": "abcdef", "C": ""}
	if got := maskValues("x abcdef y abc", env); got != "x *** y ***" {
		t.Fatalf("masked = %q", got)
	}
	if got := maskValues("nothing here", nil); got != "nothing here" {
		t.Fatalf("masked = %q", got)
	}
	cause := fmt.Errorf("boom")
	wrapped := maskedError{message: "failed with abc", err: cause}
	if wrapped.Unwrap() != cause {
		t.Fatal("masked error dropped its cause")
	}
}
