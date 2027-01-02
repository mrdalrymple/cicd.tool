package build

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"

	"app/internal/product"
)

// Kinds of failure. They say whether running the same inputs again could
// change the outcome, which decides whether a failed run counts for
// deduplication.
const (
	// FailureBuild is a failure of the pipeline's own work: a step exited
	// non-zero, a declared output is missing, or the pipeline is invalid. With
	// the same inputs it is expected to fail again, so it counts like a success:
	// a later trigger of the same inputs records the earlier failure instead of
	// running. A step that depends on something outside its inputs (a download,
	// the clock, a flaky test) fails this way too; a rebuild with a reason gets
	// past it, and a rebuild that passes marks the failure as passed on retry.
	FailureBuild = "build"
	// FailureInfrastructure is a failure of the tool or what it runs on: the
	// engine, an image build or pull, copying files, the package store, Git.
	// A rerun may pass, so it never counts.
	FailureInfrastructure = "infrastructure"
	// FailureKilled is a step ended by a signal (exit status above 128, such as
	// 137 when it runs out of memory), or a build that someone cancelled. It
	// never counts.
	FailureKilled = "killed"
	// FailureInterrupted is a build whose server or command stopped before it
	// finished: a restart, an upgrade or a crash. Its run has the status
	// StatusInterrupted instead of failed. It never counts.
	FailureInterrupted = "interrupted"
)

// StatusInterrupted is the status of a run, stage and phase that stopped with
// the server or command running them. They did not fail, and a retry continues.
const StatusInterrupted = "interrupted"

// ErrCancelled is the cause of a build context cancelled because someone asked
// to cancel the build, which tells it from a server that is stopping.
var ErrCancelled = errors.New("the build was cancelled")

// interrupted reports whether a build's context ended without a request to
// cancel the build.
func interrupted(ctx context.Context) bool {
	return ctx.Err() != nil && !errors.Is(context.Cause(ctx), ErrCancelled)
}

// unsuccessful is the status and error of a run, stage or phase that ended with
// an error.
func unsuccessful(ctx context.Context, err error) (status, message string) {
	if interrupted(ctx) {
		return StatusInterrupted, InterruptedMessage
	}
	return "failed", err.Error()
}

// Failure describes why a run failed, for people deciding what to do next and
// for later analysis of failures that a rerun overturned.
type Failure struct {
	Kind string `json:"kind"`
	// Stage and Phase locate the failure; empty when it happened outside a stage.
	Stage string `json:"stage,omitempty"`
	Phase string `json:"phase,omitempty"`
	// Step is the 1-based step of the stage that failed, and Command its text,
	// when the backend reports it (Linux stages).
	Step    int    `json:"step,omitempty"`
	Command string `json:"command,omitempty"`
	// ExitStatus is the failed step's exit status; 0 when unknown.
	ExitStatus int `json:"exit_status,omitempty"`
	// Excerpt is the end of the failed phase's output.
	Excerpt string `json:"excerpt,omitempty"`
}

// Summary is a one-line description of where and how a run failed.
func (f Failure) Summary() string {
	var where []string
	if f.Stage != "" {
		where = append(where, "stage "+f.Stage)
	}
	if f.Step > 0 {
		step := "step " + strconv.Itoa(f.Step)
		if f.Command != "" {
			step += " (" + firstLine(f.Command) + ")"
		}
		where = append(where, step)
	} else if f.Phase != "" {
		where = append(where, strings.ReplaceAll(f.Phase, "_", " "))
	}
	if f.ExitStatus != 0 {
		where = append(where, "exit status "+strconv.Itoa(f.ExitStatus))
	}
	text := f.Kind + " failure"
	if f.Kind == FailureInterrupted {
		text = f.Kind
	}
	if len(where) > 0 {
		text += " in " + strings.Join(where, ", ")
	}
	return text
}

func firstLine(text string) string {
	line, _, _ := strings.Cut(strings.TrimSpace(text), "\n")
	if len(line) > 80 {
		line = line[:77] + "..."
	}
	return line
}

// InterruptedMessage is the error of a run and stage closed because what ran
// them is gone.
const InterruptedMessage = "interrupted: the server or command running this build stopped before it finished"

// failureError carries what is known about a failure up to the run.
type failureError struct {
	failure Failure
	err     error
}

func (e *failureError) Error() string { return e.err.Error() }
func (e *failureError) Unwrap() error { return e.err }

// buildFailure marks an error as a failure of the pipeline's own work.
func buildFailure(err error) error {
	return &failureError{failure: Failure{Kind: FailureBuild}, err: err}
}

// classifyFailure works out the kind of a run's failure. What is not known to
// be the pipeline's own failure counts as infrastructure, so that it can be
// retried.
func classifyFailure(ctx context.Context, err error) Failure {
	var marked *failureError
	if errors.As(err, &marked) {
		failure := marked.failure
		if ctx.Err() != nil {
			// Stopping the build is what made the stage fail, whatever the
			// stage reported; it says nothing about the inputs.
			failure.Kind = FailureKilled
			if interrupted(ctx) {
				failure.Kind = FailureInterrupted
			}
		}
		return failure
	}
	if interrupted(ctx) {
		return Failure{Kind: FailureInterrupted}
	}
	if ctx.Err() != nil || errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return Failure{Kind: FailureKilled}
	}
	var invalid *PipelineValidationError
	if errors.As(err, &invalid) {
		return Failure{Kind: FailureBuild}
	}
	return Failure{Kind: FailureInfrastructure}
}

