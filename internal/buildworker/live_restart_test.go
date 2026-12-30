package buildworker_test

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/artifact"
	"app/internal/build"
	"app/internal/buildworker"
	"app/internal/execution"
	"app/internal/imagename"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/product"
	"app/internal/version"
)

// These tests restart a server in the middle of a stage that runs in a real
// pod. The server is this test binary started again (TestLiveServerProcess), so
// that killing it is a real crash. They are skipped unless
// product.EnvTestKubernetesContext names a disposable cluster.

const (
	liveWorkspace = product.EnvPrefix + "TEST_LIVE_WORKSPACE"
	liveImage     = product.EnvPrefix + "TEST_LIVE_IMAGE"
	liveLease     = 4 * time.Second
)

var liveRepository = build.Repository{ID: "git:live", URL: "https://example.com/acme/live", FullName: "acme/live"}

const livePipeline = `stages:
  build:
    container: {dockerfile: Dockerfile}
    steps:
      - echo first >> ran.txt
      - i=1; while [ $i -le 15 ]; do echo "line $i"; i=$((i+1)); sleep 1; done
      - echo last >> ran.txt
    outbox: [ran.txt]
  check:
    container: {dockerfile: Dockerfile}
    inbox: {built: build}
    steps:
      - cat ${{ inbox.built }}/ran.txt
      - cp ${{ inbox.built }}/ran.txt checked.txt
    outbox: [checked.txt]
`

type liveGit struct{}

func (liveGit) Refresh(context.Context, string) (build.Repository, error) { return liveRepository, nil }
func (liveGit) EnsureCommit(context.Context, string, string) error        { return nil }
func (liveGit) Checkout(_ context.Context, _, _, to string) error {
	if err := os.MkdirAll(filepath.Join(to, filepath.Dir(product.PipelineFile)), 0o700); err != nil {
		return err
	}
	return errors.Join(os.WriteFile(filepath.Join(to, product.PipelineFile), []byte(livePipeline), 0o600),
		os.WriteFile(filepath.Join(to, "Dockerfile"), []byte("FROM scratch\n"), 0o600))
}
func (liveGit) BranchesContaining(context.Context, string, string) ([]string, error) { return nil, nil }

func (liveGit) BuildVersion(context.Context, string, string) (version.Build, error) {
	return version.Build{}, errors.New("not versioned")
}

type liveImages struct{}

func (liveImages) ImageLocation(context.Context, string) (imagename.Location, error) {
	return imagename.Location{Prefix: "live", Layout: imagename.Nested, RepositoryPath: "acme/live"}, nil
}

// livePods runs stages in the cluster from a public image instead of a built one.
type livePods struct{ k *execution.Kubernetes }

type livePlatform struct {
	build.ImageBuilder // never called: every image exists
	build.StageRunner
	build.StageContinuer
}

func (p livePods) ForPlatform(platform string) build.Docker {
	runner := p.k.ForPlatform(platform)
	return livePlatform{StageRunner: runner, StageContinuer: runner.(build.StageContinuer)}
}
func (livePlatform) ImageExists(context.Context, string) (bool, error) { return true, nil }
func (p livePlatform) Start(ctx context.Context, _, source, inbox string) (string, error) {
	return p.StageRunner.Start(ctx, os.Getenv(liveImage), source, inbox)
}

type livePodsDocker struct {
	livePods
	build.Docker
}

func (p livePodsDocker) CheckBuildReadiness(ctx context.Context) error {
	return p.ForPlatform("").CheckBuildReadiness(ctx)
}
func (p livePodsDocker) ForPlatform(platform string) build.Docker {
	return p.livePods.ForPlatform(platform)
}

