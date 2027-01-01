package localdata

import (
	"context"
	"encoding/json"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
)

func openReliabilityStore(t *testing.T) *Store {
	t.Helper()
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), DatabaseFile)
	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

const repoKey = "https://example.com/acme/tool"

func summaryOf(id, day string, failure *build.SummaryKey, at time.Time) build.RunSummary {
	base := build.SummaryKey{Day: day, Repository: repoKey}
	stage := base
	stage.Stage = "test"
	step := stage
	step.StepKey, step.StepCommand = "k-npm", "npm test"
	summary := build.RunSummary{RunID: id, At: at, Counts: []build.SummaryCount{
		{Key: base, Runs: 1}, {Key: stage, Runs: 1}, {Key: step, Runs: 1}}}
	if failure != nil {
		summary.Counts = append(summary.Counts, build.SummaryCount{Key: *failure, Failures: 1})
		summary.Failure = failure
	}
	return summary
}

func TestTheReliabilitySummaryCountsEachRunOnceAndItsPassesOnRetry(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	save := func(id, status, kind string) {
		t.Helper()
		run := build.Run{ID: id, Repository: "git:1", Commit: "abc", Status: status, Trigger: "manual",
			StartedAt: at, FinishedAt: at, BaseIdentity: "sha256:1", EffectiveIdentity: "sha256:1"}
		if kind != "" {
			run.Failure = &build.Failure{Kind: kind}
		}
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	flaky := build.SummaryKey{Day: "2026-12-20", Repository: repoKey, Stage: "test", Kind: build.FailureBuild,
		Phase: "stage_run", StepKey: "k-npm", StepCommand: "npm test"}
	save("flaky", "failed", build.FailureBuild)
	for range 2 { // recorded twice, counted once
		if err := store.RecordRunSummary(ctx, summaryOf("flaky", "2026-12-20", &flaky, at)); err != nil {
			t.Fatal(err)
		}
	}
	save("oom", "failed", build.FailureKilled)
	killed := flaky
	killed.Kind = build.FailureKilled
	if err := store.RecordRunSummary(ctx, summaryOf("oom", "2026-12-20", &killed, at.Add(time.Hour))); err != nil {
		t.Fatal(err)
	}
	save("pull", "failed", build.FailureInfrastructure)
	pull := build.SummaryKey{Day: "2026-12-21", Repository: repoKey, Stage: "test", Kind: build.FailureInfrastructure, Phase: "container_setup"}
	if err := store.RecordRunSummary(ctx, build.RunSummary{RunID: "pull", At: at, Failure: &pull, Counts: []build.SummaryCount{
		{Key: build.SummaryKey{Day: "2026-12-21", Repository: repoKey}, Runs: 1}, {Key: pull, Failures: 1}}}); err != nil {
		t.Fatal(err)
	}
	save("retry", "succeeded", "")
	if err := store.RecordRunSummary(ctx, summaryOf("retry", "2026-12-20", nil, at.Add(2*time.Hour))); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPassedOnRetry(ctx, "sha256:1", "retry", true); err != nil {
		t.Fatal(err)
	}

	failures, err := store.BuildFailures(ctx, ReliabilityFilter{})
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 2 {
		t.Fatalf("build failures = %+v, want the flaky step and the killed one", failures)
	}
	got := failures[0]
	if got.Kind != build.FailureBuild || got.Failures != 1 || got.PassedOnRetry != 1 || got.Runs != 3 ||
		got.StepCommand != "npm test" || got.LastRunID != "flaky" {
		t.Fatalf("flaky step = %+v, want 1 failure overturned once, of 3 runs", got)
	}
	if failures[1].Kind != build.FailureKilled || failures[1].PassedOnRetry != 0 {
		t.Fatalf("killed step = %+v; only build failures are passed on retry", failures[1])
	}

	infra, err := store.Infrastructure(ctx, ReliabilityFilter{Since: "2026-12-21"})
	if err != nil {
		t.Fatal(err)
	}
	if infra.Runs != 1 || len(infra.Failures) != 1 || infra.Failures[0].Phase != "container_setup" ||
		infra.Failures[0].Repositories != 1 || infra.Failures[0].LastRunID != "pull" {
		t.Fatalf("infrastructure = %+v", infra)
	}
	if none, err := store.BuildFailures(ctx, ReliabilityFilter{Repository: "https://example.com/other"}); err != nil || len(none) != 0 {
		t.Fatalf("another repository's failures = %+v, %v", none, err)
	}

	// Deleting the run history keeps the summary.
	if _, err := store.PruneBefore(ctx, at.AddDate(1, 0, 0), t.TempDir()); err != nil {
		t.Fatal(err)
	}
	if kept, err := store.BuildFailures(ctx, ReliabilityFilter{}); err != nil || len(kept) != 2 {
		t.Fatalf("after clearing runs the summary = %+v, %v", kept, err)
	}

	if oldest, err := store.OldestReliabilityDay(ctx); err != nil || oldest != "2026-12-20" {
		t.Fatalf("oldest day = %q, %v", oldest, err)
	}
	removed, err := store.ClearReliability(ctx, "2026-12-21", "")
	if err != nil || removed == 0 {
		t.Fatalf("cleared %d rows, %v", removed, err)
	}
	if oldest, err := store.OldestReliabilityDay(ctx); err != nil || oldest != "2026-12-21" {
		t.Fatalf("after clearing, oldest day = %q, %v", oldest, err)
	}
	if _, err := store.ClearReliability(ctx, "", repoKey+".git"); err != nil {
		t.Fatal(err)
	}
	if oldest, err := store.OldestReliabilityDay(ctx); err != nil || oldest != "" {
		t.Fatalf("clearing the repository left day %q, %v", oldest, err)
	}
}

func TestReliabilityReportsShowTheNewestRunOfSeveralDays(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	add := func(id, day, kind, command string, at time.Time) {
		t.Helper()
		if err := store.SaveRun(ctx, build.Run{ID: id, StartedAt: at}); err != nil {
			t.Fatal(err)
		}
		key := build.SummaryKey{Day: day, Repository: repoKey, Stage: "test", Kind: kind, Phase: "stage_run", StepKey: "k", StepCommand: command}
		if err := store.RecordRunSummary(ctx, build.RunSummary{RunID: id, At: at, Failure: &key,
			Counts: []build.SummaryCount{{Key: key, Failures: 1}}}); err != nil {
			t.Fatal(err)
		}
	}
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	for _, kind := range []string{build.FailureBuild, build.FailureInfrastructure} {
		// The newest is neither the first, the last, nor the greatest as text.
		add(kind+"-z", "2026-12-19", kind, "z", at.AddDate(0, 0, -1))
		add(kind+"-a", "2026-12-21", kind, "a", at.AddDate(0, 0, 1))
		add(kind+"-m", "2026-12-20", kind, "m", at)
	}
	newest := at.AddDate(0, 0, 1)
	failures, err := store.BuildFailures(ctx, ReliabilityFilter{})
	if err != nil || len(failures) != 1 {
		t.Fatalf("build failures = %+v, %v, want one step", failures, err)
	}
	if got := failures[0]; got.Failures != 3 || got.LastRunID != build.FailureBuild+"-a" || got.StepCommand != "a" || !got.LastAt.Equal(newest) {
		t.Errorf("build failures = %+v, want three, described by the newest", got)
	}
	report, err := store.Infrastructure(ctx, ReliabilityFilter{})
	if err != nil || len(report.Failures) != 1 {
		t.Fatalf("infrastructure = %+v, %v, want one phase", report, err)
	}
	if got := report.Failures[0]; got.Failures != 3 || got.LastRunID != build.FailureInfrastructure+"-a" || !got.LastAt.Equal(newest) {
		t.Errorf("infrastructure = %+v, want three, described by the newest", got)
	}
}

func TestAPassOnRetryOfAClearedFailureHasNoLastTime(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	at := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	if err := store.SaveRun(ctx, build.Run{ID: "flaky", Status: "failed", StartedAt: at, BaseIdentity: "sha256:1",
		Failure: &build.Failure{Kind: build.FailureBuild}}); err != nil {
		t.Fatal(err)
	}
	key := build.SummaryKey{Day: "2026-12-20", Repository: repoKey, Stage: "test", Kind: build.FailureBuild, StepKey: "k"}
	if err := store.RecordRunSummary(ctx, summaryOf("flaky", "2026-12-20", &key, at)); err != nil {
		t.Fatal(err)
	}
	if _, err := store.ClearReliability(ctx, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := store.MarkPassedOnRetry(ctx, "sha256:1", "retry", true); err != nil {
		t.Fatal(err)
	}
	failures, err := store.BuildFailures(ctx, ReliabilityFilter{})
	if err != nil || len(failures) != 1 {
		t.Fatalf("build failures = %+v, %v, want the row that was made again", failures, err)
	}
	encoded, err := json.Marshal(failures[0])
	if err != nil || strings.Contains(string(encoded), "last_at") {
		t.Errorf("encoded as %s, %v, want no last time", encoded, err)
	}
}