// locateFailure adds the stage, phase and output excerpt to a stage's failure.
func locateFailure(err error, stage *StageRun) error {
	var marked *failureError
	if !errors.As(err, &marked) {
		marked = &failureError{failure: Failure{Kind: FailureInfrastructure}, err: err}
		err = marked
	}
	marked.failure.Stage = stage.Name
	for _, phase := range stage.Phases {
		if phase.Status == "failed" || phase.Status == StatusInterrupted {
			marked.failure.Phase = phase.Name
			marked.failure.Excerpt = excerpt(stage.Logs[phase.Name])
			break
		}
	}
	return err
}

const excerptLines, excerptBytes = 20, 2000

// excerpt is the end of a log: its last lines, within a byte limit.
func excerpt(log string) string {
	log = strings.TrimRight(log, "\n")
	lines := strings.Split(log, "\n")
	if len(lines) > excerptLines {
		lines = lines[len(lines)-excerptLines:]
	}
	text := strings.Join(lines, "\n")
	if len(text) > excerptBytes {
		text = text[len(text)-excerptBytes:]
	}
	return text
}

// stepMarker begins the line a stage script prints when a step fails. It
// carries the step number and its exit status.
const stepMarker = product.EnvPrefix + "STEP_FAILED"

// stepVariable holds the number of the step running in a stage script.
const stepVariable = "__" + product.EnvPrefix + "STEP"

// stageScript joins a stage's steps into the script its container runs. On
// Linux it numbers the steps and, when the script exits non-zero, prints a
// marker line naming the step and its exit status, which stepResult reads and
// removes. The script runs under `sh -e`, so the first failing step ends it. A
// step that sets its own EXIT trap replaces the marker, and its failure is then
// not located. Windows stages run the steps as they are.
//
// With announce, the script also prints a marker before each step, which a
// stepFollower reads. On Linux it then has one output stream, because lines that
// arrive on two can arrive in another order.
func stageScript(platform string, commands []string, announce bool) string {
	if strings.HasPrefix(platform, "windows/") {
		if !announce {
			return strings.Join(commands, "\n")
		}
		var script strings.Builder
		for index, command := range commands {
			script.WriteString(announceStep(platform, index+1) + "\n" + command + "\n")
		}
		return script.String()
	}
	var script strings.Builder
	status := stepVariable + "_STATUS"
	fmt.Fprintf(&script, "trap '%s=$?; if [ \"$%s\" -ne 0 ]; then printf \"\\n%s %%s %%s\\n\" \"${%s:-0}\" \"$%s\"; fi' EXIT",
		status, status, stepMarker, stepVariable, status)
	if announce {
		script.WriteString("; exec 2>&1")
	}
	script.WriteByte('\n')
	for index, command := range commands {
		fmt.Fprintf(&script, "%s=%d", stepVariable, index+1)
		if announce {
			script.WriteString("; " + announceStep(platform, index+1))
		}
		fmt.Fprintf(&script, "\n%s\n", command)
	}
	return script.String()
}

// stepResult finds and removes a stage script's failure marker in its output.
// It returns the output without the marker line, and the failed step and exit
// status when the marker was there.
func stepResult(output string) (cleaned string, step, status int, found bool) {
	index := strings.LastIndex(output, stepMarker+" ")
	if index < 0 {
		return output, 0, 0, false
	}
	end := strings.IndexByte(output[index:], '\n')
	if end < 0 {
		end = len(output) - index
	}
	fields := strings.Fields(output[index+len(stepMarker) : index+end])
	if len(fields) != 2 {
		return output, 0, 0, false
	}
	step, stepErr := strconv.Atoi(fields[0])
	status, statusErr := strconv.Atoi(fields[1])
	if stepErr != nil || statusErr != nil {
		return output, 0, 0, false
	}
	// The marker is printed as its own line, after a line break of its own.
	before := strings.TrimSuffix(output[:index], "\n")
	after := output[min(index+end+1, len(output)):]
	return before + after, step, status, true
}

var stepMarkerLine = regexp.MustCompile(`\n?` + stepMarker + ` \d+ \d+(\n|$)`)

// withoutStepMarker removes the failure marker from a part of the output that is
// shown before stepResult can read the whole.
func withoutStepMarker(text string) string {
	if !strings.Contains(text, stepMarker) { // much faster than the expression
		return text
	}
	return stepMarkerLine.ReplaceAllString(text, "")
}

// stepFailure classifies a step that exited with a status: killed above 128
// (a signal), the pipeline's own failure otherwise.
func stepFailure(err error, commands []string, step, status int) error {
	kind := FailureBuild
	if status > 128 {
		kind = FailureKilled
	}
	failure := Failure{Kind: kind, Step: step, ExitStatus: status}
	if step >= 1 && step <= len(commands) {
		failure.Command = commands[step-1]
	}
	return &failureError{failure: failure, err: err}
}
