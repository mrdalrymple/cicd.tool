package execution

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"app/internal/build"
	"app/internal/product"
)

// Kubernetes runs each stage in its own pod, using the kubectl command line the
// way DockerCLI uses docker. It only runs stages: it never builds an image, and
// it never creates a namespace or changes the kubeconfig, passing --context and
// --namespace on every call.
//
// A pod cannot see this machine's directories, so Start copies the stage's
// source and inbox into the pod and CollectOutbox copies back only the files
// the stage declared as outputs. Both need `tar` in the stage image, and
// CollectOutbox also needs `find`. The inbox is not enforced as read-only.
type Kubernetes struct {
	Context   string
	Namespace string
	// Executable is kubectl, found on PATH when empty.
	Executable string
	// ReadyTimeout bounds how long a pod may take to start, which includes the
	// time to pull its image. Zero means five minutes.
	ReadyTimeout time.Duration
	PollEvery    time.Duration
	// LostAfter bounds how long the cluster may be out of reach while a stage
	// runs. Zero means ten minutes.
	LostAfter time.Duration

	// runKubectl is a seam for tests. The default runs Executable.
	runKubectl func(ctx context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error

	mu      sync.Mutex
	pods    map[string]*podFiles
	cluster string // the name of Context's cluster, once it was asked for
}

// podFiles is what a stage pod shares with the host: the workspace that is
// copied back on release, and the inbox, which the build service fills after
// Start, so it is copied in when the first command runs.
type podFiles struct {
	source, inbox string
	node          string // where the pod was scheduled; guarded by Kubernetes.mu
	inboxMu       sync.Mutex
	inboxCopied   bool
}

var _ interface {
	ForPlatform(string) build.StageRunner
} = (*Kubernetes)(nil)

// Labels on every stage pod, so pods left behind by a crash can be found with
// `kubectl get pods -l app.kubernetes.io/managed-by=<product>`.
const (
	podManagedByLabel = "app.kubernetes.io/managed-by"
	podComponentLabel = "app.kubernetes.io/component"
	podComponentStage = "stage"
	stageContainer    = "stage"
	// credentialsDir is a memory-backed volume in a Linux stage pod, for the
	// stage's credentials.
	credentialsDir = "/run/stage-credentials"
)

type kubernetesPlatform struct {
	k        *Kubernetes
	platform string
	// workspace is where the stage's files are; empty means the usual place.
	workspace string
}

func (k *Kubernetes) ForPlatform(platform string) build.StageRunner {
	return kubernetesPlatform{k: k, platform: platform}
}

func (p kubernetesPlatform) workspacePath() string {
	if p.workspace != "" {
		return p.workspace
	}
	return dockerWorkspacePath(p.platform)
}

// withWorkspace returns this runner with stages' files at another directory. It
// refuses what a pod cannot do, so that a build is held before anything runs.
func (p kubernetesPlatform) withWorkspace(directory string) (kubernetesPlatform, error) {
	targetOS, err := p.targetOS()
	if err != nil {
		return p, err
	}
	if targetOS == "windows" {
		return p, fmt.Errorf("a signer for %s cannot run in Kubernetes yet, because a Windows pod cannot be given its settings; use a Linux signer, or a server that runs stages with Docker", p.platform)
	}
	// The files directory is copied out of the pod whole, so what the runner
	// keeps in the pod, credentials included, must never be in it.
	for _, reserved := range []string{controlDir, credentialsDir} {
		if directory != "" && pathsOverlap(path.Clean(directory), reserved) {
			return p, fmt.Errorf("the signer's directory %q cannot be used in Kubernetes, where %s has a use of its own; choose another", directory, reserved)
		}
	}
	p.workspace = directory
	return p, nil
}

func pathsOverlap(a, b string) bool {
	a, b = strings.TrimSuffix(a, "/")+"/", strings.TrimSuffix(b, "/")+"/"
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

func (k *Kubernetes) executable() string {
	if k.Executable != "" {
		return k.Executable
	}
	return "kubectl"
}

// scoped puts the cluster and namespace on a command, so nothing depends on the
// kubeconfig's current context.
func (k *Kubernetes) scoped(args ...string) []string {
	return append([]string{"--context", k.Context, "--namespace", k.Namespace}, args...)
}

func (k *Kubernetes) run(ctx context.Context, in io.Reader, stdout, stderr io.Writer, args ...string) error {
	full := k.scoped(args...)
	if k.runKubectl != nil {
		return k.runKubectl(ctx, in, stdout, stderr, full...)
	}
	command := exec.CommandContext(ctx, k.executable(), full...)
	detachConsole(command)
	command.Stdin, command.Stdout, command.Stderr = in, stdout, stderr
	return command.Run()
}

// capture runs kubectl and returns its standard output; the error carries its
// standard error, which is where kubectl explains itself.
func (k *Kubernetes) capture(ctx context.Context, in io.Reader, args ...string) ([]byte, error) {
	var stdout, stderr bytes.Buffer
	if err := k.run(ctx, in, &stdout, &stderr, args...); err != nil {
		return stdout.Bytes(), k.commandError(args, err, stderr.String())
	}
	return stdout.Bytes(), nil
}

func (k *Kubernetes) commandError(args []string, err error, stderr string) error {
	return fmt.Errorf("kubectl %s: %w: %s", strings.Join(args, " "), err, strings.TrimSpace(stderr))
}

func withStderr(err error, stderr string) error {
	if stderr = strings.TrimSpace(stderr); stderr != "" {
		return fmt.Errorf("%w: %s", err, stderr)
	}
	return err
}

func (p kubernetesPlatform) targetOS() (string, error) { return dockerPlatformOS(p.platform) }

// podPermissions is what running a stage needs, as `kubectl auth can-i` takes
// it: create a pod, watch it start, run commands in it, and remove it.
var podPermissions = [][]string{
	{"create", "pods"},
	{"get", "pods"},
	{"delete", "pods"},
	{"create", "pods", "--subresource=exec"},
}

// CheckBuildReadiness checks that the configured cluster answers and that this
// identity may do everything a stage needs. It changes nothing.
func (p kubernetesPlatform) CheckBuildReadiness(ctx context.Context) error {
	if _, err := p.targetOS(); err != nil {
		return err
	}
	for _, permission := range podPermissions {
		output, err := p.k.capture(ctx, nil, append([]string{"auth", "can-i"}, permission...)...)
		answer := strings.TrimSpace(string(output))
		if err != nil && answer != "no" {
			return fmt.Errorf("the Kubernetes cluster for context %q is not usable: %w", p.k.Context, err)
		}
		if answer != "yes" {
			return fmt.Errorf("context %q may not %s in namespace %q; stages need permission to create, get and delete pods and to exec into them",
				p.k.Context, strings.Join(permission, " "), p.k.Namespace)
		}
	}
	return nil
}

func (p kubernetesPlatform) Start(ctx context.Context, image, source, inbox string) (string, error) {
	targetOS, err := p.targetOS()
	if err != nil {
		return "", err
	}
	name, err := newPodName()
	if err != nil {
		return "", err
	}
	manifest, err := json.Marshal(p.podManifest(name, image, targetOS))
	if err != nil {
		return "", err
	}
	if _, err := p.k.capture(ctx, bytes.NewReader(manifest), "create", "-f", "-"); err != nil {
		return "", fmt.Errorf("create stage pod: %w", err)
	}
	p.k.remember(name, source, inbox)
	fail := func(err error) (string, error) {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		// What is not known about the place must not hide why the pod failed.
		host, _ := p.Locate(cleanup, name)
		_ = p.Remove(cleanup, name)
		return "", &build.StartError{Host: host, Err: err}
	}
	if err := p.waitUntilRunning(ctx, name, image); err != nil {
		return fail(err)
	}
	// The inbox is deliberately not copied yet: the build service creates it empty
	// before Start and fills it afterwards (a bind mount shows later writes, a
	// copy does not), so it goes in with the first Exec.
	if err := p.copyIn(ctx, name, source, p.workspacePath()); err != nil {
		return fail(err)
	}
	return name, nil
}

// copyInbox copies the host inbox into the pod once, just before the first command.
func (p kubernetesPlatform) copyInbox(ctx context.Context, pod string) error {
	files, ok := p.k.filesOf(pod)
	if !ok {
		return fmt.Errorf("stage pod %s is not one this program started", pod)
	}
	files.inboxMu.Lock()
	defer files.inboxMu.Unlock()
	if files.inboxCopied {
		return nil
	}
	if err := p.copyIn(ctx, pod, files.inbox, build.InboxRoot(p.platform)); err != nil {
		return err
	}
	files.inboxCopied = true
	return nil
}

func newPodName() (string, error) {
	random := make([]byte, 5)
	if _, err := rand.Read(random); err != nil {
		return "", fmt.Errorf("name stage pod: %w", err)
	}
	return product.Name + "-stage-" + hex.EncodeToString(random), nil
}

func (k *Kubernetes) remember(pod, source, inbox string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.pods == nil {
		k.pods = make(map[string]*podFiles)
	}
	k.pods[pod] = &podFiles{source: source, inbox: inbox}
}

func (k *Kubernetes) scheduled(pod, node string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if files := k.pods[pod]; files != nil && node != "" {
		files.node = node
	}
}

// Locate implements build.StageLocator. The node is the one seen while the pod
// started, so this asks the cluster nothing, and needs no more permissions.
func (p kubernetesPlatform) Locate(ctx context.Context, pod string) (build.StageHost, error) {
	host := build.StageHost{Namespace: p.k.Namespace, Pod: pod}
	p.k.mu.Lock()
	if files := p.k.pods[pod]; files != nil {
		host.Machine = files.node
	}
	p.k.mu.Unlock()
	var err error
	host.Cluster, err = p.k.clusterName(ctx)
	return host, err
}

// clusterName is what the kubeconfig calls the cluster of the context, which is
// often named differently.
func (k *Kubernetes) clusterName(ctx context.Context) (string, error) {
	k.mu.Lock()
	known := k.cluster
	k.mu.Unlock()
	if known != "" {
		return known, nil
	}
	output, err := k.capture(ctx, nil, "config", "view", "--minify", "--output", "jsonpath={.contexts[0].context.cluster}")
	if err != nil {
		return "", fmt.Errorf("read the cluster's name: %w", err)
	}
	name := strings.TrimSpace(string(output))
	if name == "" {
		return "", fmt.Errorf("the kubeconfig names no cluster for context %q", k.Context)
	}
	k.mu.Lock()
	k.cluster = name
	k.mu.Unlock()
	return name, nil
}

func (k *Kubernetes) forget(pod string) {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.pods, pod)
}

func (k *Kubernetes) filesOf(pod string) (*podFiles, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	files, ok := k.pods[pod]
	return files, ok
}

// podManifest describes a pod that waits for work: for the script Launch gives
// it, or, where stages are not continued, for Exec, like the Docker backend's
// container. The pod is not privileged and has no service
// account token, and it is scheduled onto a node of the stage's platform.
func (p kubernetesPlatform) podManifest(name, image, targetOS string) map[string]any {
	workspace, inbox := p.workspacePath(), build.InboxRoot(p.platform)
	command := []string{"sh", "-c", "while :; do sleep 3600; done"}
	if p.Continues() {
		command = []string{"sh", "-c", supervisorScript(abandonedAfter)}
	}
	if targetOS == "windows" {
		command = []string{"cmd.exe", "/S", "/C", "ping -t 127.0.0.1 >NUL"}
	}
	selector := map[string]string{"kubernetes.io/os": targetOS}
	if parsed, err := ParsePlatform(p.platform); err == nil {
		selector["kubernetes.io/arch"] = parsed.Arch
	}
	mounts := []map[string]string{
		{"name": "workspace", "mountPath": workspace},
		{"name": "inbox", "mountPath": inbox},
	}
	volumes := []map[string]any{
		{"name": "workspace", "emptyDir": map[string]any{}},
		{"name": "inbox", "emptyDir": map[string]any{}},
	}
	if p.Continues() {
		mounts = append(mounts, map[string]string{"name": "control", "mountPath": controlDir})
		volumes = append(volumes, map[string]any{"name": "control", "emptyDir": map[string]any{}})
	}
	if targetOS != "windows" {
		mounts = append(mounts, map[string]string{"name": "credentials", "mountPath": credentialsDir})
		volumes = append(volumes, map[string]any{"name": "credentials", "emptyDir": map[string]any{"medium": "Memory"}})
	}
	return map[string]any{
		"apiVersion": "v1", "kind": "Pod",
		"metadata": map[string]any{"name": name, "labels": map[string]string{
			podManagedByLabel: product.Name, podComponentLabel: podComponentStage}},
		"spec": map[string]any{
			"restartPolicy":                "Never",
			"automountServiceAccountToken": false,
			"nodeSelector":                 selector,
			"containers": []map[string]any{{
				"name": stageContainer, "image": image, "command": command, "workingDir": workspace,
				// Copied files belong to root, which Git otherwise rejects as "dubious ownership".
				"env": []map[string]string{
					{"name": "GIT_CONFIG_COUNT", "value": "1"},
					{"name": "GIT_CONFIG_KEY_0", "value": "safe.directory"},
					{"name": "GIT_CONFIG_VALUE_0", "value": "*"},
				},
				"volumeMounts": mounts,
			}},
			"volumes": volumes,
		},
	}
}

type podStatus struct {
	Metadata struct {
		DeletionTimestamp string `json:"deletionTimestamp"`
	} `json:"metadata"`
	Spec struct {
		NodeName string `json:"nodeName"`
	} `json:"spec"`
	Status struct {
		Phase      string `json:"phase"`
		Reason     string `json:"reason"`
		Conditions []struct {
			Type, Status, Reason, Message string
		} `json:"conditions"`
		ContainerStatuses []struct {
			Ready bool `json:"ready"`
			State struct {
				Waiting struct {
					Reason  string `json:"reason"`
					Message string `json:"message"`
				} `json:"waiting"`
				Terminated struct {
					Reason   string `json:"reason"`
					ExitCode int    `json:"exitCode"`
				} `json:"terminated"`
			} `json:"state"`
		} `json:"containerStatuses"`
	} `json:"status"`
}

// pullFailures are container states that will not fix themselves, so waiting
// longer only delays the error.
var pullFailures = map[string]bool{
	"ErrImagePull": true, "ImagePullBackOff": true, "InvalidImageName": true,
	"ErrImageNeverPull": true, "CreateContainerConfigError": true,
	"CreateContainerError": true, "RunContainerError": true,
}

func (p kubernetesPlatform) waitUntilRunning(ctx context.Context, name, image string) error {
	timeout, every := p.k.ReadyTimeout, p.k.PollEvery
	if timeout == 0 {
		timeout = 5 * time.Minute
	}
	if every == 0 {
		every = 2 * time.Second
	}
	deadline := time.Now().Add(timeout)
	last := "waiting to be scheduled"
	for {
		output, err := p.k.capture(ctx, nil, "get", "pod", name, "--output", "json")
		if err != nil {
			return fmt.Errorf("check stage pod %s: %w", name, err)
		}
		var pod podStatus
		if err := json.Unmarshal(output, &pod); err != nil {
			return fmt.Errorf("read stage pod %s status: %w", name, err)
		}
		p.k.scheduled(name, pod.Spec.NodeName)
		switch pod.Status.Phase {
		case "Failed", "Succeeded":
			return fmt.Errorf("stage pod %s ended before it ran anything (phase %s)", name, pod.Status.Phase)
		}
		ready := pod.Status.Phase == "Running" && len(pod.Status.ContainerStatuses) > 0
		for _, container := range pod.Status.ContainerStatuses {
			ready = ready && container.State.Waiting.Reason == "" && container.Ready
			if reason := container.State.Waiting.Reason; reason != "" {
				last = reason + ": " + container.State.Waiting.Message
				if pullFailures[reason] {
					return fmt.Errorf("stage pod %s cannot start image %q (%s). The cluster pulls images from a registry and cannot see ones "+
						"the local Docker engine built: if this image was built locally, it has to be in a registry the cluster can reach, "+
						"so set images.push in the control repo, with an images.prefix that names a registry the cluster can reach, to have builds push them",
						name, image, strings.TrimSpace(last))
				}
			}
		}
		for _, condition := range pod.Status.Conditions {
			if condition.Type == "PodScheduled" && condition.Status == "False" {
				last = condition.Reason + ": " + condition.Message
			}
		}
		if ready {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("stage pod %s was not running after %s (%s)", name, timeout, strings.TrimSpace(last))
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(every):
		}
	}
}

// copyIn streams a host directory into the pod's directory with tar.
func (p kubernetesPlatform) copyIn(ctx context.Context, pod, from, to string) error {
	reader, writer := io.Pipe()
	go func() { writer.CloseWithError(archiveDirectory(writer, from, runtime.GOOS == "windows")) }()
	var stderr bytes.Buffer
	err := p.k.run(ctx, reader, io.Discard, &stderr, "exec", "-i", pod, "-c", stageContainer, "--", "tar", "-xf", "-", "-C", to)
	reader.CloseWithError(io.ErrClosedPipe)
	if err != nil {
		return fmt.Errorf("copy %s into stage pod %s (the stage image needs `tar`): %w", from, pod, withStderr(err, stderr.String()))
	}
	return nil
}

func (p kubernetesPlatform) Exec(ctx context.Context, pod, command string, live io.Writer) (string, error) {
	return p.ExecEnv(ctx, pod, command, nil, live)
}

var envVariable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

// shellQuote quotes text for a POSIX shell, which then reads it as written.
func shellQuote(text string) string {
	return "'" + strings.ReplaceAll(text, "'", `'\''`) + "'"
}

// credentialScript turns variables into `export` lines. Each value is single
// quoted, so the shell reads it back as written.
func credentialScript(env map[string]string) (string, error) {
	names := make([]string, 0, len(env))
	for name := range env {
		names = append(names, name)
	}
	slices.Sort(names)
	var script strings.Builder
	for _, name := range names {
		if !envVariable.MatchString(name) {
			return "", fmt.Errorf("invalid environment variable name %q", name)
		}
		if strings.ContainsRune(env[name], 0) {
			return "", fmt.Errorf("the value of %s contains a NUL byte, which an environment variable cannot hold", name)
		}
		script.WriteString("export " + name + "=" + shellQuote(env[name]) + "\n")
	}
	return script.String(), nil
}

// ExecEnv runs the command with environment variables set, which kubectl exec
// cannot do and a running pod's environment cannot change. The values travel on
// kubectl's standard input into a file in a memory-backed volume, which the
// command's own shell reads and deletes before the stage's script starts. So a
// value is in no kubectl argument, pod spec or cluster object, only in the
// pod's memory, and the file lasts for the moment between the two calls.
// Linux pods only: this has not been written for a Windows pod.
func (p kubernetesPlatform) ExecEnv(ctx context.Context, pod, command string, env map[string]string, live io.Writer) (string, error) {
	targetOS, err := p.targetOS()
	if err != nil {
		return "", err
	}
	if len(env) > 0 && targetOS == "windows" {
		return "", fmt.Errorf("stage pod %s runs Windows, and giving a Windows pod a stage's credentials is not implemented", pod)
	}
	if err := p.copyInbox(ctx, pod); err != nil {
		return "", err
	}
	args := []string{"exec", pod, "-c", stageContainer, "--"}
	if targetOS == "windows" {
		args = append(args, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Set-Location '"+p.workspacePath()+"'\n"+command)
	} else {
		script := "cd " + shellQuote(p.workspacePath()) + "\n" + command
		if len(env) > 0 {
			file := credentialsDir + "/env"
			exports, err := credentialScript(env)
			if err != nil {
				return "", err
			}
			var stderr bytes.Buffer
			err = p.k.run(ctx, strings.NewReader(exports), io.Discard, &stderr,
				"exec", "-i", pod, "-c", stageContainer, "--", "sh", "-c", "umask 077; cat > "+file)
			if err != nil {
				return "", fmt.Errorf("give stage pod %s its credentials: %w", pod, withStderr(err, stderr.String()))
			}
			script = ". " + file + "\nrm -f " + file + "\n" + script
		}
		args = append(args, "sh", "-ec", script)
	}
	// One writer for both streams keeps the stage's output in the order it was written.
	var output bytes.Buffer
	target := withLive(&output, live)
	if err := p.k.run(ctx, nil, target, target, args...); err != nil {
		return output.String(), fmt.Errorf("execute command in stage pod: %w", err)
	}
	return output.String(), nil
}

// ReleaseWorkspace has nothing to do: the pod never writes to the host, so
// there is nothing to make removable.
func (p kubernetesPlatform) ReleaseWorkspace(context.Context, string) error {
	return nil
}

// CollectOutbox copies the files that match the outbox patterns out of the pod
// into a directory next to the host source, and returns it. Nothing else is
// copied, and the host source is left as it was. The pod's file names are
// listed and matched here with the same rules as the host (path.Match), so a
// pattern means the same thing whichever backend runs the stage.
//
// From a Linux pod it is repeated when the connection fails, and a few times
// when what arrived is not complete: kubectl can report success although the
// list of files it was given, or part of an answer, was lost, and that must not
// look like a stage that made no outputs.
func (p kubernetesPlatform) CollectOutbox(ctx context.Context, pod string, patterns []string) (string, error) {
	files, ok := p.k.filesOf(pod)
	if !ok {
		return "", fmt.Errorf("stage pod %s has no recorded host workspace to collect into", pod)
	}
	root := files.source + ".outbox"
	if !p.Continues() {
		_, err := p.collect(ctx, pod, root, patterns)
		if err != nil {
			return "", err
		}
		return root, nil
	}
	var failed error
	incomplete := 0
	if err := p.reach(ctx, pod, func() error {
		answered, err := p.collect(ctx, pod, root, patterns)
		if failed = err; err == nil || !answered {
			return err
		}
		if incomplete++; incomplete == collectAttempts {
			return errRemote // give up; failed says why
		}
		return err
	}); err != nil {
		if errors.Is(err, errRemote) {
			err = failed
		}
		return "", err
	}
	return root, nil
}

const collectAttempts = 3

// collect copies the outbox once. answered is false when the pod could not be
// reached, as opposed to an answer that was wrong or incomplete.
func (p kubernetesPlatform) collect(ctx context.Context, pod, root string, patterns []string) (answered bool, err error) {
	if err := os.RemoveAll(root); err != nil {
		return true, err
	}
	if err := os.MkdirAll(root, 0o755); err != nil {
		return true, err
	}
	names, answered, err := p.listWorkspace(ctx, pod)
	if err != nil {
		return answered, err
	}
	matched, err := matchOutbox(names, patterns)
	if err != nil || len(matched) == 0 {
		return true, err
	}
	reader, writer := io.Pipe()
	var stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		err := p.k.run(ctx, strings.NewReader("./"+strings.Join(matched, "\n./")+"\n"), writer, &stderr,
			"exec", "-i", pod, "-c", stageContainer, "--", "tar", "-cf", "-", "-C", p.workspacePath(), "-T", "-")
		writer.CloseWithError(err)
		done <- err
	}()
	extractErr := extractArchive(reader, root)
	if extractErr == nil {
		// GNU tar pads its archive past the end marker, where extraction stops.
		// Closing the pipe with that unread would fail a copy that succeeded.
		_, _ = io.Copy(io.Discard, reader)
	}
	reader.CloseWithError(io.ErrClosedPipe)
	runErr := <-done
	// An extraction that fails by itself also makes kubectl fail, on the closed
	// pipe. Only an extraction error that carries kubectl's is kubectl's fault.
	if extractErr != nil && (runErr == nil || !errors.Is(extractErr, runErr)) {
		return true, fmt.Errorf("copy the outbox out of stage pod %s: %w", pod, extractErr)
	}
	if runErr != nil {
		runErr = execError(ctx, runErr, stderr.String())
		return errors.Is(runErr, errRemote), fmt.Errorf("copy the outbox out of stage pod %s: %w", pod, runErr)
	}
	wanted := make(map[string]bool, len(matched))
	for _, name := range matched {
		wanted[name] = true
	}
	for _, name := range names {
		// A file is part of the outbox when it or a directory above it matched.
		top := name
		for !wanted[top] && top != "." {
			top = path.Dir(top)
		}
		if top == "." {
			continue
		}
		if _, err := os.Lstat(filepath.Join(root, filepath.FromSlash(name))); err != nil {
			return true, fmt.Errorf("the outbox copied out of stage pod %s is incomplete: %w", pod, err)
		}
	}
	return true, nil
}

// listWorkspace returns every path under the pod's workspace, relative to it
// and slash separated. Directories are included so a pattern may name one.
// answered is as in collect.
func (p kubernetesPlatform) listWorkspace(ctx context.Context, pod string) (names []string, answered bool, err error) {
	targetOS, err := p.targetOS()
	if err != nil {
		return nil, true, err
	}
	mark, err := newMark()
	if err != nil {
		return nil, true, err
	}
	args := []string{"exec", pod, "-c", stageContainer, "--"}
	if targetOS == "windows" {
		// Unverified against a real Windows node.
		args = append(args, "powershell.exe", "-NoProfile", "-NonInteractive", "-Command",
			"Set-Location '"+p.workspacePath()+"'; Get-ChildItem -Recurse -Force -Name | ForEach-Object { $_ + [char]0 }")
	} else {
		args = append(args, "sh", "-ec", "cd "+shellQuote(p.workspacePath())+" && find . -mindepth 1 -print0 && printf "+mark)
	}
	var output, stderr bytes.Buffer
	if err := p.k.run(ctx, nil, &output, &stderr, args...); err != nil {
		err = execError(ctx, err, stderr.String())
		return nil, errors.Is(err, errRemote), fmt.Errorf("list the workspace of stage pod %s (the stage image needs `find`): %w", pod, err)
	}
	listing := output.String()
	if targetOS != "windows" {
		var complete bool
		if listing, complete = strings.CutSuffix(listing, mark); !complete {
			return nil, true, fmt.Errorf("the list of files from stage pod %s was cut short", pod)
		}
	}
	for name := range strings.SplitSeq(listing, "\x00") {
		if targetOS == "windows" {
			name = strings.ReplaceAll(strings.TrimSpace(name), `\`, "/")
		} else {
			// A Linux file name may hold a backslash or spaces, so it is taken as is.
			name = strings.TrimPrefix(name, "./")
		}
		if name == "" {
			continue
		}
		if strings.Contains(name, "\n") {
			return nil, true, fmt.Errorf("stage pod %s has a file name with a line break (%q), which the outbox copy cannot carry", pod, name)
		}
		names = append(names, name)
	}
	return names, true, nil
}

func (p kubernetesPlatform) Remove(ctx context.Context, pod string) error {
	defer p.k.forget(pod)
	if _, err := p.k.capture(ctx, nil, "delete", "pod", pod, "--ignore-not-found", "--now", "--wait=false"); err != nil {
		return fmt.Errorf("remove stage pod %q: %w", pod, err)
	}
	return nil
}
