package build

import (
	"errors"
	"os/exec"
	"strings"
	"testing"
)

func TestStageScriptReportsTheFailedStep(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to run the script")
	}
	run := func(commands ...string) (string, error) {
		output, err := exec.Command(sh, "-ec", stageScript("linux/amd64", commands, false)).CombinedOutput()
		return string(output), err
	}
	output, err := run("echo one", "echo two; exit 3", "echo three")
	if err == nil {
		t.Fatal("the script succeeded")
	}
	cleaned, step, status, found := stepResult(output)
	if !found || step != 2 || status != 3 {
		t.Fatalf("step %d status %d found %v in %q", step, status, found, output)
	}
	if cleaned != "one\ntwo\n" || strings.Contains(cleaned, stepMarker) {
		t.Fatalf("cleaned output = %q", cleaned)
	}
	output, err = run("echo fine", "false")
	if _, step, status, found := stepResult(output); err == nil || !found || step != 2 || status != 1 {
		t.Fatalf("a failing command: step %d status %d found %v in %q", step, status, found, output)
	}
	output, err = run("echo ok")
	if cleaned, _, _, found := stepResult(output); err != nil || found || cleaned != "ok\n" {
		t.Fatalf("a passing script: %q found %v err %v", cleaned, found, err)
	}
}

func TestStepFailureKinds(t *testing.T) {
	commands := []string{"make", "make test"}
	cases := map[int]string{1: FailureBuild, 2: FailureBuild, 137: FailureKilled, 143: FailureKilled}
	for status, want := range cases {
		failure := classifyFailure(t.Context(), stepFailure(errors.New("example"), commands, 2, status))
		if failure.Kind != want || failure.Command != "make test" || failure.Step != 2 || failure.ExitStatus != status {
			t.Errorf("status %d: %+v, want kind %s", status, failure, want)
		}
	}
	if got := classifyFailure(t.Context(), errors.New("example")).Kind; got != FailureInfrastructure {
		t.Errorf("an unmarked error is %s, want infrastructure", got)
	}
	if got := classifyFailure(t.Context(), &PipelineValidationError{Err: errors.New("example")}).Kind; got != FailureBuild {
		t.Errorf("an invalid pipeline is %s, want build", got)
	}
}

func TestExcerptKeepsTheEnd(t *testing.T) {
	var lines []string
	for i := 0; i < 50; i++ {
		lines = append(lines, strings.Repeat("x", 10))
	}
	if got := strings.Count(excerpt(strings.Join(lines, "\n")+"\n"), "\n"); got != excerptLines-1 {
		t.Fatalf("excerpt has %d line breaks, want %d", got, excerptLines-1)
	}
	if got := len(excerpt(strings.Repeat("y", 5000))); got != excerptBytes {
		t.Fatalf("excerpt length %d", got)
	}
}
