package execution

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"app/internal/build"
)

// shellPod is a pod whose main process and exec calls are real local shells, so
// that the scripts themselves are tested. The pod's paths are moved into the
// fake cluster's directory. Any number of servers can talk to it.
type shellPod struct {
	*fakeCluster
	sh string
	mu sync.Mutex
	// fail may break an exec: before it runs, or, with after set, after it ran.
	fail func(script string) (after bool, err error)
	// cut shortens an answer that kubectl then reports as a success.
	cut func(script string, answer []byte) []byte
	// lost is how many uploads arrive empty although kubectl reports success.
	lost  int
	state string
	// outbox may answer a call that lists or copies the workspace.
	outbox func(in io.Reader, stdout, stderr io.Writer, list bool) (handled bool, err error)
}

func newShellPod(t *testing.T) *shellPod {
	t.Helper()
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	p := &shellPod{fakeCluster: newFakeCluster(t), sh: sh, state: runningPod}
	for _, dir := range []string{controlDir, credentialsDir, "/workspace", "/inbox", "/signing files"} {
		if err := os.MkdirAll(p.podPath(dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return p
}

// server is a new program instance, which knows nothing of the pods of others.
func (p *shellPod) server() build.StageContinuer {
	k := &Kubernetes{Context: "test-cluster", Namespace: "builds", PollEvery: 20 * time.Millisecond, LostAfter: 5 * time.Second, runKubectl: p.run}
	return k.ForPlatform("linux/amd64").(build.StageContinuer)
}

func (p *shellPod) local(text string) string {
	root := filepath.ToSlash(p.podRoot)
	return strings.NewReplacer("/run/stage-", root+"/run/stage-", "/workspace", root+"/workspace", "/signing", root+"/signing").Replace(text)
}

func (p *shellPod) run(ctx context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error {
	rest := args[4:]
	command := rest[len(rest)-1]
	if p.outbox != nil && rest[0] == "exec" && (strings.Contains(command, "find . -mindepth 1") || strings.HasSuffix(strings.Join(rest, " "), "-T -")) {
		if handled, err := p.outbox(in, stdout, stderr, strings.Contains(command, "find")); handled {
			return err
		}
	}
	if rest[0] != "exec" || strings.Contains(command, "find . -mindepth 1") || strings.Contains(strings.Join(rest, " "), "-- tar") {
		p.mu.Lock()
		defer p.mu.Unlock()
		if rest[0] == "get" {
			_, err := io.WriteString(stdout, p.state)
			return err
		}
		return p.fakeCluster.run(ctx, in, stdout, stderr, args...)
	}
	p.mu.Lock()
	p.calls = append(p.calls, args)
	fail, cut := p.fail, p.cut
	p.mu.Unlock()
	var after bool
	var broken error
	if fail != nil {
		after, broken = fail(command)
	}
	if broken != nil && !after {
		return broken
	}
	shell := exec.CommandContext(ctx, p.sh, "-c", p.local(command))
	// A cancelled shell may leave a child that holds its output open.
	shell.WaitDelay = time.Second
	if in != nil {
		text, err := io.ReadAll(in)
		if err != nil {
			return err
		}
		p.mu.Lock()
		if p.lost > 0 {
			p.lost--
			text = nil
		}
		p.mu.Unlock()
		shell.Stdin = strings.NewReader(p.local(string(text)))
	}
	var answer bytes.Buffer
	shell.Stdout, shell.Stderr = &answer, stderr
	err := shell.Run()
	if broken != nil {
		return broken
	}
	if cut != nil {
		answer = *bytes.NewBuffer(cut(command, answer.Bytes()))
	}
	stdout.Write(answer.Bytes())
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		fmt.Fprintf(stderr, "command terminated with exit code %d", exit.ExitCode())
	}
	return err
}

// start creates the pod and runs its main process.
func (p *shellPod) start(t *testing.T, server build.StageContinuer, abandoned time.Duration) (pod, handle string, ended chan error) {
	t.Helper()
	pod, err := server.(build.StageRunner).Start(context.Background(), "image", hostDirectory(t, map[string]string{"input.txt": "input"}), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if handle, err = server.Handle(pod); err != nil {
		t.Fatal(err)
	}
	supervisor := exec.Command(p.sh, "-c", p.local(supervisorScript(abandoned)))
	if err := supervisor.Start(); err != nil {
		t.Fatal(err)
	}
	ended = make(chan error, 1)
	done := make(chan struct{})
	go func() { ended <- supervisor.Wait(); close(done) }()
	t.Cleanup(func() { _ = supervisor.Process.Kill(); <-done })
	return pod, handle, ended
}

func TestAPodKeepsRunningItsStepsWithoutAServer(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	first := p.server()
	pod, handle, _ := p.start(t, first, time.Hour)
	const secret = "it's\na $ecret"
	steps := `echo one >>/workspace/ran
echo "first $TOKEN"
i=0; while [ ! -e /workspace/go ]; do sleep 0.1; i=$((i+1)); [ $i -lt 300 ] || exit 9; done
echo two >>/workspace/ran
echo second >&2
echo built >/workspace/out.txt`
	if err := first.Launch(context.Background(), pod, steps, map[string]string{"TOKEN": secret}); err != nil {
		t.Fatal(err)
	}
	// The first server stops while the steps wait.
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := first.Follow(ctx, pod, nil); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Follow = %v, want it stopped", err)
	}
	if err := os.WriteFile(p.podPath("/workspace/go"), nil, 0o600); err != nil {
		t.Fatal(err)
	}

	second := p.server()
	source := filepath.Join(t.TempDir(), "source")
	taken, env, err := second.PickUp(context.Background(), handle, source)
	if err != nil || taken != pod || env["TOKEN"] != secret {
		t.Fatalf("PickUp = %q, %q, %v", taken, env, err)
	}
	output, err := second.Follow(context.Background(), pod, nil)
	if err != nil || output != "first "+secret+"\nsecond\n" {
		t.Fatalf("output = %q, %v; want all of it, in order", output, err)
	}
	if ran, err := os.ReadFile(p.podPath("/workspace/ran")); err != nil || string(ran) != "one\ntwo\n" {
		t.Fatalf("ran = %q, %v; want each step once", ran, err)
	}
	root, err := second.(build.StageRunner).CollectOutbox(context.Background(), pod, []string{"out.txt"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "out.txt")); err != nil || string(got) != "built\n" {
		t.Fatalf("out.txt = %q, %v", got, err)
	}
	for _, call := range p.calls {
		if strings.Contains(strings.Join(call, " "), "ecret") {
			t.Errorf("a kubectl command line contains the value: %v", call)
		}
	}
	if fmt.Sprint(p.manifests) == "" || strings.Contains(fmt.Sprint(p.manifests)+handle, "ecret") {
		t.Error("the pod manifest or the record contains the value")
	}
}

func TestFollowReturnsTheExitStatusAndTheOutputOfAFailingStep(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, _, _ := p.start(t, server, time.Hour)
	if err := server.Launch(context.Background(), pod, "trap 'echo marker' EXIT\necho before\nexit 3\necho after", nil); err != nil {
		t.Fatal(err)
	}
	var live bytes.Buffer
	output, err := server.Follow(context.Background(), pod, &live)
	if err == nil || !strings.Contains(err.Error(), "exit status 3") || output != "before\nmarker\n" || live.String() != output {
		t.Fatalf("Follow = %q, %v; live %q", output, err, live.String())
	}
}

func TestABrokenConnectionNeitherFailsNorRepeatsTheSteps(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, _, _ := p.start(t, server, time.Hour)
	seen := map[string]int{}
	var mu sync.Mutex
	// Every call fails the first time, half of them after the command had run.
	p.fail = func(script string) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		kind := script[:min(len(script), 6)]
		if strings.Contains(script, "tail -c") {
			kind = "follow"
		}
		seen[kind]++
		if seen[kind]%2 == 1 && seen[kind] < 6 {
			return len(seen)%2 == 0, errors.New("error dialing backend: connection refused")
		}
		return false, nil
	}
	p.cut = func(script string, answer []byte) []byte {
		mu.Lock()
		defer mu.Unlock()
		if strings.Contains(script, "tail -c") && seen["follow"] == 2 {
			return answer[:len(answer)/2]
		}
		return answer
	}
	if err := server.Launch(context.Background(), pod, "echo ran >>/workspace/ran\necho one\nsleep 1\necho two", nil); err != nil {
		t.Fatal(err)
	}
	output, err := server.Follow(context.Background(), pod, nil)
	if err != nil || output != "one\ntwo\n" {
		t.Fatalf("Follow = %q, %v", output, err)
	}
	if ran, _ := os.ReadFile(p.podPath("/workspace/ran")); string(ran) != "ran\n" {
		t.Fatalf("ran = %q, want the steps to run once", ran)
	}
}

func TestAnUploadThatArrivesEmptyIsSentAgain(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, handle, _ := p.start(t, server, time.Hour)
	p.lost = 3
	if err := server.Launch(context.Background(), pod, `echo "got $TOKEN" | tr a-z A-Z`, map[string]string{"TOKEN": "value"}); err != nil {
		t.Fatal(err)
	}
	if output, err := server.Follow(context.Background(), pod, nil); err != nil || output != "GOT VALUE\n" {
		t.Fatalf("Follow = %q, %v; want the steps to have had their credentials", output, err)
	}
	if _, env, err := p.server().PickUp(context.Background(), handle, t.TempDir()); err != nil || env["TOKEN"] != "value" {
		t.Fatalf("PickUp = %v, %v", env, err)
	}
}

func TestTheOutboxIsCompleteOrAnError(t *testing.T) {
	t.Parallel()
	emptyArchive := func(stdout io.Writer) { stdout.Write(make([]byte, 10240)) } // GNU tar, status 0
	refused := errors.New("error dialing backend: connection refused")
	for name, test := range map[string]struct {
		// answer handles the nth list or copy call, counted from 1.
		answer func(n int, list bool, stdout, stderr io.Writer) (bool, error)
		fails  string
	}{
		"file list lost once": {answer: func(n int, list bool, stdout, _ io.Writer) (bool, error) {
			if !list && n == 1 {
				emptyArchive(stdout)
				return true, nil
			}
			return false, nil
		}},
		"listing cut short once": {answer: func(n int, list bool, stdout, _ io.Writer) (bool, error) {
			if list && n == 1 {
				io.WriteString(stdout, "./other.txt\x00")
				return true, nil
			}
			return false, nil
		}},
		"connection lost five times": {answer: func(n int, _ bool, _, _ io.Writer) (bool, error) { return n <= 5, refused }},
		"file list always lost": {fails: "incomplete", answer: func(_ int, list bool, stdout, _ io.Writer) (bool, error) {
			if !list {
				emptyArchive(stdout)
			}
			return !list, nil
		}},
		"tar always fails": {fails: "disk error", answer: func(_ int, list bool, _, stderr io.Writer) (bool, error) {
			if !list {
				io.WriteString(stderr, "tar: disk error\ncommand terminated with exit code 2")
			}
			return !list, errors.New("exit status 2")
		}},
		"an archive that cannot be extracted": {fails: "read archive", answer: func(_ int, list bool, stdout, _ io.Writer) (bool, error) {
			if list {
				return false, nil
			}
			for {
				if _, err := io.WriteString(stdout, strings.Repeat("junk", 256)); err != nil {
					return true, errors.New("exit status 1") // kubectl, on the closed pipe
				}
			}
		}},
	} {
		t.Run(name, func(t *testing.T) {
			p := newShellPod(t)
			server := p.server().(build.StageRunner)
			source := hostDirectory(t, map[string]string{"dist/a.txt": "a", "dist/sub/b.txt": "b", "other.txt": "o"})
			pod, err := server.Start(context.Background(), "image", source, hostDirectory(t, nil))
			if err != nil {
				t.Fatal(err)
			}
			counts := map[bool]int{}
			p.outbox = func(_ io.Reader, stdout, stderr io.Writer, list bool) (bool, error) {
				counts[list]++
				return test.answer(counts[list], list, stdout, stderr)
			}
			started := time.Now()
			root, err := server.CollectOutbox(context.Background(), pod, []string{"dist"})
			if test.fails != "" {
				if err == nil || !strings.Contains(err.Error(), test.fails) || time.Since(started) > 4*time.Second {
					t.Fatalf("err = %v after %s, want %q without waiting for the time limit", err, time.Since(started), test.fails)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			for file, want := range map[string]string{"dist/a.txt": "a", "dist/sub/b.txt": "b"} {
				if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(file))); err != nil || string(got) != want {
					t.Errorf("%s = %q, %v", file, got, err)
				}
			}
		})
	}
}

func TestAPodThatEndsWhileFollowedFailsTheStage(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, _, _ := p.start(t, server, time.Hour)
	p.fail = func(string) (bool, error) { return false, errors.New("container not found") }
	p.state = `{"status":{"phase":"Failed","containerStatuses":[{"state":{"terminated":{"reason":"OOMKilled","exitCode":137}}}]}}`
	if _, err := server.Follow(context.Background(), pod, nil); err == nil || !strings.Contains(err.Error(), "OOMKilled") {
		t.Fatalf("err = %v, want the reason", err)
	}
}

func TestAClusterOutOfReachIsNotAStageThatIsGone(t *testing.T) {
	t.Parallel()
	k := &Kubernetes{Context: "test-cluster", Namespace: "builds", PollEvery: time.Millisecond, LostAfter: 30 * time.Millisecond,
		runKubectl: func(context.Context, io.Reader, io.Writer, io.Writer, ...string) error {
			return errors.New("connection refused")
		}}
	server := k.ForPlatform("linux/amd64").(build.StageContinuer)
	handle, err := server.Handle("pod")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := server.PickUp(context.Background(), handle, t.TempDir()); err == nil || errors.Is(err, build.ErrStageGone) {
		t.Fatalf("PickUp = %v; the steps may still be running, so they must not run again", err)
	}
	if err := server.Discard(context.Background(), handle); err == nil || errors.Is(err, build.ErrStageGone) {
		t.Fatalf("Discard = %v, want it tried again", err)
	}
}

func TestAPodThatCannotBePickedUpIsGone(t *testing.T) {
	t.Parallel()
	for name, test := range map[string]struct {
		state, handle string
		launch        bool
	}{
		"deleted":              {state: ""},
		"being deleted":        {state: `{"metadata":{"deletionTimestamp":"2026-12-27T00:00:00Z"},"status":{"phase":"Running"}}`},
		"ended":                {state: `{"status":{"phase":"Failed"}}`},
		"steps not started":    {state: runningPod},
		"incompatible version": {state: runningPod, handle: fmt.Sprintf(`{"format":%d,"context":"test-cluster","namespace":"builds","pod":"p"}`, podFormat+1)},
		"another cluster":      {state: runningPod, handle: fmt.Sprintf(`{"format":%d,"context":"other","namespace":"builds","pod":"p"}`, podFormat)},
		"unreadable record":    {state: runningPod, handle: "nonsense"},
		"unreadable secrets":   {state: runningPod, launch: true},
	} {
		t.Run(name, func(t *testing.T) {
			p := newShellPod(t)
			p.state = test.state
			server := p.server()
			if test.handle == "" {
				test.handle, _ = server.Handle("p")
			}
			if test.launch {
				for file, content := range map[string]string{scriptFile: "x", credentialsFile: "damaged\n"} {
					if err := os.WriteFile(p.podPath(file), []byte(content), 0o600); err != nil {
						t.Fatal(err)
					}
				}
			}
			if _, _, err := server.PickUp(context.Background(), test.handle, t.TempDir()); !errors.Is(err, build.ErrStageGone) {
				t.Fatalf("PickUp = %v, want ErrStageGone", err)
			}
		})
	}
}

func TestAPodEndsItselfOnlyWhenNoServerAsks(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, _, ended := p.start(t, server, 3*time.Second)
	if err := server.Launch(context.Background(), pod, "sleep 6; echo done", nil); err != nil {
		t.Fatal(err)
	}
	// The steps take twice the limit, which only counts time without contact.
	if output, err := server.Follow(context.Background(), pod, nil); err != nil || output != "done\n" {
		t.Fatalf("Follow = %q, %v; the limit must not end a build that is followed", output, err)
	}
	select {
	case err := <-ended:
		if err == nil {
			t.Fatal("the pod ended with status 0, want a failure")
		}
	case <-time.After(20 * time.Second):
		t.Fatal("the pod is still waiting although nobody asks for it")
	}
}

func TestAMissingToolIsNamed(t *testing.T) {
	t.Parallel()
	p := newShellPod(t)
	server := p.server()
	pod, _, _ := p.start(t, server, time.Hour)
	run := p.run
	server.(kubernetesPlatform).k.runKubectl = func(ctx context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error {
		args[len(args)-1] = strings.Replace(args[len(args)-1], "for tool in cat", "for tool in no-such-tool cat", 1)
		return run(ctx, in, stdout, stderr, args...)
	}
	if err := server.Launch(context.Background(), pod, "true", nil); err == nil || !strings.Contains(err.Error(), "needs no-such-tool") {
		t.Fatalf("err = %v, want the missing tool named", err)
	}
}

// A signer's files are at the directory its definition names, in the pod that
// runs it, for its command, and when they are fetched.
func TestAPodHasASignersFilesAtItsDirectory(t *testing.T) {
	p := newShellPod(t)
	k := &Kubernetes{Context: "test-cluster", Namespace: "builds", PollEvery: 20 * time.Millisecond, runKubectl: p.run}
	cluster := &Cluster{Images: noImages{}, Pods: k}
	placed, err := cluster.ForPlatform("linux/amd64").(build.WorkspacePlacer).WithWorkspace("/signing files")
	if err != nil {
		t.Fatal(err)
	}
	stage := placed.(build.StageContinuer)
	pod, _, _ := p.start(t, stage, time.Minute)
	container := p.manifests[0]["spec"].(map[string]any)["containers"].([]any)[0].(map[string]any)
	if mount := container["volumeMounts"].([]any)[0].(map[string]any)["mountPath"]; mount != "/signing files" || container["workingDir"] != "/signing files" {
		t.Errorf("mounted at %v, starting in %v", mount, container["workingDir"])
	}
	if err := stage.Launch(context.Background(), pod, `printf ' signed by %s' "$SIGN_CERTIFICATE" >> input.txt; mkdir sub; echo new > sub/.hidden`,
		map[string]string{"SIGN_CERTIFICATE": "Acme"}); err != nil {
		t.Fatal(err)
	}
	if output, err := stage.Follow(context.Background(), pod, nil); err != nil {
		t.Fatalf("%s: %v", output, err)
	}
	root, err := placed.CollectOutbox(context.Background(), pod, []string{"*"})
	if err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "input.txt")); err != nil || string(got) != "input signed by Acme" {
		t.Errorf("input.txt = %q, %v", got, err)
	}
	if _, err := os.Stat(filepath.Join(root, "sub", ".hidden")); err != nil {
		t.Errorf("every file has to come back, to be checked: %v", err)
	}
}

func TestSignersThatCannotRunInAPodAreRefused(t *testing.T) {
	cluster := &Cluster{Images: noImages{}, Pods: newFakeCluster(t).kubernetes()}
	for _, test := range []struct{ platform, directory, want string }{
		{"windows/amd64", "", "Windows pod"},
		{"linux/amd64", "/run", "use of its own"},
		{"linux/amd64", credentialsDir + "/x", "use of its own"},
		{"linux/amd64", "/run/stage-control/", "use of its own"},
		{"linux/amd64", "/run/files", ""},
		{"linux/amd64", "", ""},
	} {
		_, err := cluster.ForPlatform(test.platform).(build.WorkspacePlacer).WithWorkspace(test.directory)
		if (err == nil) != (test.want == "") || err != nil && !strings.Contains(err.Error(), test.want) {
			t.Errorf("%s at %q: %v, want %q", test.platform, test.directory, err, test.want)
		}
	}
}

func TestOnlyLinuxPodsAreContinued(t *testing.T) {
	k := newFakeCluster(t).kubernetes()
	for platform, want := range map[string]bool{"": true, "linux/amd64": true, "windows/amd64": false} {
		if got := (&Cluster{Images: noImages{}, Pods: k}).ForPlatform(platform).(build.StageContinuer).Continues(); got != want {
			t.Errorf("Continues(%q) = %v, want %v", platform, got, want)
		}
	}
	if _, ok := any(DockerCLI{}).(build.StageContinuer); ok {
		t.Error("Docker stages must stay as they are")
	}
}

type noImages struct{}

func (noImages) ForPlatform(string) build.Docker { return nil }
