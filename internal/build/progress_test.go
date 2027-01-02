package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

// recordedProgress writes down what it is told, one line each.
type recordedProgress struct{ events []string }

func (p *recordedProgress) add(format string, args ...any) {
	p.events = append(p.events, strings.TrimSpace(fmt.Sprintf(format, args...)))
}
func (p *recordedProgress) StageStarted(stage string)         { p.add("stage %s", stage) }
func (p *recordedProgress) StageSkipped(stage, reason string) { p.add("skipped %s: %s", stage, reason) }
func (p *recordedProgress) PhaseStarted(phase string)         { p.add("phase %s", phase) }
func (p *recordedProgress) ImageBuilding(string)              { p.add("building image") }
func (p *recordedProgress) InboxFilled(item InboxItem) {
	p.add("inbox %s from %s%s@%s", item.Alias, item.Stage, item.Package, item.Version)
}
func (p *recordedProgress) StepStarted(step int, command string) { p.add("step %d %s", step, command) }
func (p *recordedProgress) Output(text string)                   { p.add("| %s", text) }
func (p *recordedProgress) OutboxKept(files []OutputFile) {
	for _, file := range files {
		p.add("outbox %s %d", file.Path, file.Size)
	}
}
func (p *recordedProgress) PhaseFinished(phase StagePhaseRun) { p.add("phase ended %s", phase.Status) }
func (p *recordedProgress) StageFinished(stage StageRun) {
	p.add("stage ended %s %s", stage.Name, stage.Status)
}

func TestAnAnnouncingScriptKeepsOutputWithItsStep(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the script")
	}
	commands := []string{"echo one; echo warning >&2", "printf 'no line break'", "echo; echo; echo blank", "printf last; exit 3", "echo never"}
	progress := &recordedProgress{}
	follower := &stepFollower{commands: commands, started: progress.StepStarted, output: progress.Output}
	command := exec.Command(sh, "-ec", stageScript("linux/amd64", commands, true))
	var output strings.Builder
	command.Stdout = io.MultiWriter(&output, follower)
	runErr := command.Run()
	follower.close()
	if runErr == nil {
		t.Fatal("the script succeeded")
	}
	want := []string{
		"step 1 " + commands[0], "| one", "| warning", "step 2 " + commands[1], "| no line break",
		"step 3 " + commands[2], "|", "|", "| blank", "step 4 printf last; exit 3", "| last",
	}
	if !slices.Equal(progress.events, want) {
		t.Fatalf("events:\n%s\nwant:\n%s", strings.Join(progress.events, "\n"), strings.Join(want, "\n"))
	}
	cleaned, step, status, found := stepResult(output.String())
	if !found || step != 4 || status != 3 {
		t.Fatalf("step %d status %d found %v", step, status, found)
	}
	wantLog := "$ " + commands[0] + "\none\nwarning\n$ " + commands[1] + "\nno line break\n$ " + commands[2] + "\n\n\nblank\n$ " + commands[3] + "\nlast\n"
	if log := logBySteps(cleaned, commands); log != wantLog {
		t.Fatalf("log = %q, want %q", log, wantLog)
	}
	if step, status, known := follower.failed(runErr); !known || step != 4 || status != 3 {
		t.Fatalf("without the failure marker: step %d status %d known %v", step, status, known)
	}
	if _, _, known := follower.failed(errors.New("the engine is gone")); known {
		t.Fatal("an engine failure was taken for a step's")
	}
}

func TestOutputThatOnlyLooksLikeAMarkerIsShown(t *testing.T) {
	progress := &recordedProgress{}
	follower := &stepFollower{commands: []string{"a", "b"}, started: progress.StepStarted, output: progress.Output}
	_, _ = io.WriteString(follower, "\n"+stepStartMarker+" 1\n"+stepStartMarker+" 1\n"+stepStartMarker+" 9\nend")
	follower.close()
	want := []string{"step 1 a", "| " + stepStartMarker + " 1", "| " + stepStartMarker + " 9", "| end"}
	if !slices.Equal(progress.events, want) {
		t.Fatalf("events = %q, want %q", progress.events, want)
	}
}

func TestProgressFollowsABuildAndHidesCredentials(t *testing.T) {
	f := newInterruptFixture(t)
	progress := &recordedProgress{}
	f.service.Progress = progress
	f.docker.failStage = "installer"
	if _, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual"); err == nil {
		t.Fatal("the build succeeded")
	}
	got := strings.Join(progress.events, "\n")
	want := `stage build
phase container_setup
building image
| image build output
phase ended succeeded
phase inbox_transfer
phase ended succeeded
phase stage_run
| output of build
phase ended succeeded
phase output_stashing
outbox app.bin 12
phase ended succeeded
stage ended build succeeded
stage installer
phase container_setup
building image
| image build output
phase ended succeeded
phase inbox_transfer
inbox binaries from build@
phase ended succeeded
phase stage_run
| output of installer
phase ended failed
stage ended installer failed`
	if got != want {
		t.Fatalf("events:\n%s\nwant:\n%s", got, want)
	}
	var shown strings.Builder
	follower := &stepFollower{started: func(int, string) {}, output: func(text string) { shown.WriteString(text) }}
	_, _ = io.WriteString(maskTo(follower, map[string]string{"TOKEN": "hunter2"}), "the value is hunter2\n")
	if shown.String() != "the value is ***\n" {
		t.Fatalf("shown = %q", shown.String())
	}
}
