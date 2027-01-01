package localdata

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"app/internal/build"
)

func detachedStore(t *testing.T) *Store {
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

func abandonedNow(t *testing.T, store *Store) []build.AbandonedStage {
	t.Helper()
	abandoned, err := store.AbandonedStages(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return abandoned
}

func TestDetachedStageIsFoundByItsJobUntilItIsDeleted(t *testing.T) {
	store, ctx := detachedStore(t), context.Background()
	at := time.UnixMilli(1000_005).UTC()
	older := build.DetachedStage{RunID: "run", Stage: "build", EventID: "job", Platform: "linux/amd64", Handle: `{"pod":"a"}`, StartedAt: at}
	newer := build.DetachedStage{RunID: "run", Stage: "test", EventID: "job", Handle: `{"pod":"b"}`, StartedAt: at.Add(time.Second)}
	for _, stage := range []build.DetachedStage{older, newer} {
		if err := store.SaveDetachedStage(ctx, stage); err != nil {
			t.Fatal(err)
		}
	}
	if got, found, err := store.DetachedStage(ctx, "job"); err != nil || !found || got != newer {
		t.Fatalf("got %+v %v %v, want the newest", got, found, err)
	}
	if err := store.DeleteDetachedStage(ctx, "run", "test"); err != nil {
		t.Fatal(err)
	}
	if got, found, err := store.DetachedStage(ctx, "job"); err != nil || !found || got != older {
		t.Fatalf("got %+v %v %v, want the other", got, found, err)
	}
	if _, found, err := store.DetachedStage(ctx, "another job"); err != nil || found {
		t.Fatalf("found %v %v for another job", found, err)
	}
}

// expireLeases ends every lease now, as if its holder had died a while ago.
func expireLeases(t *testing.T, store *Store) {
	t.Helper()
	if _, err := store.db.Exec(`UPDATE build_queue SET lease_until=1 WHERE status='running'`); err != nil {
		t.Fatal(err)
	}
}

func TestStagesAreAbandonedOnlyWhenTheirJobHasEnded(t *testing.T) {
	ctx := context.Background()
	request := build.TriggerRequest{RepositoryURL: "https://example.com/a/b", Commit: "abc", EventID: "job"}
	claim := func(t *testing.T, store *Store, lease time.Duration) BuildJob {
		t.Helper()
		if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
		claimed, found, err := store.ClaimBuildJob(ctx, "worker", lease)
		if err != nil || !found {
			t.Fatalf("claim: %v %v", found, err)
		}
		if err := store.SaveDetachedStage(ctx, build.DetachedStage{RunID: "run", Stage: "build", EventID: claimed.Request.EventID, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		return claimed
	}
	expect := func(t *testing.T, store *Store, count int, cancelled bool) {
		t.Helper()
		got := abandonedNow(t, store)
		if len(got) != count || count == 1 && got[0].Cancelled != cancelled {
			t.Fatalf("abandoned = %+v, want %d, cancelled %v", got, count, cancelled)
		}
	}
	t.Run("stopped, then cancelled while queued", func(t *testing.T) {
		store := detachedStore(t)
		claimed := claim(t, store, time.Hour)
		expect(t, store, 0, false)
		if err := store.ReleaseBuildJob(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		expect(t, store, 0, false)
		if _, err := store.CancelBuilds(ctx); err != nil {
			t.Fatal(err)
		}
		expect(t, store, 1, true)
	})
	t.Run("cancelled just before a stop", func(t *testing.T) {
		store := detachedStore(t)
		claimed := claim(t, store, time.Hour)
		if _, err := store.CancelBuilds(ctx); err != nil {
			t.Fatal(err)
		}
		if err := store.ReleaseBuildJob(ctx, claimed); err != nil {
			t.Fatal(err)
		}
		expect(t, store, 1, true)
	})
	t.Run("cancelled just before a crash", func(t *testing.T) {
		store := detachedStore(t)
		claim(t, store, time.Hour)
		if _, err := store.CancelBuilds(ctx); err != nil {
			t.Fatal(err)
		}
		expect(t, store, 0, false)
		expireLeases(t, store)
		expect(t, store, 1, true)
	})
	t.Run("crashed", func(t *testing.T) {
		store := detachedStore(t)
		claim(t, store, time.Hour)
		expireLeases(t, store)
		expect(t, store, 0, false) // back in the queue
		again, found, err := store.ClaimBuildJob(ctx, "worker", time.Hour)
		if err != nil || !found || again.Request.EventID != "job" {
			t.Fatalf("claim = %+v %v %v, want the same job", again, found, err)
		}
	})
	t.Run("a run command that died", func(t *testing.T) {
		store := detachedStore(t)
		inline, err := store.StartInlineBuild(ctx, request, "terminal", time.Hour)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SaveDetachedStage(ctx, build.DetachedStage{RunID: "run", Stage: "build", EventID: inline.Request.EventID, StartedAt: time.Now()}); err != nil {
			t.Fatal(err)
		}
		expect(t, store, 0, false)
		expireLeases(t, store)
		expect(t, store, 1, false)
	})
}

func TestCloseRunEndsOnlyARunningRun(t *testing.T) {
	ctx := context.Background()
	for _, cancelled := range []bool{true, false} {
		store := detachedStore(t)
		start, at := time.Unix(1000, 0).UTC(), time.Unix(2000, 0).UTC()
		if err := store.SaveRun(ctx, build.Run{ID: "run", Repository: "git:1", Commit: "abc", Status: "running", StartedAt: start}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveStage(ctx, build.StageRun{RunID: "run", Name: "build", Status: "running", StartedAt: start, Position: 1,
			Phases: []build.StagePhaseRun{{Name: "stage_run", Status: "running"}}}); err != nil {
			t.Fatal(err)
		}
		status, kind := build.StatusInterrupted, build.FailureInterrupted
		if cancelled {
			status, kind = "failed", build.FailureKilled
		}
		run, closed, err := store.CloseRun(ctx, "run", cancelled, at)
		if err != nil || !closed || run.Status != status || run.Failure.Kind != kind || run.Failure.Stage != "build" || run.Failure.Phase != "stage_run" {
			t.Fatalf("run = %+v failure %+v, %v %v", run, run.Failure, closed, err)
		}
		if stages, err := store.Stages(ctx, "run"); err != nil || stages[0].Status != status || stages[0].Phases[0].Status != status {
			t.Fatalf("stages = %+v, %v", stages, err)
		}
		if _, closed, err := store.CloseRun(ctx, "run", !cancelled, at); err != nil || closed {
			t.Fatalf("a finished run was closed again: %v %v", closed, err)
		}
	}
}
