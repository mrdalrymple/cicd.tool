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
	"regexp"
	"strconv"
	"strings"
	"time"

	"app/internal/build"
)

// A Linux stage pod runs its steps itself (build.StageContinuer): its main
// process, the supervisor, waits for a script, runs it, and keeps the output and
// the exit status in files. This program only looks at those files, in short
// `kubectl exec` calls, so neither a lost connection nor a restarted server
// touches the steps.

// podFormat is the version of the agreement between this program and a pod: the
// supervisor, the files below and what is in them. Raise it when a pod started
// by an older program could no longer be followed; such a stage is then run again.
const podFormat = 1

const (
	// controlDir holds the files below, outside the workspace so that no outbox
	// pattern matches them.
	controlDir = "/run/stage-control"
	scriptFile = controlDir + "/script"
	logFile    = controlDir + "/log"
	statusFile = controlDir + "/status"
	// contactFile changes whenever a server looks at the pod.
	contactFile = controlDir + "/contact"

	credentialsFile = credentialsDir + "/env"

	// abandonedAfter is how long a pod waits for a server before it ends itself.
	abandonedAfter = 24 * time.Hour
	// lostAfter is how long the cluster may be out of reach before the server
	// gives up on a stage.
	lostAfter = 10 * time.Minute
	// callTimeout bounds one short call, so that a dead connection is noticed.
	callTimeout = 2 * time.Minute
	// logChunk is the most output one call reads.
	logChunk = 8 << 20

	// uploadEnd is the last line of a complete upload.
	uploadEnd = "# end of upload"
)

// supervisorScript is the main process of a stage pod. The steps run in a shell
// of their own, so nothing they do to it (exit, traps) ends this one. It has no
// clock to rely on in every image, so it counts its own one-second pauses. A
// step may kill its whole process group (trap 'kill 0' EXIT), and with it the
// shell that would write the status; the supervisor then writes it as killed.
func supervisorScript(abandoned time.Duration) string {
	return fmt.Sprintf(`steps= last= idle=0
while [ "$idle" -lt %d ]; do
  if [ -z "$steps" ]; then
    if [ -e %[2]s ]; then
      ( sh -e %[2]s </dev/null >%[3]s 2>&1; echo "$?" >%[4]s.tmp; mv %[4]s.tmp %[4]s ) &
      steps=$!
    fi
  elif [ ! -e %[4]s ] && ! kill -0 "$steps" 2>/dev/null && [ ! -e %[4]s ]; then
    echo 143 >%[4]s.tmp; mv %[4]s.tmp %[4]s
  fi
  sleep 1
  idle=$((idle+1))
  now=
  if [ -e %[5]s ]; then read -r now <%[5]s || :; fi
  if [ "$now" != "$last" ]; then last=$now idle=0; fi
done
echo "no server has asked for this stage for a long time; ending"
exit 1`, int(abandoned/time.Second), scriptFile, logFile, statusFile, contactFile)
}

// podHandle is what is needed to find a pod again. It is stored in the database.
type podHandle struct {
	Format    int    `json:"format"`
	Context   string `json:"context"`
	Namespace string `json:"namespace"`
	Pod       string `json:"pod"`
}

var _ build.StageContinuer = kubernetesPlatform{}

// Continues is true for Linux pods. It is the one place that chooses between
// continuing a stage and running it again after a restart; when it is false the
// pod idles and Exec runs the steps, as in Docker.
func (p kubernetesPlatform) Continues() bool {
	targetOS, err := p.targetOS()
	return err == nil && targetOS == "linux"
}

func (p kubernetesPlatform) Handle(pod string) (string, error) {
	encoded, err := json.Marshal(podHandle{Format: podFormat, Context: p.k.Context, Namespace: p.k.Namespace, Pod: pod})
	return string(encoded), err
}

// errRemote marks an error the command in the pod reported, as opposed to a
// failure to reach the pod.
var errRemote = errors.New("the command in the pod failed")

var remoteExit = regexp.MustCompile(`command terminated with exit code (\d+)`)

