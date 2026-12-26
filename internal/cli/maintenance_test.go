package cli

import (
	"bytes"
	"context"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/config"
)

func TestMaintenanceCleansUpEachKindUnlessItIsExternal(t *testing.T) {
	store, _, err := openStore(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	old := now.AddDate(0, 0, -40)
	if err := store.SaveRun(context.Background(), build.Run{
		ID: "old", Repository: "repo", Commit: strings.Repeat("a", 40), Status: "succeeded",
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
	cleanup := maintenance{store: store, cfg: cfg, out: &out, now: func() time.Time { return now }}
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
