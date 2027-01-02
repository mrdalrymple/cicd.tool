package build

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"regexp"
	"strconv"
	"strings"

	"app/internal/product"
)

// Progress is told what a build does while it does it, by a service that has
// one, for whoever shows the build in the same process. The stages of a build
// run one after another, so everything between StageStarted and StageFinished
// belongs to that stage. Its methods must not block for long.
type Progress interface {
	StageStarted(stage string)
	// StageSkipped is called instead for a stage that does not run.
	StageSkipped(stage, reason string)
	PhaseStarted(phase string)
	// ImageBuilding is called before a missing image is built; its output follows.
	ImageBuilding(image string)
	InboxFilled(InboxItem)
	StepStarted(step int, command string)
	// Output is whole lines of a phase's output, without credential values.
	Output(text string)
	OutboxKept([]OutputFile)
	PhaseFinished(StagePhaseRun)
	StageFinished(StageRun)
}

// InboxItem is what was put in a stage's inbox under one name: the outputs of
// an earlier stage, or a package.
type InboxItem struct {
	Alias, Stage             string
	Package, Version, Digest string
}

// OutputFile is a file that a stage leaves, by its path in the outbox.
type OutputFile struct {
	Path string
	Size int64
}

type noProgress struct{}

func (noProgress) StageStarted(string)         {}
func (noProgress) StageSkipped(string, string) {}
func (noProgress) PhaseStarted(string)         {}
func (noProgress) ImageBuilding(string)        {}
func (noProgress) InboxFilled(InboxItem)       {}
func (noProgress) StepStarted(int, string)     {}
func (noProgress) Output(string)               {}
func (noProgress) OutboxKept([]OutputFile)     {}
func (noProgress) PhaseFinished(StagePhaseRun) {}
func (noProgress) StageFinished(StageRun)      {}

func (s *Service) progress() Progress {
	if s.Progress == nil {
		return noProgress{}
	}
	return s.Progress
}

// stepStartMarker begins the line that an announcing stage script prints before
// each step, with the step's number.
const stepStartMarker = product.EnvPrefix + "STEP_STARTED"

// announceStep is the command that prints the marker of a step. The line break
// before it ends a line that the step before left open.
func announceStep(platform string, step int) string {
	if strings.HasPrefix(platform, "windows/") {
		return fmt.Sprintf("Write-Output '' '%s %d'", stepStartMarker, step)
	}
	// On the error stream, which a step that redirects its output with exec
	// usually leaves alone. A failure to announce must not end the script.
	return fmt.Sprintf(`printf '\n%s %d\n' >&2 || :`, stepStartMarker, step)
}

var (
	stepStartLine  = regexp.MustCompile(`^` + stepStartMarker + ` (\d+)$`)
	stepFailedLine = regexp.MustCompile(`^` + stepMarker + ` \d+ \d+$`)
)

// maxHeldLine is how much of a line without an end a stepFollower keeps back.
const maxHeldLine = 64 << 10

// stepFollower splits the output of an announcing stage script into steps. It
// passes on whole lines, without the markers.
type stepFollower struct {
	commands []string
	started  func(step int, command string)
	output   func(text string)

	step    int // the last step announced
	partial []byte
	// blank is an empty line not passed on yet, because it may belong to a
	// marker.
	blank bool
}

func (f *stepFollower) Write(text []byte) (int, error) {
	f.partial = append(f.partial, text...)
	rest := f.partial
	for {
		end := bytes.IndexByte(rest, '\n')
		if end < 0 {
			break
		}
		f.line(strings.TrimSuffix(string(rest[:end]), "\r"))
		rest = rest[end+1:]
	}
	f.partial = append([]byte(nil), rest...)
	if len(f.partial) > maxHeldLine {
		f.close()
	}
	return len(text), nil
}

func (f *stepFollower) line(line string) {
	if line == "" {
		if f.blank {
			f.output("\n")
		}
		f.blank = true
		return
	}
	if match := stepStartLine.FindStringSubmatch(line); match != nil {
		if step, err := strconv.Atoi(match[1]); err == nil && step == f.step+1 && step <= len(f.commands) {
			f.blank, f.step = false, step
			f.started(step, f.commands[step-1])
			return
		}
	}
	if stepFailedLine.MatchString(line) {
		f.blank = false
		return
	}
	if f.blank {
		f.output("\n")
		f.blank = false
	}
	f.output(line + "\n")
}

// close passes on what is left.
func (f *stepFollower) close() {
	if line := strings.TrimSuffix(string(f.partial), "\r"); line != "" {
		f.partial = nil
		f.line(line)
	}
}

// failed returns the step that ended the script and its exit status, when a step
// was running and the command that ran the script says with which status it ended.
func (f *stepFollower) failed(err error) (step, status int, known bool) {
	var exited *exec.ExitError
	if f.step == 0 || !errors.As(err, &exited) || exited.ExitCode() <= 0 {
		return 0, 0, false
	}
	return f.step, exited.ExitCode(), true
}

// outputLines passes on whole lines of output that has no steps.
func outputLines(progress Progress) *stepFollower {
	return &stepFollower{started: func(int, string) {}, output: progress.Output}
}

// logBySteps puts each step's command before its output, in the output of an
// announcing stage script.
func logBySteps(output string, commands []string) string {
	var log strings.Builder
	follower := &stepFollower{
		commands: commands,
		started:  func(_ int, command string) { log.WriteString("$ " + command + "\n") },
		output:   func(text string) { log.WriteString(text) },
	}
	_, _ = io.WriteString(follower, output)
	follower.close()
	return log.String()
}