// podShell runs a short shell command in the pod. Only an error that wraps
// errRemote says that the command itself ran and failed.
func (p kubernetesPlatform) podShell(ctx context.Context, pod, script string, in io.Reader) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	args := []string{"exec", pod, "-c", stageContainer, "--", "sh", "-c", script}
	if in != nil {
		args = append([]string{"exec", "-i"}, args[1:]...)
	}
	var stdout, stderr bytes.Buffer
	err := p.k.run(ctx, in, &stdout, &stderr, args...)
	if err == nil {
		return stdout.Bytes(), nil
	}
	return stdout.Bytes(), execError(ctx, err, stderr.String())
}

// execError adds what kubectl said to the error of an exec call, and marks it
// with errRemote when it is the command's own.
func execError(ctx context.Context, err error, stderr string) error {
	err = withStderr(err, stderr)
	// kubectl says this when the command's own exit status came back. Above 128
	// the command was killed, which is what happens when the pod is ending.
	if match := remoteExit.FindStringSubmatch(stderr); match != nil && ctx.Err() == nil {
		if code, convErr := strconv.Atoi(match[1]); convErr == nil && code <= 128 {
			err = fmt.Errorf("%w: %w", errRemote, err)
		}
	}
	return err
}

// podEnded says why a pod can no longer run anything, or "" while it can.
func (p kubernetesPlatform) podEnded(ctx context.Context, pod string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	output, err := p.k.capture(ctx, nil, "get", "pod", pod, "--ignore-not-found", "--output", "json")
	if err != nil {
		return "", err
	}
	if len(bytes.TrimSpace(output)) == 0 {
		return "it no longer exists", nil
	}
	var state podStatus
	if err := json.Unmarshal(output, &state); err != nil {
		return "", fmt.Errorf("read stage pod %s status: %w", pod, err)
	}
	if state.Metadata.DeletionTimestamp != "" {
		return "it is being deleted", nil
	}
	reason := state.Status.Reason
	for _, container := range state.Status.ContainerStatuses {
		if ended := container.State.Terminated; ended.Reason != "" {
			return fmt.Sprintf("its container ended (%s, exit code %d)", ended.Reason, ended.ExitCode), nil
		}
	}
	if state.Status.Phase == "Failed" || state.Status.Phase == "Succeeded" {
		return strings.TrimSpace("it ended (phase " + state.Status.Phase + ") " + reason), nil
	}
	return "", nil
}

// errPodEnded means that a pod is gone or can no longer run anything.
var errPodEnded = errors.New("the stage pod ended")

// reach repeats a call until it reaches the pod. It gives up when the call was
// answered with an error, when the pod has ended, or when the cluster has been
// out of reach for lostAfter.
func (p kubernetesPlatform) reach(ctx context.Context, pod string, call func() error) error {
	limit := p.k.LostAfter
	if limit == 0 {
		limit = lostAfter
	}
	since := time.Now()
	for {
		err := call()
		if err == nil {
			return nil
		}
		if ctx.Err() != nil { // stopping is what broke the call
			return ctx.Err()
		}
		if errors.Is(err, errRemote) {
			return err
		}
		if ended, stateErr := p.podEnded(ctx, pod); stateErr == nil && ended != "" {
			return fmt.Errorf("%w: %s", errPodEnded, ended)
		}
		if time.Since(since) >= limit {
			return fmt.Errorf("stage pod %s could not be reached for %s: %w", pod, limit, err)
		}
		if err := p.k.pause(ctx); err != nil {
			return err
		}
	}
}

func (k *Kubernetes) pause(ctx context.Context) error {
	every := k.PollEvery
	if every == 0 {
		every = 2 * time.Second
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(every):
		return nil
	}
}

// upload writes a shell file into the pod, readable only by its user. kubectl can
// report success for input that never arrived (seen with real clusters: an empty
// file), so the pod checks that the last line is there, and an incomplete upload
// is repeated like a failed connection.
func (p kubernetesPlatform) upload(ctx context.Context, pod, file, content string) error {
	return p.reach(ctx, pod, func() error {
		answer, err := p.podShell(ctx, pod, "umask 077; cat > "+file+`; if [ "$(tail -n 1 `+file+`)" = "`+uploadEnd+`" ]; then echo complete; else echo incomplete; fi`,
			strings.NewReader(content+"\n"+uploadEnd))
		if err == nil && string(answer) != "complete\n" {
			err = fmt.Errorf("the upload of %s was cut short", file)
		}
		return err
	})
}

