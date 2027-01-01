package execution

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"app/internal/product"
)

// fakeCluster stands in for kubectl. A temporary directory is the pod's file
// system, so copying in and out runs the real archive code.
type fakeCluster struct {
	t         *testing.T
	podRoot   string
	calls     [][]string
	manifests []map[string]any
	deleted   []string
	// podState answers `get pod`; it is called with the number of polls so far.
	podState func(poll int) string
	polls    int
	canI     map[string]string
	noTar    bool
	// noCluster is a kubeconfig that cannot be read.
	noCluster bool
	// tarPadding follows every archive the pod sends, as GNU tar pads its output.
	tarPadding int
	execHook   func(script string) (string, error)
}

const runningPod = `{"status":{"phase":"Running","containerStatuses":[{"ready":true,"state":{"running":{}}}]}}`

func newFakeCluster(t *testing.T) *fakeCluster {
	root := t.TempDir()
	return &fakeCluster{t: t, podRoot: root, podState: func(int) string { return runningPod }, canI: map[string]string{}}
}

func (f *fakeCluster) kubernetes() *Kubernetes {
	return &Kubernetes{Context: "test-cluster", Namespace: "builds", PollEvery: time.Millisecond, ReadyTimeout: 50 * time.Millisecond, runKubectl: f.run}
}

