package build

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"time"

	"app/internal/pipeline"
)

// The reliability summary keeps daily counts of what ran and what failed, per
// repository, stage and step, so that the evidence for a flaky step outlives
// the build history it came from. It holds no output and no secrets: step
// commands are the pipeline's own text, before anything is substituted.

// SummaryKey identifies one row of the reliability summary.
type SummaryKey struct {
	// Day is the UTC date the run started, as YYYY-MM-DD.
	Day string `json:"day"`
	// Repository is the normalized repository URL.
	Repository string `json:"repository"`
	// Stage is empty for a count of whole runs or a failure outside a stage.
	Stage string `json:"stage"`
	// Kind is empty for a count of what ran, or a failure kind.
	Kind string `json:"kind"`
	// Phase is the stage phase that failed; empty for counts of what ran.
	Phase string `json:"phase"`
	// StepKey fingerprints the step's command, so that a step keeps its
	// counts when steps are added before it; empty for a whole stage or run.
	StepKey     string `json:"step_key"`
	StepCommand string `json:"-"`
}

// SummaryCount adds to one row: how many times it ran, and how many failed.
type SummaryCount struct {
	Key      SummaryKey
	Runs     int
	Failures int
}

// RunSummary is what one run adds to the reliability summary.
type RunSummary struct {
	RunID  string
	At     time.Time
	Counts []SummaryCount
	// Failure is the row the run's failure was counted in, if it failed; a
	// later pass on retry is added to that row.
	Failure *SummaryKey
}

// SummaryRecorder adds runs to the reliability summary. Enabled is checked for
// every run, so switching the summary off applies without a restart. The
// recorder reports errors itself, including those given to NotRecorded: the
// summary only feeds analysis, and must never change a build's outcome.
type SummaryRecorder interface {
	Enabled() bool
	RecordRunSummary(context.Context, RunSummary)
	NotRecorded(runID string, err error)
}

// maxStepCommand bounds the command text kept with a step's counts.
const maxStepCommand = 200

func stepKey(stage, command string) (key, text string) {
	sum := sha256.Sum256([]byte(stage + "\x00" + command))
	text = command
	if len(text) > maxStepCommand {
		text = text[:maxStepCommand-3] + "..."
	}
	return hex.EncodeToString(sum[:12]), text
}

// summarizeRun works out what a finished run adds to the summary: the run,
// each stage that ran, each step that ran, and its failure.
func summarizeRun(repositoryURL string, run Run, spec *pipeline.Pipeline, stages []StageRun) RunSummary {
	base := SummaryKey{Day: run.StartedAt.UTC().Format(time.DateOnly), Repository: NormalizeRepositoryURL(repositoryURL)}
	summary := RunSummary{RunID: run.ID, At: run.FinishedAt, Counts: []SummaryCount{{Key: base, Runs: 1}}}
	for _, stage := range stages {
		// A kept stage was counted in the run it ran in.
		if stage.Status != "succeeded" && stage.Status != "failed" || stage.KeptFrom != "" {
			continue
		}
		key := base
		key.Stage = stage.Name
		summary.Counts = append(summary.Counts, SummaryCount{Key: key, Runs: 1})
		var steps []string
		if spec != nil {
			steps = spec.Stages[stage.Name].Steps
		}
		for _, command := range steps[:stepsRan(stage, steps, run.Failure)] {
			step := key
			step.StepKey, step.StepCommand = stepKey(stage.Name, command)
			summary.Counts = append(summary.Counts, SummaryCount{Key: step, Runs: 1})
		}
	}
	if run.Status == "failed" && run.Failure != nil {
		key := base
		key.Stage, key.Kind, key.Phase = run.Failure.Stage, run.Failure.Kind, run.Failure.Phase
		if spec != nil && run.Failure.Step > 0 && run.Failure.Step <= len(spec.Stages[key.Stage].Steps) {
			key.StepKey, key.StepCommand = stepKey(key.Stage, spec.Stages[key.Stage].Steps[run.Failure.Step-1])
		}
		summary.Counts = append(summary.Counts, SummaryCount{Key: key, Failures: 1})
		summary.Failure = &key
	}
	return summary
}

// stepsRan is how many of a stage's steps ran. A failed stage ran its steps up
// to the one that failed; when that step is unknown (Windows stages), or the
// stage failed before its steps, none are counted.
func stepsRan(stage StageRun, steps []string, failure *Failure) int {
	if stage.Status == "succeeded" {
		return len(steps)
	}
	if failure == nil || failure.Stage != stage.Name {
		return 0
	}
	switch failure.Phase {
	case "output_stashing":
		return len(steps)
	case "stage_run":
		return min(failure.Step, len(steps))
	}
	return 0
}