// Launch gives the pod its credentials and its script. The script counts as
// given once it has its final name, which happens in one step and only once, so
// every call here can be repeated when the connection fails. The credentials go
// into a memory-backed file, from kubectl's standard input, and stay there until
// the pod is removed: a server that picks the stage up needs the values to hide
// them in the output, and may not be able to resolve the same ones again.
func (p kubernetesPlatform) Launch(ctx context.Context, pod, command string, env map[string]string) error {
	if err := p.copyInbox(ctx, pod); err != nil {
		return err
	}
	exports, err := credentialScript(env)
	if err != nil {
		return err
	}
	// The first line keeps the values in a form that needs no shell to read.
	values := make(map[string][]byte, len(env))
	for name, value := range env {
		values[name] = []byte(value)
	}
	encoded, err := json.Marshal(values)
	if err != nil {
		return err
	}
	script := ". " + credentialsFile + "\ncd " + shellQuote(p.workspacePath()) + "\n" + command
	shell := func(script string) func() error {
		return func() error {
			return p.reach(ctx, pod, func() error {
				_, err := p.podShell(ctx, pod, script, nil)
				return err
			})
		}
	}
	for _, step := range []struct {
		what string
		run  func() error
	}{
		{"check the tools of", shell(`for tool in cat head mv sleep tail; do command -v "$tool" >/dev/null || { echo "the stage image needs $tool" >&2; exit 1; }; done`)},
		{"give credentials to", func() error { return p.upload(ctx, pod, credentialsFile, "#"+string(encoded)+"\n"+exports) }},
		{"give the steps to", func() error { return p.upload(ctx, pod, scriptFile+".new", script) }},
		{"start the steps in", shell("[ -e " + scriptFile + " ] || mv " + scriptFile + ".new " + scriptFile)},
	} {
		if err := step.run(); err != nil {
			return fmt.Errorf("%s stage pod %s: %w", step.what, pod, err)
		}
	}
	return nil
}

// Follow reads the pod's log until the steps have ended.
func (p kubernetesPlatform) Follow(ctx context.Context, pod string, live io.Writer) (string, error) {
	var output bytes.Buffer
	target := withLive(&output, live)
	for {
		var chunk []byte
		var status string
		if err := p.reach(ctx, pod, func() (err error) {
			chunk, status, err = p.readLog(ctx, pod, output.Len())
			return err
		}); err != nil {
			return output.String(), fmt.Errorf("follow stage pod %s: %w", pod, err)
		}
		if _, err := target.Write(chunk); err != nil {
			return output.String(), err
		}
		if len(chunk) == logChunk {
			continue // there is more to read
		}
		switch status {
		case "":
		case "0":
			return output.String(), nil
		default:
			return output.String(), fmt.Errorf("the steps in stage pod %s ended with exit status %s", pod, status)
		}
		if err := p.k.pause(ctx); err != nil {
			return output.String(), err
		}
	}
}

// newMark makes a text that ends one answer, to show that it is complete.
func newMark() (string, error) {
	random := make([]byte, 8)
	_, err := rand.Read(random)
	return hex.EncodeToString(random), err
}

// readLog returns the next part of the log, and the exit status once the steps
// have ended. The status is read before the log, so with a status the log is
// complete. The answer ends with a line made for this call: kubectl can report
// success for output that was cut short.
func (p kubernetesPlatform) readLog(ctx context.Context, pod string, offset int) ([]byte, string, error) {
	mark, err := newMark()
	if err != nil {
		return nil, "", err
	}
	answer, err := p.podShell(ctx, pod, fmt.Sprintf(
		`echo %[1]s >%[2]s; status=; if [ -e %[3]s ]; then read -r status <%[3]s; fi; `+
			`if [ -e %[4]s ]; then tail -c +%[5]d %[4]s | head -c %[6]d; fi; printf '\n%[1]s %%s.' "$status"`,
		mark, contactFile, statusFile, logFile, offset+1, logChunk), nil)
	if err != nil {
		return nil, "", err
	}
	index := bytes.LastIndex(answer, []byte("\n"+mark+" "))
	if index < 0 || answer[len(answer)-1] != '.' {
		return nil, "", fmt.Errorf("the answer from stage pod %s was cut short", pod)
	}
	status := string(answer[index+len(mark)+2 : len(answer)-1])
	if status != "" {
		if _, err := strconv.Atoi(status); err != nil {
			return nil, "", fmt.Errorf("%w: stage pod %s has an unreadable exit status %q", errRemote, pod, status)
		}
	}
	return answer[:index], status, nil
}

