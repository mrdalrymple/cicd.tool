package build

import (
	"context"
	"testing"
	"time"

	"app/internal/pipeline"
)

func TestSummarizeRunCountsWhatRanAndTheFailure(t *testing.T) {
	spec := &pipeline.Pipeline{Stages: map[string]pipeline.Stage{
		"build": {Steps: []string{"make", "make test"}},
		"test":  {Steps: []string{"setup", "npm test ${{ build.version }}", "report"}},
		"win":   {Steps: []string{"msbuild"}},
	}}
	started := time.Date(2026, 12, 26, 23, 30, 0, 0, time.FixedZone("west", -3*3600))
	run := Run{ID: "r1", Status: "failed", StartedAt: started, FinishedAt: started.Add(time.Minute),
		Failure: &Failure{Kind: FailureBuild, Stage: "test", Phase: "stage_run", Step: 2, Command: "npm test 1.2.3"}}
	stages := []StageRun{{Name: "build", Status: "succeeded"}, {Name: "test", Status: "failed"}, {Name: "deploy", Status: "skipped"}}

	summary := summarizeRun("https://Example.com/acme/tool.git", run, spec, stages)
	counts := map[SummaryKey]SummaryCount{}
	for _, count := range summary.Counts {
		key := count.Key
		key.StepCommand = ""
		counts[key] = count
	}
	base := SummaryKey{Day: "2026-12-27", Repository: NormalizeRepositoryURL("https://example.com/acme/tool")}
	step := func(stage, command string) SummaryKey {
		key := base
		key.Stage = stage
		key.StepKey, _ = stepKey(stage, command)
		return key
	}
	stage := func(name string) SummaryKey { key := base; key.Stage = name; return key }
	for _, want := range []SummaryKey{base, stage("build"), step("build", "make"), step("build", "make test"),
		stage("test"), step("test", "setup"), step("test", "npm test ${{ build.version }}")} {
		if counts[want].Runs != 1 {
			t.Errorf("%+v ran %d times, want 1 (UTC day, normalized URL, raw step text)", want, counts[want].Runs)
		}
	}
	if _, ok := counts[step("test", "report")]; ok {
		t.Error("a step after the failed one was counted as run")
	}
	if _, ok := counts[stage("deploy")]; ok {
		t.Error("a skipped stage was counted as run")
	}
	failed := step("test", "npm test ${{ build.version }}")
	failed.Kind, failed.Phase = FailureBuild, "stage_run"
	if counts[failed].Failures != 1 || summary.Failure == nil || *summary.Failure != (SummaryKey{
		Day: failed.Day, Repository: failed.Repository, Stage: "test", Kind: FailureBuild, Phase: "stage_run",
		StepKey: failed.StepKey, StepCommand: "npm test ${{ build.version }}"}) {
		t.Fatalf("failure row = %+v, summary failure = %+v", counts[failed], summary.Failure)
	}
	if len(summary.Counts) != 8 {
		t.Fatalf("got %d counts, want 8: %+v", len(summary.Counts), summary.Counts)
	}
}

func TestSummarizeRunWithoutAKnownStep(t *testing.T) {
	spec := &pipeline.Pipeline{Stages: map[string]pipeline.Stage{"win": {Steps: []string{"msbuild", "test"}}}}
	run := Run{ID: "r", Status: "failed", StartedAt: time.Unix(0, 0),
		Failure: &Failure{Kind: FailureInfrastructure, Stage: "win", Phase: "stage_run"}}
	summary := summarizeRun("https://example.com/a/b", run, spec, []StageRun{{Name: "win", Status: "failed"}})
	if len(summary.Counts) != 3 || summary.Failure.StepKey != "" || summary.Failure.Stage != "win" {
		t.Fatalf("counts = %+v, failure = %+v; want the run, the stage and a stage-level failure", summary.Counts, summary.Failure)
	}

	// A pipeline that could not be read: only the run and its failure.
	invalid := Run{ID: "r", Status: "failed", StartedAt: time.Unix(0, 0), Failure: &Failure{Kind: FailureBuild}}
	if summary := summarizeRun("https://example.com/a/b", invalid, nil, nil); len(summary.Counts) != 2 {
		t.Fatalf("counts = %+v, want the run and its failure", summary.Counts)
	}
}

type recordedSummaries struct {
	enabled bool
	runs    []RunSummary
}

func (r *recordedSummaries) Enabled() bool { return r.enabled }
func (r *recordedSummaries) RecordRunSummary(_ context.Context, summary RunSummary) {
	r.runs = append(r.runs, summary)
}
func (r *recordedSummaries) NotRecorded(string, error) {}

func TestOnlyRunsThatRanAreSummarized(t *testing.T) {
	f := newReuseFixture(t, "")
	recorder := &recordedSummaries{enabled: true}
	f.service.Summary = recorder
	f.docker.failStage = "build"
	if _, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual"); err == nil {
		t.Fatal("want the first run to fail")
	}
	// The repeat of that failure ran nothing.
	if _, err := f.service.Trigger(context.Background(), f.repo.URL, f.commit, "manual"); err == nil {
		t.Fatal("want the failure repeated")
	}
	f.docker.failStage = ""
	if _, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "flaky"}); err != nil {
		t.Fatal(err)
	}
	// A reuse ran nothing either.
	f.trigger(t)
	if len(recorder.runs) != 2 || recorder.runs[0].Failure == nil || recorder.runs[1].Failure != nil {
		t.Fatalf("summaries = %+v, want the failure and the rebuild only", recorder.runs)
	}

	recorder.enabled = false
	if _, err := f.service.TriggerRequest(context.Background(), TriggerRequest{
		RepositoryURL: f.repo.URL, Commit: f.commit, RebuildReason: "again"}); err != nil {
		t.Fatal(err)
	}
	if len(recorder.runs) != 2 {
		t.Fatal("a run was summarized while the summary was switched off")
	}
}
