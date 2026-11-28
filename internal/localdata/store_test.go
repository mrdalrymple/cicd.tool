package localdata

import (
	"context"
	"path/filepath"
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
