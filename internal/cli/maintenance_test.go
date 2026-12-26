package cli

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/config"
)

func TestMaintenanceCleansUpEachKindUnlessItIsExternal(t *testing.T) {
	store, workspace, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	oldID := strings.Repeat("0a", 16)
	outputs := filepath.Join(workspace, "artifacts", oldID)
	if err := os.MkdirAll(outputs, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRun(context.Background(), build.Run{
		ID: oldID, Repository: "repo", Commit: strings.Repeat("a", 40), Status: "succeeded",
		Trigger: "manual", StartedAt: old, FinishedAt: old,
	}); err != nil {
		t.Fatal(err)
	}
	runs := func() int {
		list, err := store.Runs(context.Background(), "")
		if err != nil {
			t.Fatal(err)
		}
		return len(list)
	}

	var out bytes.Buffer
	cfg := config.Config{ArtifactRetention: 30,
		Maintenance: config.MaintenanceConfig{External: []string{config.CleanupBuildHistory}}}
	cleanup := maintenance{store: store, cfg: cfg, out: &out, now: func() time.Time { return now },
		artifactRoot: filepath.Join(workspace, "artifacts")}
	if err := cleanup.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs() != 1 || !strings.Contains(out.String(), "build_history: not cleaned up here") ||
		!strings.Contains(out.String(), "credential_audit: removed") {
		t.Fatalf("external build history was touched or not reported (%d runs left):\n%s", runs(), out.String())
	}

	out.Reset()
	cleanup.cfg.Maintenance.External = nil
	if err := cleanup.runOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	if runs() != 0 || !strings.Contains(out.String(), "removed 1 completed runs older than 30 days") {
		t.Fatalf("build history was not cleaned up (%d runs left):\n%s", runs(), out.String())
	}
	if _, err := os.Stat(outputs); !os.IsNotExist(err) {
		t.Fatalf("the pruned run's stored outputs are still on disk: %v", err)
	}
}

func TestMaintenanceRunNeedsTheRunVerb(t *testing.T) {
	if err := Run([]string{"maintenance", "go"}, strings.NewReader(""), &bytes.Buffer{}, nil); err == nil {
		t.Fatal("an unknown maintenance verb should fail")
	}
	var out bytes.Buffer
	if err := Run([]string{"maintenance", "--help"}, strings.NewReader(""), &out, nil); err != nil ||
		!strings.Contains(out.String(), "maintenance.external") {
		t.Fatalf("help = %q, %v", out.String(), err)
	}
}

func TestMaintenanceAgesOutTheReliabilitySummary(t *testing.T) {
	store, _, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	for _, run := range []struct{ id, day string }{{"old", "2026-01-02"}, {"new", "2026-12-20"}} {
		started, _ := time.Parse(time.DateOnly, run.day)
		if err := store.SaveRun(ctx, build.Run{ID: run.id, Repository: "r", Commit: strings.Repeat("a", 40),
			Status: "succeeded", Trigger: "manual", StartedAt: started, FinishedAt: started}); err != nil {
			t.Fatal(err)
		}
		if err := store.RecordRunSummary(ctx, build.RunSummary{RunID: run.id, At: started, Counts: []build.SummaryCount{
			{Key: build.SummaryKey{Day: run.day, Repository: "https://example.com/a/b"}, Runs: 1}}}); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	cleanup := maintenance{store: store, out: &out, now: func() time.Time { return now },
		cfg: config.Config{Maintenance: config.MaintenanceConfig{External: []string{config.CleanupReliability}}}}
	if err := cleanup.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if oldest, _ := store.OldestReliabilityDay(ctx); oldest != "2026-01-02" {
		t.Fatalf("an external summary was cleaned up; oldest day %q\n%s", oldest, out.String())
	}
	cleanup.cfg.Maintenance.External = nil
	if err := cleanup.runOnce(ctx); err != nil {
		t.Fatal(err)
	}
	if oldest, _ := store.OldestReliabilityDay(ctx); oldest != "2026-12-20" ||
		!strings.Contains(out.String(), "kept 180 days, from default") {
		t.Fatalf("oldest day %q after cleanup, want 2026-12-20\n%s", oldest, out.String())
	}
}

func TestReliabilityClearAsksFirstAndChecksTheDate(t *testing.T) {
	workspace := t.TempDir()
	var out bytes.Buffer
	if err := Run([]string{"reliability", "clear", "--before", "June", "-w", workspace}, strings.NewReader(""), &out, nil); err == nil {
		t.Fatal("a malformed date should fail")
	}
	out.Reset()
	if err := Run([]string{"reliability", "clear", "--before=2026-06-30", "-w", workspace}, strings.NewReader("n\n"), &out, nil); err != nil ||
		!strings.Contains(out.String(), "every day before 2026-06-30") || !strings.Contains(out.String(), "Nothing was deleted") {
		t.Fatalf("output = %q, %v", out.String(), err)
	}
	out.Reset()
	if err := Run([]string{"reliability", "clear", "--yes", "-w", workspace}, strings.NewReader(""), &out, nil); err != nil ||
		!strings.Contains(out.String(), "Deleted 0 rows") {
		t.Fatalf("output = %q, %v", out.String(), err)
	}
}