// PickUp takes over a pod that another process launched.
func (p kubernetesPlatform) PickUp(ctx context.Context, handle, source string) (string, map[string]string, error) {
	gone := func(why string) error { return fmt.Errorf("%w: %s", build.ErrStageGone, why) }
	var pod podHandle
	if err := json.Unmarshal([]byte(handle), &pod); err != nil || pod.Pod == "" {
		return "", nil, gone("its record cannot be read")
	}
	if pod.Format != podFormat {
		return "", nil, gone(fmt.Sprintf("another version of the program started pod %s", pod.Pod))
	}
	if pod.Context != p.k.Context || pod.Namespace != p.k.Namespace {
		return "", nil, gone(fmt.Sprintf("pod %s is in namespace %q of context %q, and the settings now name others", pod.Pod, pod.Namespace, pod.Context))
	}
	var ended string
	if err := p.reach(ctx, pod.Pod, func() (err error) {
		ended, err = p.podEnded(ctx, pod.Pod)
		return err
	}); err != nil {
		return "", nil, err
	}
	if ended != "" {
		return "", nil, gone("pod " + pod.Pod + " cannot be used: " + ended)
	}
	var answer []byte
	err := p.reach(ctx, pod.Pod, func() (err error) {
		answer, err = p.podShell(ctx, pod.Pod, "if [ -e "+scriptFile+" ]; then cat "+credentialsFile+" && echo started; else echo waiting; fi", nil)
		if err == nil && !bytes.HasSuffix(answer, []byte("started\n")) && string(answer) != "waiting\n" {
			err = fmt.Errorf("the answer from stage pod %s was cut short", pod.Pod)
		}
		return err
	})
	switch {
	case errors.Is(err, errPodEnded):
		return "", nil, gone(err.Error())
	case errors.Is(err, errRemote):
		return "", nil, gone("pod " + pod.Pod + " cannot be read")
	case err != nil:
		return "", nil, err
	case string(answer) == "waiting\n":
		return "", nil, gone("the steps in pod " + pod.Pod + " had not started")
	}
	first, _, _ := bytes.Cut(answer, []byte("\n"))
	encoded, marked := bytes.CutPrefix(first, []byte("#"))
	var values map[string][]byte
	if !marked || json.Unmarshal(encoded, &values) != nil {
		// Without the values they could not be hidden in the output.
		return "", nil, gone("the credentials pod " + pod.Pod + " was given cannot be read")
	}
	env := make(map[string]string, len(values))
	for name, value := range values {
		env[name] = string(value)
	}
	p.k.remember(pod.Pod, source, "")
	files, _ := p.k.filesOf(pod.Pod)
	files.inboxCopied = true
	return pod.Pod, env, nil
}

// Discard removes the pod a handle describes, in the cluster and namespace it
// was created in.
func (p kubernetesPlatform) Discard(ctx context.Context, handle string) error {
	var pod podHandle
	if err := json.Unmarshal([]byte(handle), &pod); err != nil || pod.Pod == "" {
		return fmt.Errorf("%w: its record cannot be read", build.ErrStageGone)
	}
	if pod.Context == p.k.Context && pod.Namespace == p.k.Namespace {
		return p.Remove(ctx, pod.Pod)
	}
	elsewhere := &Kubernetes{Context: pod.Context, Namespace: pod.Namespace, Executable: p.k.Executable, runKubectl: p.k.runKubectl}
	if err := (kubernetesPlatform{k: elsewhere, platform: p.platform}).Remove(ctx, pod.Pod); err != nil {
		// The settings no longer name that cluster. The pod ends by itself.
		return fmt.Errorf("%w: %w", build.ErrStageGone, err)
	}
	return nil
}
