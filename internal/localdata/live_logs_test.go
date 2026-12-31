package localdata

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
)

func TestLiveLogsAreReadWhileAStageRunsAndReplacedWhenItIsSaved(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const phase = "container_setup"
	stage := build.StageRun{RunID: "run", Name: "build", Status: "running", StartedAt: time.Unix(1, 0), Logs: map[string]string{phase: "note\n"}}
	if err := store.SaveStage(ctx, stage); err != nil {
		t.Fatal(err)
	}
	save := func(seq, keepFrom int, text string) {
		t.Helper()
		if err := store.SaveLiveLogs(ctx, []build.LiveLogChunk{{RunID: "run", Stage: "build", Phase: phase, Seq: seq, KeepFrom: keepFrom, Text: text}}); err != nil {
			t.Fatal(err)
		}
	}
	check := func(want string, wantLast int) {
		t.Helper()
		logs, last, found, err := store.StageLogsNow(ctx, "run", "build")
		if err != nil || !found || logs[phase] != want || last[phase] != wantLast {
			t.Fatalf("logs = %q, %v, %v, %v; want %q up to %d", logs, last, found, err, want, wantLast)
		}
	}
	save(1, 1, "one\n")
	save(1, 1, "one\n") // tried again
	save(2, 1, "two\n")
	check("note\none\ntwo\n", 2)
	if text, next, err := store.LiveLogAfter(ctx, "run", "build", phase, 1); err != nil || text != "two\n" || next != 2 {
		t.Fatalf("after 1 = %q, %d, %v", text, next, err)
	}
	save(3, 3, "three\n")
	check("note\n[earlier output truncated]\nthree\n", 3)
	if _, found, err := store.StageLogs(ctx, "run", "other"); err != nil || found {
		t.Fatalf("a stage without a record was found: %v", err)
	}

	stage.Status, stage.Logs[phase] = "succeeded", "note\nall\n"
	if err := store.SaveStage(ctx, stage); err != nil {
		t.Fatal(err)
	}
	check("note\nall\n", 0)
	save(4, 1, "late\n") // from a server that lost the stage
	check("note\nall\n", 0)
	if text, next, err := store.LiveLogAfter(ctx, "run", "build", phase, 3); err != nil || text != "" || next != 3 {
		t.Fatalf("after the end = %q, %d, %v", text, next, err)
	}
}

func TestLiveLogsOfAnInterruptedRunStayUntilItIsDeleted(t *testing.T) {
	ctx := context.Background()
	runID := strings.Repeat("a", 32)
	for name, remove := range map[string]func(*Store, string) error{
		"delete": func(s *Store, root string) error { return s.DeleteRun(ctx, runID, root) },
		"clear":  func(s *Store, root string) error { _, err := s.ClearCompletedRuns(ctx, root); return err },
		"prune": func(s *Store, root string) error {
			_, err := s.PruneBefore(ctx, time.Now(), root)
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			start := time.Unix(1, 0)
			if err := store.SaveRun(ctx, build.Run{ID: runID, Repository: "repo", Commit: "c", Status: "running", StartedAt: start}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveStage(ctx, build.StageRun{RunID: runID, Name: "build", Status: "running", StartedAt: start}); err != nil {
				t.Fatal(err)
			}
			if err := store.SaveLiveLogs(ctx, []build.LiveLogChunk{{RunID: runID, Stage: "build", Phase: "container_setup", Seq: 1, KeepFrom: 1, Text: "so far\n"}}); err != nil {
				t.Fatal(err)
			}
			if _, err := store.CloseInterrupted(ctx, "repo", "c", start.Add(time.Minute)); err != nil {
				t.Fatal(err)
			}
			if logs, _, err := store.StageLogs(ctx, runID, "build"); err != nil || logs["container_setup"] != "so far\n" {
				t.Fatalf("logs of the interrupted run = %v, %v", logs, err)
			}
			if err := remove(store, t.TempDir()); err != nil {
				t.Fatal(err)
			}
			var left int
			if err := store.db.QueryRow(`SELECT COUNT(*) FROM live_logs`).Scan(&left); err != nil || left != 0 {
				t.Fatalf("%d chunks left, %v", left, err)
			}
		})
	}
}
