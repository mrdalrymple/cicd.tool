package localdata

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"app/internal/build"
)

func TestCloseInterruptedEndsTheRunAndItsStageAndKeepsLogs(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), DatabaseFile)
	if err := Initialize(ctx, databasePath, filepath.Join(t.TempDir(), "artifacts")); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start, at := time.Unix(1000, 0).UTC(), time.Unix(2000, 0).UTC()
	for id, commit := range map[string]string{"crashed": "abc", "live": "def"} {
		if err := store.SaveRun(ctx, build.Run{ID: id, Repository: "git:1", Commit: commit, Status: "running",
			Trigger: "poll", StartedAt: start, BaseIdentity: "sha256:1"}); err != nil {
			t.Fatal(err)
		}
	}
	for _, stage := range []build.StageRun{
		{RunID: "crashed", Name: "build", Status: "succeeded", StartedAt: start, FinishedAt: start, OutputHash: "digest", Position: 1, KeptFrom: "earlier"},
		{RunID: "crashed", Name: "test", Status: "running", StartedAt: start, Position: 2,
			Phases: []build.StagePhaseRun{{Name: "container_setup", Status: "succeeded"}, {Name: "stage_run", Status: "running"}},
			Logs:   map[string]string{"container_setup": "built the image"}},
	} {
		if err := store.SaveStage(ctx, stage); err != nil {
			t.Fatal(err)
		}
	}
	closed, err := store.CloseInterrupted(ctx, "git:1", "abc", at)
	if err != nil || len(closed) != 1 || closed[0].ID != "crashed" {
		t.Fatalf("closed %+v, err = %v; want the crashed run", closed, err)
	}
	// A closed run is found like any other finished run of its inputs.
	found, err := store.Outcomes(ctx, "sha256:1")
	if err != nil || len(found) != 1 || found[0].Status != build.StatusInterrupted || !found[0].FinishedAt.Equal(at) {
		t.Fatalf("outcomes = %+v, err = %v", found, err)
	}
	if failure := found[0].Failure; failure == nil || failure.Kind != build.FailureInterrupted || failure.Stage != "test" || failure.Phase != "stage_run" {
		t.Fatalf("failure = %+v, want interrupted in test's steps", failure)
	}
	stages, err := store.Stages(ctx, "crashed")
	if err != nil || stages[0].Status != "succeeded" || stages[0].KeptFrom != "earlier" || stages[1].KeptFrom != "" || stages[1].Status != build.StatusInterrupted ||
		!stages[1].FinishedAt.Equal(at) || stages[1].Phases[1].Status != build.StatusInterrupted {
		t.Fatalf("stages = %+v, err = %v", stages, err)
	}
	logs, _, err := store.StageLogs(ctx, "crashed", "test")
	if err != nil || logs["container_setup"] != "built the image" {
		t.Fatalf("logs = %v, err = %v; closing the run must keep them", logs, err)
	}
	if again, err := store.CloseInterrupted(ctx, "git:1", "abc", at); err != nil || len(again) != 0 {
		t.Fatalf("second close = %+v, err = %v", again, err)
	}
}