func openLiveStore(t *testing.T, workspace string) *localdata.Store {
	t.Helper()
	store, err := localdata.OpenStore(context.Background(), filepath.Join(workspace, localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	return store
}

// TestLiveServerProcess is the server. It works on the queue until its standard
// input is closed, which is a clean stop, or until it is killed.
func TestLiveServerProcess(t *testing.T) {
	workspace := os.Getenv(liveWorkspace)
	if workspace == "" {
		t.Skip("started by the live restart tests")
	}
	store := openLiveStore(t, workspace)
	defer store.Close()
	namespace := os.Getenv(product.EnvTestKubernetesNamespace)
	if namespace == "" {
		namespace = "default"
	}
	pods := livePods{&execution.Kubernetes{Context: os.Getenv(product.EnvTestKubernetesContext), Namespace: namespace}}
	service := &build.Service{Workspace: workspace, Store: store, Git: liveGit{}, Docker: livePodsDocker{livePods: pods}, Images: liveImages{},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")}, Packages: packagestore.Local{Root: filepath.Join(workspace, "packages")}}
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	go func() {
		_, _ = io.Copy(io.Discard, os.Stdin)
		stop()
	}()
	go func() {
		for ctx.Err() == nil {
			if err := service.CleanUpDetached(ctx); err != nil {
				fmt.Println("clean up:", err)
			}
			time.Sleep(time.Second)
		}
	}()
	err := buildworker.Worker{ID: "live", Queue: store, Executor: service, LeaseDuration: liveLease, PollInterval: 200 * time.Millisecond,
		OnBuildEnd: func(_ localdata.BuildJob, end buildworker.BuildEnd, _ build.Run, err error) {
			if end == buildworker.BuildFailed {
				fmt.Println("build failed:", err)
			}
		}}.Run(ctx)
	fmt.Println("server stopped:", err)
}

type liveServer struct {
	command *exec.Cmd
	input   io.WriteCloser
	output  *strings.Builder
}

func startLiveServer(t *testing.T, workspace, image string) *liveServer {
	t.Helper()
	server := &liveServer{command: exec.Command(os.Args[0], "-test.run", "^TestLiveServerProcess$", "-test.v"), output: &strings.Builder{}}
	server.command.Env = append(os.Environ(), liveWorkspace+"="+workspace, liveImage+"="+image)
	server.command.Stdout, server.command.Stderr = server.output, server.output
	var err error
	if server.input, err = server.command.StdinPipe(); err != nil {
		t.Fatal(err)
	}
	if err := server.command.Start(); err != nil {
		t.Fatal(err)
	}
	return server
}

func (s *liveServer) stop() {
	_ = s.input.Close()
	_ = s.command.Wait()
}

func (s *liveServer) kill() {
	_ = s.command.Process.Kill()
	_ = s.command.Wait()
}

func waitFor[T any](t *testing.T, what string, limit time.Duration, look func() (T, bool, error)) T {
	t.Helper()
	deadline := time.Now().Add(limit)
	for {
		value, found, err := look()
		if err != nil {
			t.Fatalf("%s: %v", what, err)
		}
		if found {
			return value
		}
		if time.Now().After(deadline) {
			t.Fatalf("no %s after %s", what, limit)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

func TestLiveRestartDuringAStage(t *testing.T) {
	if os.Getenv(product.EnvTestKubernetesContext) == "" {
		t.Skip("set " + product.EnvTestKubernetesContext + " to a disposable cluster's kubeconfig context to run this")
	}
	const event = "live-job"
	ctx := context.Background()
	for _, test := range []struct {
		name, image string
		end         func(*liveServer)
		down        time.Duration
		cancel      bool
	}{
		{name: "clean stop, Alpine", image: "alpine:3.19", end: (*liveServer).stop},
		{name: "crash, Debian", image: "debian:12-slim", end: (*liveServer).kill},
		{name: "steps end while down", image: "alpine:3.19", end: (*liveServer).stop, down: 20 * time.Second},
		{name: "cancelled while down", image: "alpine:3.19", end: (*liveServer).stop, cancel: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			workspace := t.TempDir()
			if err := localdata.Initialize(ctx, filepath.Join(workspace, localdata.DatabaseFile), filepath.Join(workspace, "artifacts")); err != nil {
				t.Fatal(err)
			}
			store := openLiveStore(t, workspace)
			defer store.Close()
			if err := store.SaveRepository(ctx, liveRepository); err != nil {
				t.Fatal(err)
			}
			if _, err := store.EnqueueBuild(ctx, build.TriggerRequest{RepositoryURL: liveRepository.URL, Commit: strings.Repeat("a", 40), EventID: event, Trigger: "poll"}, 10); err != nil {
				t.Fatal(err)
			}
			first := startLiveServer(t, workspace, test.image)
			left := waitFor(t, "stage running in a pod", 2*time.Minute, func() (build.DetachedStage, bool, error) {
				return store.DetachedStage(ctx, event)
			})
			time.Sleep(6 * time.Second) // well into the second step
			test.end(first)
			if left.Stage != "build" {
				t.Fatalf("left %+v, want the build stage", left)
			}
			if test.cancel {
				if _, err := store.CancelBuilds(ctx); err != nil {
					t.Fatal(err)
				}
			}
			time.Sleep(test.down)
			second := startLiveServer(t, workspace, test.image)
			defer second.stop()
			run := waitFor(t, "finished run", 90*time.Second, func() (build.Run, bool, error) {
				runs, err := store.Runs(ctx, "")
				if err == nil && len(runs) != 1 {
					err = fmt.Errorf("%d runs, want the one that was continued", len(runs))
				}
				if err != nil {
					return build.Run{}, false, err
				}
				return runs[0], !runs[0].FinishedAt.IsZero(), nil
			})
			waitFor(t, "removal of the pod's record", 30*time.Second, func() (bool, bool, error) {
				_, found, err := store.DetachedStage(ctx, event)
				return true, !found, err
			})
			if run.ID != left.RunID {
				t.Fatalf("run %s, want %s continued", run.ID, left.RunID)
			}
			if test.cancel {
				if run.Status != "failed" || run.Failure == nil || run.Failure.Kind != build.FailureKilled {
					t.Fatalf("run = %+v, want it cancelled", run)
				}
				return
			}
			if run.Status != "succeeded" {
				t.Fatalf("run = %+v\nfirst server:\n%s", run, first.output)
			}
			logs, _, err := store.StageLogs(ctx, run.ID, "build")
			if err != nil {
				t.Fatal(err)
			}
			var lines []string
			for line := range strings.Lines(logs["stage_run"]) {
				if !strings.HasPrefix(line, "$ ") {
					lines = append(lines, strings.TrimSpace(line))
				}
			}
			var want []string
			for i := range 15 {
				want = append(want, fmt.Sprintf("line %d", i+1))
			}
			if strings.Join(lines, "\n") != strings.Join(want, "\n") {
				t.Errorf("output = %q, want every line once", lines)
			}
			// The file was made by the first stage and carried through the second.
			got, err := os.ReadFile(filepath.Join(workspace, "artifacts", run.ID, "stages", "check", "checked.txt"))
			if err != nil || string(got) != "first\nlast\n" {
				t.Errorf("checked.txt = %q, %v; want each step to have run once", got, err)
			}
		})
	}
}