func (f *fakeCluster) podPath(inPod string) string {
	return filepath.Join(f.podRoot, strings.NewReplacer(`C:\`, "", "/", string(filepath.Separator)).Replace(inPod))
}

func (f *fakeCluster) run(_ context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error {
	f.calls = append(f.calls, args)
	rest := args[4:] // after --context X --namespace Y
	switch rest[0] {
	case "auth":
		key := strings.Join(rest[2:], " ")
		answer, ok := f.canI[key]
		if !ok {
			answer = "yes"
		}
		io.WriteString(stdout, answer+"\n")
		if answer != "yes" {
			return errors.New("exit status 1")
		}
	case "create":
		var manifest map[string]any
		if err := json.NewDecoder(in).Decode(&manifest); err != nil {
			f.t.Fatalf("manifest is not JSON: %v", err)
		}
		f.manifests = append(f.manifests, manifest)
	case "config":
		if f.noCluster {
			return errors.New("exit status 1")
		}
		io.WriteString(stdout, "prod-east")
	case "get":
		f.polls++
		io.WriteString(stdout, f.podState(f.polls))
	case "delete":
		f.deleted = append(f.deleted, rest[2])
	case "exec":
		return f.exec(in, stdout, stderr, rest)
	default:
		f.t.Fatalf("unexpected kubectl call %v", rest)
	}
	return nil
}

func (f *fakeCluster) exec(in io.Reader, stdout, stderr io.Writer, rest []string) error {
	var command []string
	for i, arg := range rest {
		if arg == "--" {
			command = rest[i+1:]
			break
		}
	}
	switch command[0] {
	case "tar":
		if f.noTar {
			io.WriteString(stderr, `exec: "tar": executable file not found in $PATH`)
			return errors.New("exit status 126")
		}
		target := f.podPath(command[len(command)-1])
		if command[1] == "-xf" {
			if err := os.MkdirAll(target, 0o755); err != nil {
				return err
			}
			return extractArchive(in, target)
		}
		if slices.Contains(command, "-T") {
			// Archive only the names listed on stdin, as tar -T - does.
			listed, err := io.ReadAll(in)
			if err != nil {
				return err
			}
			staged := f.t.TempDir()
			for _, name := range strings.Split(strings.TrimSpace(string(listed)), "\n") {
				from := f.podPath(command[slices.Index(command, "-C")+1] + "/" + name)
				info, err := os.Stat(from)
				if err != nil {
					return err
				}
				to := filepath.Join(staged, filepath.FromSlash(name))
				if info.IsDir() {
					err = os.CopyFS(to, os.DirFS(from))
				} else if err = os.MkdirAll(filepath.Dir(to), 0o755); err == nil {
					var content []byte
					if content, err = os.ReadFile(from); err == nil {
						err = os.WriteFile(to, content, 0o644)
					}
				}
				if err != nil {
					return err
				}
			}
			if err := archiveDirectory(stdout, staged, false); err != nil {
				return err
			}
			_, err = stdout.Write(make([]byte, f.tarPadding))
			return err
		}
		return archiveDirectory(stdout, f.podPath(command[len(command)-2]), false)
	case "sh", "powershell.exe":
		script := command[len(command)-1]
		if strings.Contains(script, "find . -mindepth 1 -print0") {
			directory, _, _ := strings.Cut(strings.TrimPrefix(script, "cd '"), "' && ")
			root := f.podPath(directory)
			if _, mark, ok := strings.Cut(script, "&& printf "); ok {
				defer io.WriteString(stdout, mark)
			}
			return filepath.WalkDir(root, func(path string, _ fs.DirEntry, err error) error {
				if err != nil || path == root {
					return err
				}
				rel, _ := filepath.Rel(root, path)
				io.WriteString(stdout, "./"+filepath.ToSlash(rel)+"\x00")
				return nil
			})
		}
		if file, ok := strings.CutPrefix(script, "umask 077; cat > "); ok {
			content, err := io.ReadAll(in)
			if err != nil {
				return err
			}
			target := f.podPath(file)
			if err := os.MkdirAll(filepath.Dir(target), 0o755); err != nil {
				return err
			}
			return os.WriteFile(target, content, 0o600)
		}
		if f.execHook != nil {
			out, err := f.execHook(script)
			io.WriteString(stdout, out)
			return err
		}
		io.WriteString(stdout, "ran: "+script)
	default:
		f.t.Fatalf("unexpected exec %v", command)
	}
	return nil
}

func hostDirectory(t *testing.T, files map[string]string) string {
	dir := t.TempDir()
	for name, content := range files {
		path := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestKubernetesStageLifecycleCopiesBackOnlyTheOutbox(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	source := hostDirectory(t, map[string]string{"keep.txt": "kept", "gone.txt": "will be deleted", "dir/nested.txt": "nested"})
	// The build service creates the inbox empty, calls Start, and fills the inbox afterwards.
	inbox := hostDirectory(t, nil)

	pod, err := runner.Start(context.Background(), "registry.example/team/app:tag", source, inbox)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(inbox, "dep"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(inbox, "dep", "lib.txt"), []byte("from an earlier stage"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pod, product.Name+"-stage-") {
		t.Errorf("pod name = %q", pod)
	}
	for inPod, want := range map[string]string{"/workspace/keep.txt": "kept", "/workspace/dir/nested.txt": "nested"} {
		if got, err := os.ReadFile(cluster.podPath(inPod)); err != nil || string(got) != want {
			t.Errorf("%s in the pod = %q, %v; want %q", inPod, got, err, want)
		}
	}

	cluster.execHook = func(script string) (string, error) {
		// The inbox files written after Start must be in the pod by the time a command runs.
		if got, err := os.ReadFile(cluster.podPath("/inbox/dep/lib.txt")); err != nil || string(got) != "from an earlier stage" {
			t.Errorf("/inbox/dep/lib.txt in the pod when the command ran = %q, %v; files the build service adds after Start must arrive", got, err)
		}
		for name, content := range map[string]string{"built.txt": "output", "dist/app.bin": "binary", "dist/readme.md": "not declared", "node_modules/pkg/index.js": "junk"} {
			path := cluster.podPath("/workspace/" + name)
			if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
				return "", err
			}
			if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
				return "", err
			}
		}
		return "compiled\n", os.Remove(cluster.podPath("/workspace/gone.txt"))
	}
	output, err := runner.Exec(context.Background(), pod, "make all", nil)
	if err != nil || !strings.Contains(output, "compiled") {
		t.Fatalf("Exec = %q, %v", output, err)
	}
	if err := runner.ReleaseWorkspace(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	root, err := runner.CollectOutbox(context.Background(), pod, []string{"built.txt", "dist/*.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if root != source+".outbox" {
		t.Errorf("outbox root = %q, want a directory next to the source", root)
	}
	for name, want := range map[string]string{"built.txt": "output", "dist/app.bin": "binary"} {
		if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))); err != nil || string(got) != want {
			t.Errorf("%s in the outbox = %q, %v; want %q", name, got, err, want)
		}
	}
	for _, name := range []string{"keep.txt", "dist/readme.md", "node_modules", "dir/nested.txt"} {
		if _, err := os.Stat(filepath.Join(root, filepath.FromSlash(name))); err == nil {
			t.Errorf("%s was copied out of the pod but no outbox pattern names it", name)
		}
	}
	// The host source is exactly what Start copied in: nothing comes back into it.
	if _, err := os.Stat(filepath.Join(source, "built.txt")); err == nil {
		t.Error("the stage's output was copied over the host source")
	}
	if _, err := os.Stat(filepath.Join(source, "gone.txt")); err != nil {
		t.Errorf("the host source changed: %v", err)
	}
	if err := runner.Remove(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	if len(cluster.deleted) != 1 || cluster.deleted[0] != pod {
		t.Errorf("deleted = %v, want the stage pod", cluster.deleted)
	}
	if _, tracked := runner.(kubernetesPlatform).k.filesOf(pod); tracked {
		t.Error("a removed pod is still tracked")
	}
}

func TestKubernetesOutboxPatternNamingADirectoryTakesItsContents(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	source := hostDirectory(t, map[string]string{"dist/a.txt": "a", "dist/sub/b.txt": "b", "other.txt": "o"})
	pod, err := runner.Start(context.Background(), "alpine", source, hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	root, err := runner.CollectOutbox(context.Background(), pod, []string{"dist"})
	if err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"dist/a.txt": "a", "dist/sub/b.txt": "b"} {
		if got, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(name))); err != nil || string(got) != want {
			t.Errorf("%s = %q, %v; want %q", name, got, err, want)
		}
	}
	if _, err := os.Stat(filepath.Join(root, "other.txt")); err == nil {
		t.Error("a file outside the directory was copied")
	}
}

func TestKubernetesOutboxFromGNUTarIsReadToItsEnd(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.tarPadding = 8192
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	pod, err := runner.Start(context.Background(), "debian", hostDirectory(t, map[string]string{"a.txt": "a"}), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	root, err := runner.CollectOutbox(context.Background(), pod, []string{"a.txt"})
	if err != nil {
		t.Fatalf("padding after the archive failed the copy: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "a.txt")); err != nil || string(got) != "a" {
		t.Errorf("a.txt = %q, %v", got, err)
	}
}

func TestKubernetesOutboxThatMatchesNothingIsLeftForTheCallerToReport(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	pod, err := runner.Start(context.Background(), "alpine", hostDirectory(t, map[string]string{"a.txt": "a"}), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	root, err := runner.CollectOutbox(context.Background(), pod, []string{"*.bin"})
	if err != nil {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 0 {
		t.Errorf("outbox = %v, %v; want an empty directory", entries, err)
	}
	if _, err := runner.CollectOutbox(context.Background(), pod, []string{"["}); err == nil || !strings.Contains(err.Error(), "outbox pattern") {
		t.Errorf("a malformed pattern: err = %v", err)
	}
}

func TestKubernetesEveryCallNamesTheContextAndNamespace(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	if err := runner.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	pod, err := runner.Start(context.Background(), "alpine", hostDirectory(t, nil), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := runner.Exec(context.Background(), pod, "true", nil); err != nil {
		t.Fatal(err)
	}
	if err := runner.Remove(context.Background(), pod); err != nil {
		t.Fatal(err)
	}
	for _, call := range cluster.calls {
		if len(call) < 4 || call[0] != "--context" || call[1] != "test-cluster" || call[2] != "--namespace" || call[3] != "builds" {
			t.Errorf("call %v does not pin the context and namespace; it would use whichever is current", call)
		}
		for _, arg := range call {
			if arg == "use-context" || arg == "create" && len(call) > 5 && call[5] == "namespace" {
				t.Errorf("call %v changes the kubeconfig or creates a namespace", call)
			}
		}
	}
}

func TestKubernetesPodManifest(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/arm64")
	if _, err := runner.Start(context.Background(), "alpine:3", hostDirectory(t, nil), hostDirectory(t, nil)); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cluster.manifests[0])
	manifest := string(raw)
	for _, want := range []string{
		`"app.kubernetes.io/managed-by":"` + product.Name + `"`,
		`"kubernetes.io/os":"linux"`, `"kubernetes.io/arch":"arm64"`,
		`"restartPolicy":"Never"`, `"automountServiceAccountToken":false`,
		`"image":"alpine:3"`, `"mountPath":"/workspace"`, `"mountPath":"/inbox"`, `"workingDir":"/workspace"`,
	} {
		if !strings.Contains(manifest, want) {
			t.Errorf("manifest lacks %s:\n%s", want, manifest)
		}
	}
	for _, forbidden := range []string{"privileged", "hostPath", "hostNetwork", "hostPID"} {
		if strings.Contains(manifest, forbidden) {
			t.Errorf("manifest contains %q; a stage pod must not reach the node", forbidden)
		}
	}
}

// Windows pods are checked against a fake only; there is no Windows node to run one on.
func TestKubernetesWindowsPodManifestSelectsWindowsNodes(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("windows/amd64")
	if _, err := runner.Start(context.Background(), "mcr.microsoft.com/windows/nanoserver:ltsc2022", hostDirectory(t, nil), hostDirectory(t, nil)); err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(cluster.manifests[0])
	for _, want := range []string{`"kubernetes.io/os":"windows"`, `cmd.exe`, `C:\\workspace`, `C:\\inbox`} {
		if !strings.Contains(string(raw), want) {
			t.Errorf("Windows manifest lacks %s:\n%s", want, raw)
		}
	}
}

func TestKubernetesImagePullFailureIsReportedAndCleanedUp(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.podState = func(int) string {
		return `{"status":{"phase":"Pending","containerStatuses":[{"ready":false,"state":{"waiting":{"reason":"ImagePullBackOff","message":"Back-off pulling image \"team/app:abc\""}}}]}}`
	}
	_, err := cluster.kubernetes().ForPlatform("linux/amd64").Start(context.Background(), "team/app:abc", hostDirectory(t, nil), hostDirectory(t, nil))
	if err == nil || !strings.Contains(err.Error(), "ImagePullBackOff") || !strings.Contains(err.Error(), "registry") {
		t.Fatalf("err = %v, want a pull failure that says a registry is needed", err)
	}
	if len(cluster.deleted) != 1 {
		t.Errorf("deleted = %v; a pod that cannot start must not be left behind", cluster.deleted)
	}
}

func TestKubernetesUnschedulablePodTimesOutWithTheReason(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.podState = func(int) string {
		return `{"status":{"phase":"Pending","conditions":[{"type":"PodScheduled","status":"False","reason":"Unschedulable","message":"0/1 nodes match Pod's node affinity/selector"}]}}`
	}
	_, err := cluster.kubernetes().ForPlatform("windows/amd64").Start(context.Background(), "nano", hostDirectory(t, nil), hostDirectory(t, nil))
	if err == nil || !strings.Contains(err.Error(), "Unschedulable") || !strings.Contains(err.Error(), "node affinity/selector") {
		t.Fatalf("err = %v, want the scheduler's reason", err)
	}
	if len(cluster.deleted) != 1 {
		t.Errorf("deleted = %v", cluster.deleted)
	}
}

func TestKubernetesPodWaitsWhileItStarts(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.podState = func(poll int) string {
		if poll < 3 {
			return `{"status":{"phase":"Pending","containerStatuses":[{"ready":false,"state":{"waiting":{"reason":"ContainerCreating"}}}]}}`
		}
		return runningPod
	}
	if _, err := cluster.kubernetes().ForPlatform("linux/amd64").Start(context.Background(), "alpine", hostDirectory(t, nil), hostDirectory(t, nil)); err != nil {
		t.Fatalf("err = %v; a pod that is still starting must be waited for", err)
	}
	if cluster.polls < 3 {
		t.Errorf("polls = %d", cluster.polls)
	}
}

func TestKubernetesImageWithoutTarIsReportedAndCleanedUp(t *testing.T) {
	cluster := newFakeCluster(t)
	cluster.noTar = true
	_, err := cluster.kubernetes().ForPlatform("linux/amd64").Start(context.Background(), "scratchy", hostDirectory(t, map[string]string{"a": "b"}), hostDirectory(t, nil))
	if err == nil || !strings.Contains(err.Error(), "needs `tar`") {
		t.Fatalf("err = %v, want the missing tar named", err)
	}
	if len(cluster.deleted) != 1 {
		t.Errorf("deleted = %v", cluster.deleted)
	}
}

func TestKubernetesReadinessNeedsEveryPodPermission(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	if err := runner.CheckBuildReadiness(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, permission := range []string{"create pods", "get pods", "delete pods", "create pods --subresource=exec"} {
		cluster.canI = map[string]string{permission: "no"}
		err := cluster.kubernetes().ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
		if err == nil || !strings.Contains(err.Error(), "may not "+permission+" in") || !strings.Contains(err.Error(), `"builds"`) {
			t.Errorf("without %q: err = %v, want the missing permission and namespace named", permission, err)
		}
	}
	if err := cluster.kubernetes().ForPlatform("plan9/amd64").CheckBuildReadiness(context.Background()); err == nil {
		t.Fatal("an unsupported platform was accepted")
	}
}

func TestKubernetesUnreachableClusterIsAnError(t *testing.T) {
	k := &Kubernetes{Context: "gone", Namespace: "builds", runKubectl: func(_ context.Context, _ io.Reader, _, stderr io.Writer, _ ...string) error {
		io.WriteString(stderr, "Unable to connect to the server: dial tcp 127.0.0.1:8443: connectex: refused")
		return errors.New("exit status 1")
	}}
	err := k.ForPlatform("linux/amd64").CheckBuildReadiness(context.Background())
	if err == nil || !strings.Contains(err.Error(), `"gone"`) || !strings.Contains(err.Error(), "Unable to connect") {
		t.Fatalf("err = %v, want the context and kubectl's own message", err)
	}
}

func TestKubernetesCollectingFromAnUnknownPodIsAnError(t *testing.T) {
	_, err := newFakeCluster(t).kubernetes().ForPlatform("linux/amd64").CollectOutbox(context.Background(), "nope", []string{"a"})
	if err == nil || !strings.Contains(err.Error(), "no recorded host workspace") {
		t.Fatalf("err = %v", err)
	}
}

func TestKubernetesFailedExecReturnsItsOutput(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	pod, err := runner.Start(context.Background(), "alpine", hostDirectory(t, nil), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	cluster.execHook = func(string) (string, error) {
		return "test failed\n", errors.New("command terminated with exit code 2")
	}
	output, err := runner.Exec(context.Background(), pod, "make test", nil)
	if err == nil || !strings.Contains(output, "test failed") {
		t.Fatalf("output = %q, err = %v; the log of a failing command must still come back", output, err)
	}
}

// inspectCluster answers the read-only commands Inspect runs.
func inspectCluster(overrides map[string]func(stdout, stderr io.Writer) error) *Kubernetes {
	answers := map[string]func(stdout, stderr io.Writer) error{
		"version": func(stdout, _ io.Writer) error {
			io.WriteString(stdout, `{"clientVersion":{"gitVersion":"v1.28.1"},"serverVersion":{"gitVersion":"v1.28.3"}}`)
			return nil
		},
		"config":        func(stdout, _ io.Writer) error { io.WriteString(stdout, "other\ntest-cluster\n"); return nil },
		"get namespace": func(stdout, _ io.Writer) error { io.WriteString(stdout, "namespace/builds\n"); return nil },
		"auth":          func(stdout, _ io.Writer) error { io.WriteString(stdout, "yes\n"); return nil },
		"get nodes": func(stdout, _ io.Writer) error {
			io.WriteString(stdout, `{"items":[{"metadata":{"name":"node-b","labels":{"kubernetes.io/os":"linux","kubernetes.io/arch":"arm64"}},"status":{"conditions":[{"type":"Ready","status":"True"}]}},
{"metadata":{"name":"node-a","labels":{"kubernetes.io/os":"linux","kubernetes.io/arch":"amd64"}},"status":{"conditions":[{"type":"Ready","status":"False"}]}}]}`)
			return nil
		},
	}
	for key, answer := range overrides {
		answers[key] = answer
	}
	return &Kubernetes{Context: "test-cluster", Namespace: "builds", runKubectl: func(_ context.Context, _ io.Reader, stdout, stderr io.Writer, args ...string) error {
		rest := args[4:]
		key := rest[0]
		if key == "get" {
			key += " " + rest[1]
		}
		answer, ok := answers[key]
		if !ok {
			return errors.New("unexpected " + strings.Join(rest, " "))
		}
		return answer(stdout, stderr)
	}}
}

func TestKubernetesInspectReportsAReadyCluster(t *testing.T) {
	status := inspectCluster(nil).Inspect(context.Background())
	if !status.Ready || status.Problem != "" {
		t.Fatalf("status = %+v, want ready", status)
	}
	if status.ServerVersion != "v1.28.3" || status.NamespaceState != "exists" || len(status.Permissions) != 4 {
		t.Errorf("status = %+v", status)
	}
	if len(status.Nodes) != 2 || status.Nodes[0].Name != "node-a" || status.Nodes[0].Ready || status.Nodes[1].Arch != "arm64" {
		t.Errorf("nodes = %+v, want them sorted with their platform and readiness", status.Nodes)
	}
}

func TestKubernetesInspectOnlyReads(t *testing.T) {
	var seen []string
	k := inspectCluster(nil)
	inner := k.runKubectl
	k.runKubectl = func(ctx context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error {
		seen = append(seen, strings.Join(args[4:], " "))
		return inner(ctx, in, stdout, stderr, args...)
	}
	k.Inspect(context.Background())
	for _, call := range seen {
		readOnly := strings.HasPrefix(call, "version ") || strings.HasPrefix(call, "config get-contexts") ||
			strings.HasPrefix(call, "get ") || strings.HasPrefix(call, "auth can-i ")
		if !readOnly {
			t.Errorf("status ran %q, which is not a read", call)
		}
	}
}

func TestKubernetesInspectProblems(t *testing.T) {
	fail := func(message string) func(io.Writer, io.Writer) error {
		return func(_, stderr io.Writer) error { io.WriteString(stderr, message); return errors.New("exit status 1") }
	}
	for name, testCase := range map[string]struct {
		overrides map[string]func(io.Writer, io.Writer) error
		want      string
	}{
		"kubectl missing": {map[string]func(io.Writer, io.Writer) error{"version": func(_, _ io.Writer) error { return exec.ErrNotFound }}, "kubectl was not found"},
		"unknown context": {map[string]func(io.Writer, io.Writer) error{"config": func(stdout, _ io.Writer) error { io.WriteString(stdout, "other\n"); return nil }}, `no context "test-cluster"`},
		"cluster down": {map[string]func(io.Writer, io.Writer) error{"version": func(stdout, stderr io.Writer) error {
			io.WriteString(stdout, `{"clientVersion":{"gitVersion":"v1.28.1"}}`)
			io.WriteString(stderr, "Unable to connect to the server: dial tcp: refused")
			return errors.New("exit status 1")
		}}, "does not answer"},
		"namespace missing": {map[string]func(io.Writer, io.Writer) error{"get namespace": fail(`Error from server (NotFound): namespaces "builds" not found`)}, "never created for you"},
		"cannot exec":       {map[string]func(io.Writer, io.Writer) error{"auth": fail("no")}, "may not create pods, get pods, delete pods, create pods/exec"},
	} {
		t.Run(name, func(t *testing.T) {
			status := inspectCluster(testCase.overrides).Inspect(context.Background())
			if status.Ready || !strings.Contains(status.Problem, testCase.want) || status.Fix == "" {
				t.Fatalf("status = %+v, want a problem containing %q with a fix", status, testCase.want)
			}
		})
	}
}

func TestKubernetesInspectToleratesAnIdentityThatCannotReadNamespacesOrNodes(t *testing.T) {
	forbidden := func(_, stderr io.Writer) error {
		io.WriteString(stderr, "Error from server (Forbidden): cannot list resource")
		return errors.New("exit status 1")
	}
	status := inspectCluster(map[string]func(io.Writer, io.Writer) error{"get namespace": forbidden, "get nodes": forbidden}).Inspect(context.Background())
	if !status.Ready || status.NamespaceState != "unknown" || status.NodesNote == "" {
		t.Fatalf("status = %+v; an identity that can create pods is ready even when it cannot read namespaces or nodes", status)
	}
}

func TestKubernetesVersionSkew(t *testing.T) {
	for _, testCase := range []struct {
		client, server string
		warn           bool
	}{
		{"v1.28.1", "v1.28.3", false}, {"v1.29.0", "v1.28.3", false}, {"v1.27.0", "v1.28.3", false},
		{"v1.36.1", "v1.28.3", true}, {"v1.26.0", "v1.28.3", true}, {"", "v1.28.3", false}, {"v1.28.1", "v1.28+", false},
	} {
		if got := versionSkew(testCase.client, testCase.server); (got != "") != testCase.warn {
			t.Errorf("versionSkew(%q, %q) = %q, want a warning: %v", testCase.client, testCase.server, got, testCase.warn)
		}
	}
}

func TestKubernetesInboxIsCopiedOnceBeforeTheFirstCommand(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64")
	inbox := hostDirectory(t, nil)
	pod, err := runner.Start(context.Background(), "alpine", hostDirectory(t, nil), inbox)
	if err != nil {
		t.Fatal(err)
	}
	tarCalls := func() (count int) {
		for _, call := range cluster.calls {
			if strings.Contains(strings.Join(call, " "), "tar -xf - -C /inbox") {
				count++
			}
		}
		return count
	}
	if tarCalls() != 0 {
		t.Fatal("the inbox was copied at Start, while the build service still has it empty")
	}
	if err := os.WriteFile(filepath.Join(inbox, "late.txt"), []byte("late"), 0o644); err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if _, err := runner.Exec(context.Background(), pod, "true", nil); err != nil {
			t.Fatal(err)
		}
	}
	if got, err := os.ReadFile(cluster.podPath("/inbox/late.txt")); err != nil || string(got) != "late" {
		t.Errorf("late.txt in the pod = %q, %v", got, err)
	}
	if tarCalls() != 1 {
		t.Errorf("the inbox was copied %d times, want once", tarCalls())
	}
}

func TestKubernetesExecOfAnUnknownPodIsAnError(t *testing.T) {
	if _, err := newFakeCluster(t).kubernetes().ForPlatform("linux/amd64").Exec(context.Background(), "nope", "true", nil); err == nil {
		t.Fatal("running a command in a pod this program did not start was accepted")
	}
}

func TestKubernetesExecEnvKeepsValuesOutOfEveryCommandLine(t *testing.T) {
	cluster := newFakeCluster(t)
	runner := cluster.kubernetes().ForPlatform("linux/amd64").(interface {
		ExecEnv(context.Context, string, string, map[string]string, io.Writer) (string, error)
		Start(context.Context, string, string, string) (string, error)
	})
	pod, err := runner.Start(context.Background(), "registry.example/app:tag", hostDirectory(t, nil), hostDirectory(t, nil))
	if err != nil {
		t.Fatal(err)
	}
	const secret = "tok'en-with-a-quote"
	var seen string
	cluster.execHook = func(script string) (string, error) {
		seen = script
		// The credentials are in the pod's memory volume when the command's shell starts.
		written, err := os.ReadFile(cluster.podPath(credentialsDir + "/env"))
		if err != nil || !strings.Contains(string(written), "export ART_TOKEN='tok'\\''en-with-a-quote'") {
			t.Errorf("credential file = %q, %v", written, err)
		}
		return "ok", nil
	}
	if _, err := runner.ExecEnv(context.Background(), pod, "make publish", map[string]string{"ART_TOKEN": secret}, nil); err != nil {
		t.Fatal(err)
	}
	for _, call := range cluster.calls {
		if strings.Contains(strings.Join(call, " "), "tok'en") || strings.Contains(strings.Join(call, " "), "en-with-a-quote") {
			t.Errorf("a kubectl command line contains the value: %v", call)
		}
	}
	for _, manifest := range cluster.manifests {
		if encoded, _ := json.Marshal(manifest); strings.Contains(string(encoded), "en-with-a-quote") {
			t.Error("the pod manifest contains the value")
		}
	}
	file := credentialsDir + "/env"
	if !strings.HasPrefix(seen, ". "+file+"\nrm -f "+file+"\n") || !strings.HasSuffix(seen, "make publish") {
		t.Errorf("the command script should load the variables, delete the file, then run the stage's command: %q", seen)
	}
}

func TestKubernetesPodsOnlyGetTheCredentialVolumeOnLinux(t *testing.T) {
	cluster := newFakeCluster(t)
	linux := cluster.kubernetes().ForPlatform("linux/amd64").(kubernetesPlatform).podManifest("p", "img", "linux")
	windows := cluster.kubernetes().ForPlatform("windows/amd64").(kubernetesPlatform).podManifest("p", "img", "windows")
	has := func(manifest map[string]any) bool {
		encoded, _ := json.Marshal(manifest)
		return strings.Contains(string(encoded), `"medium":"Memory"`) && strings.Contains(string(encoded), credentialsDir)
	}
	if !has(linux) {
		t.Error("a Linux stage pod needs the memory-backed credentials volume")
	}
	if has(windows) {
		t.Error("a Windows stage pod must not get a Linux mount path")
	}
	if _, err := cluster.kubernetes().ForPlatform("windows/amd64").(kubernetesPlatform).ExecEnv(
		context.Background(), "pod", "dir", map[string]string{"A": "b"}, nil); err == nil || !strings.Contains(err.Error(), "Windows") {
		t.Errorf("a Windows pod should refuse credentials clearly, got %v", err)
	}
}

func TestCredentialScriptQuotesAnyValueForTheShell(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh on this machine")
	}
	values := map[string]string{
		"PLAIN": "abc", "QUOTE": `it's "quoted"`, "DOLLAR": "$HOME `id` $(id)", "MULTI": "line1\nline2", "SLASH": `a\b\`, "EMPTYISH": " ",
	}
	script, err := credentialScript(values)
	if err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(t.TempDir(), "env")
	if err := os.WriteFile(file, []byte(script), 0o600); err != nil {
		t.Fatal(err)
	}
	for name, want := range values {
		out, err := exec.Command(sh, "-c", `. "$1"; printf %s "$`+name+`"`, "sh", filepath.ToSlash(file)).CombinedOutput()
		if err != nil || string(out) != want {
			t.Errorf("%s read back as %q (%v), want %q", name, out, err, want)
		}
	}
	for _, bad := range []map[string]string{{"A B": "x"}, {"1A": "x"}, {"A=B": "x"}, {"OK": "a\x00b"}} {
		if _, err := credentialScript(bad); err == nil {
			t.Errorf("credentialScript accepted %v", bad)
		}
	}
}
