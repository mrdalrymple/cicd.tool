package localdata

import (
	"context"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"cicd/internal/build"
)

func TestStorePersistsRepositoryRunStagesAndWebhookDeduplication(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), "cicd.db")
	if err := Initialize(ctx, databasePath, filepath.Join(t.TempDir(), "artifacts")); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	repo := build.Repository{
		ID: "github:42", URL: "https://github.com/acme/tool.git", FullName: "acme/tool",
		Branches: []build.Branch{{Name: "main", Head: "abc123"}}, UpdatedAt: time.Now().UTC(),
	}
	if err := store.SaveRepository(ctx, repo); err != nil {
		t.Fatal(err)
	}
	loaded, err := store.RepositoryByURL(ctx, repo.URL)
	if err != nil || len(loaded.Branches) != 1 || loaded.Branches[0].Head != "abc123" {
		t.Fatalf("loaded repository=%#v err=%v", loaded, err)
	}
	run := build.Run{ID: "run-1", Repository: repo.ID, Commit: "abc123", Status: "succeeded", Trigger: "manual", StartedAt: time.Now()}
	if err := store.SaveRun(ctx, run); err != nil {
		t.Fatal(err)
	}
	otherCommit := run
	otherCommit.ID = "run-2"
	otherCommit.Commit = "def456"
	if err := store.SaveRun(ctx, otherCommit); err != nil {
		t.Fatal(err)
	}
	otherRepository := run
	otherRepository.ID = "run-3"
	otherRepository.Repository = "another-repository"
	if err := store.SaveRun(ctx, otherRepository); err != nil {
		t.Fatal(err)
	}
	commitRuns, err := store.RunsForCommit(ctx, repo.ID, run.Commit)
	if err != nil || len(commitRuns) != 1 || commitRuns[0].ID != run.ID {
		t.Fatalf("builds for repository commit = %#v err=%v; want only run-1", commitRuns, err)
	}
	if err := store.SaveStage(ctx, build.StageRun{RunID: run.ID, Name: "build", Status: "succeeded", StartedAt: run.StartedAt}); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(ctx, run.ID)
	if err != nil || len(runs) != 1 || runs[0].Status != "succeeded" {
		t.Fatalf("runs=%#v err=%v", runs, err)
	}
	stages, err := store.Stages(ctx, run.ID)
	if err != nil || len(stages) != 1 || stages[0].Name != "build" {
		t.Fatalf("stages=%#v err=%v", stages, err)
	}
	first, err := store.ClaimDelivery(ctx, "delivery-1")
	if err != nil || !first {
		t.Fatalf("first delivery claim=%v err=%v", first, err)
	}
	second, err := store.ClaimDelivery(ctx, "delivery-1")
	if err != nil || second {
		t.Fatalf("duplicate delivery claim=%v err=%v", second, err)
	}
}

func TestStorePersistsPollingSnapshotsIndependently(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "cicd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const repositoryURL = "https://github.com/acme/tool.git"

	if heads, exists, err := store.PollingHeads(ctx, repositoryURL); err != nil || exists || heads != nil {
		t.Fatalf("initial polling snapshot = %#v, exists=%v, err=%v; want missing", heads, exists, err)
	}
	if err := store.SavePollingHeads(ctx, repositoryURL, map[string]string{"main": "first", "feature": "side"}); err != nil {
		t.Fatal(err)
	}
	heads, exists, err := store.PollingHeads(ctx, repositoryURL)
	if err != nil || !exists || heads["main"] != "first" || heads["feature"] != "side" {
		t.Fatalf("saved polling snapshot = %#v, exists=%v, err=%v", heads, exists, err)
	}
	if err := store.SavePollingHeads(ctx, repositoryURL, map[string]string{"main": "second"}); err != nil {
		t.Fatal(err)
	}
	heads, exists, err = store.PollingHeads(ctx, repositoryURL)
	if err != nil || !exists || len(heads) != 1 || heads["main"] != "second" {
		t.Fatalf("replaced polling snapshot = %#v, exists=%v, err=%v; want only updated main head", heads, exists, err)
	}
}

func TestStoreReturnsMostRecentEventsNewestFirst(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "cicd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for index := 1; index <= 12; index++ {
		event := build.Event{
			Kind: "control_repo_updated", Message: "update " + strconv.Itoa(index),
			CurrentSHA: "old", UpdatedSHA: "new", OccurredAt: time.Unix(int64(index), 0).UTC(),
		}
		if err := store.RecordEvent(ctx, event); err != nil {
			t.Fatal(err)
		}
	}
	events, err := store.RecentEvents(ctx, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(events) != 10 || events[0].Message != "update 12" || events[9].Message != "update 3" ||
		events[0].CurrentSHA != "old" || events[0].UpdatedSHA != "new" {
		t.Fatalf("recent events = %#v, want the latest ten in newest-first order", events)
	}
	stats, err := store.BuildOperationalStats(ctx, time.Now().UTC().Add(-time.Hour))
	if err != nil || len(stats.Events) != 10 || stats.Events[0].Message != "update 12" {
		t.Fatalf("operational stats events = %#v, err=%v; want recent event log", stats.Events, err)
	}
}

func TestStorePrunesRepositoriesAndPollingSnapshotsNotInControlRepo(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), "cicd.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	registered := build.Repository{ID: "current", URL: "https://github.com/acme/current.git"}
	removed := build.Repository{ID: "removed", URL: "https://github.com/acme/removed.git"}
	for _, repo := range []build.Repository{registered, removed} {
		if err := store.SaveRepository(ctx, repo); err != nil {
			t.Fatal(err)
		}
		if err := store.SavePollingHeads(ctx, repo.URL, map[string]string{"main": "head"}); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.PruneRepositories(ctx, []string{registered.URL}); err != nil {
		t.Fatal(err)
	}
	repositories, err := store.Repositories(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if len(repositories) != 1 || repositories[0].URL != registered.URL {
		t.Fatalf("repositories after pruning = %#v, want only %q", repositories, registered.URL)
	}
	if heads, exists, err := store.PollingHeads(ctx, removed.URL); err != nil || exists || len(heads) != 0 {
		t.Fatalf("removed repository snapshot = %#v, exists=%v, err=%v; want no snapshot", heads, exists, err)
	}
	if heads, exists, err := store.PollingHeads(ctx, registered.URL); err != nil || !exists || heads["main"] != "head" {
		t.Fatalf("registered repository snapshot = %#v, exists=%v, err=%v; want snapshot preserved", heads, exists, err)
	}
}
