package cli

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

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

type fakeStageImages struct {
	down    map[string]bool // platforms whose engine is not running
	inUse   map[string]bool // references Docker refuses to remove
	removed []string
}

func (f *fakeStageImages) EngineRunning(_ context.Context, platform string) error {
	if f.down[platform] {
		return errors.New("engine is stopped")
	}
	return nil
}

func (f *fakeStageImages) RemoveImage(_ context.Context, _, reference string) (bool, error) {
	if f.inUse[reference] {
		return false, errors.New("image is in use by a container")
	}
	f.removed = append(f.removed, reference)
	return true, nil
}

func TestMaintenanceRemovesOnlyStageImagesNoBuildUses(t *testing.T) {
	store, _, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	ctx := context.Background()
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	for _, image := range []struct {
		reference, platform string
		days                int
	}{
		{"ci/busy:1", "linux/amd64", 31}, {"ci/old:1", "linux/amd64", 31}, {"ci/recent:1", "linux/amd64", 29},
		{"ci/windows:1", "windows/amd64", 31},
	} {
		if err := store.RecordImageUse(ctx, image.reference, image.platform, now.AddDate(0, 0, -image.days)); err != nil {
			t.Fatal(err)
		}
	}
	engine := &fakeStageImages{down: map[string]bool{"windows/amd64": true}, inUse: map[string]bool{"ci/busy:1": true}}
	never := config.Config{}
	if err := yaml.Unmarshal([]byte("docker: {unused_image_days: never}"), &never); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	cleanup := maintenance{store: store, cfg: never, out: &out, now: func() time.Time { return now }, images: engine}
	if err := cleanup.runOnce(ctx); err != nil || len(engine.removed) != 0 {
		t.Fatalf("never: removed %v, %v", engine.removed, err)
	}

	cleanup.cfg = config.Config{}
	err = cleanup.runOnce(ctx)
	if err == nil || !strings.Contains(err.Error(), "in use by a container") {
		t.Fatalf("a refused removal was not reported: %v", err)
	}
	if !slices.Equal(engine.removed, []string{"ci/old:1"}) || !strings.Contains(out.String(), "Left 1 for later") {
		t.Fatalf("removed %v, want only ci/old:1\n%s", engine.removed, out.String())
	}

	// The refused and the unreachable image are tried again.
	engine.inUse, engine.down, engine.removed = nil, nil, nil
	if err := cleanup.runOnce(ctx); err != nil || !slices.Equal(engine.removed, []string{"ci/busy:1", "ci/windows:1"}) {
		t.Fatalf("second cleanup removed %v, %v", engine.removed, err)
	}
}
