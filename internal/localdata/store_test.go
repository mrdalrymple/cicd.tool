package localdata

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/packagestore"
)

func TestStorePersistsRepositoryRunStagesAndWebhookDeduplication(t *testing.T) {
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
	run := build.Run{ID: "run-1", Repository: repo.ID, Commit: "abc123", Status: "succeeded", Trigger: "manual", StartedAt: time.Now(),
		EffectiveIdentity: "sha256:1", Version: "1.4.12.7",
		Inputs: &build.Manifest{Version: 2, Commit: "abc123", Packages: []build.ManifestDependency{{Alias: "lib", Package: "acme/lib", Digest: "sha256:2"}},
			Signing: []build.ManifestSigning{{ID: "release", Signer: "sha256:3", Adds: []string{"*.sig"}}}}}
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
	if err != nil || len(commitRuns) != 1 || commitRuns[0].ID != run.ID || commitRuns[0].Version != run.Version {
		t.Fatalf("builds for repository commit = %#v err=%v; want only run-1", commitRuns, err)
	}
	phases := []build.StagePhaseRun{
		{Name: "container_setup", Status: "succeeded", Detail: "Image already exists; reusing stage-image."},
	}
	if err := store.SaveStage(ctx, build.StageRun{
		RunID: run.ID, Name: "build", Status: "succeeded", StartedAt: run.StartedAt, Phases: phases,
	}); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(ctx, run.ID)
	if err != nil || len(runs) != 1 || runs[0].Status != "succeeded" ||
		!reflect.DeepEqual(runs[0].Inputs, run.Inputs) || runs[0].EffectiveIdentity != run.EffectiveIdentity || runs[0].Version != run.Version {
		t.Fatalf("runs=%#v err=%v", runs, err)
	}
	stages, err := store.Stages(ctx, run.ID)
	if err != nil || len(stages) != 1 || stages[0].Name != "build" ||
		len(stages[0].Phases) != 1 || stages[0].Phases[0] != phases[0] {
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

func TestStoreMigratesExistingStageRowsWithEmptyPhases(t *testing.T) {
	ctx := context.Background()
	databasePath := filepath.Join(t.TempDir(), DatabaseFile)
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE stage_runs (
		run_id TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL,
		started_at TEXT NOT NULL, finished_at TEXT NOT NULL, error TEXT NOT NULL,
		output_hash TEXT NOT NULL, PRIMARY KEY (run_id, name)
	)`); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO stage_runs
		(run_id,name,status,started_at,finished_at,error,output_hash)
		VALUES ('legacy-run','build','succeeded','2026-01-01T00:00:00Z','','','')`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	store, err := OpenStore(ctx, databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	stages, err := store.Stages(ctx, "legacy-run")
	if err != nil || len(stages) != 1 || len(stages[0].Phases) != 0 {
		t.Fatalf("migrated stages = %#v, err=%v; want legacy stage with no phases", stages, err)
	}
}

func TestStorePersistsPollingSnapshotsIndependently(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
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
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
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
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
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

func TestStoreDeleteRunRemovesItsStagesAndArtifactsOnly(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const runID = "11111111111111111111111111111111"
	const otherID = "22222222222222222222222222222222"
	now := time.Now().UTC()
	for _, id := range []string{runID, otherID} {
		if err := store.SaveRun(ctx, build.Run{
			ID: id, Repository: "repo", Commit: "commit", Status: "succeeded",
			Trigger: "manual", StartedAt: now, FinishedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveStage(ctx, build.StageRun{
			RunID: id, Name: "build", Status: "succeeded", StartedAt: now, FinishedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	artifactRoot := t.TempDir()
	for _, id := range []string{runID, otherID} {
		path := filepath.Join(artifactRoot, id, "stages", "build", "output")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	if err := store.DeleteRun(ctx, runID, artifactRoot); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(ctx, "")
	if err != nil || len(runs) != 1 || runs[0].ID != otherID {
		t.Fatalf("remaining runs = %#v, err=%v; want only %s", runs, err, otherID)
	}
	stages, err := store.Stages(ctx, runID)
	if err != nil || len(stages) != 0 {
		t.Fatalf("deleted run stages = %#v, err=%v; want none", stages, err)
	}
	if _, err := os.Stat(filepath.Join(artifactRoot, runID)); !os.IsNotExist(err) {
		t.Fatalf("deleted run artifacts still exist (stat error %v)", err)
	}
	if _, err := os.Stat(filepath.Join(artifactRoot, otherID, "stages", "build", "output")); err != nil {
		t.Fatalf("unrelated run artifacts were removed: %v", err)
	}
}

func TestStoreClearCompletedRunsPreservesActiveRuns(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	const completedID = "33333333333333333333333333333333"
	const activeID = "44444444444444444444444444444444"
	now := time.Now().UTC()
	for _, run := range []build.Run{
		{ID: completedID, Repository: "repo", Commit: "done", Status: "succeeded", Trigger: "manual", StartedAt: now, FinishedAt: now},
		{ID: activeID, Repository: "repo", Commit: "active", Status: "running", Trigger: "manual", StartedAt: now},
	} {
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
		if err := store.SaveStage(ctx, build.StageRun{
			RunID: run.ID, Name: "build", Status: run.Status, StartedAt: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	artifactRoot := t.TempDir()
	for _, id := range []string{completedID, activeID} {
		path := filepath.Join(artifactRoot, id, "output")
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(id), 0o600); err != nil {
			t.Fatal(err)
		}
	}

	deleted, err := store.ClearCompletedRuns(ctx, artifactRoot)
	if err != nil || deleted != 1 {
		t.Fatalf("cleared %d runs, err=%v; want one completed run", deleted, err)
	}
	runs, err := store.Runs(ctx, "")
	if err != nil || len(runs) != 1 || runs[0].ID != activeID {
		t.Fatalf("remaining runs = %#v, err=%v; want active run %s", runs, err, activeID)
	}
	stages, err := store.Stages(ctx, completedID)
	if err != nil || len(stages) != 0 {
		t.Fatalf("cleared run stages = %#v, err=%v; want none", stages, err)
	}
	if _, err := os.Stat(filepath.Join(artifactRoot, completedID)); !os.IsNotExist(err) {
		t.Fatalf("completed run artifacts still exist (stat error %v)", err)
	}
	if _, err := os.Stat(filepath.Join(artifactRoot, activeID, "output")); err != nil {
		t.Fatalf("active run artifacts were removed: %v", err)
	}
	if err := store.DeleteRun(ctx, activeID, artifactRoot); err == nil {
		t.Fatal("deleting an active run should fail")
	}
}

func TestStoreReturnsStageLogsAndExecutionOrder(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	now := time.Unix(1, 0).UTC()
	for _, stage := range []build.StageRun{
		{RunID: "run", Name: "alpha", Status: "skipped", StartedAt: now, Position: 2},
		{RunID: "run", Name: "zulu", Status: "failed", StartedAt: now, Position: 1,
			Logs: map[string]string{"stage_run": "boom\n"}},
	} {
		if err := store.SaveStage(ctx, stage); err != nil {
			t.Fatal(err)
		}
	}
	stages, err := store.Stages(ctx, "run")
	if err != nil {
		t.Fatal(err)
	}
	if len(stages) != 2 || stages[0].Name != "zulu" || stages[1].Name != "alpha" {
		t.Fatalf("stages = %#v, want execution order", stages)
	}
	logs, found, err := store.StageLogs(ctx, "run", "zulu")
	if err != nil || !found || logs["stage_run"] != "boom\n" {
		t.Fatalf("logs = %v, %v, %v", logs, found, err)
	}
	if logs, found, err := store.StageLogs(ctx, "run", "alpha"); err != nil || !found || len(logs) != 0 {
		t.Fatalf("logs of skipped stage = %v, %v, %v", logs, found, err)
	}
	if _, found, err := store.StageLogs(ctx, "run", "missing"); err != nil || found {
		t.Fatalf("unknown stage found = %v, err = %v", found, err)
	}
}

func TestAPlannedStageTakesItsStartTimeWhenItRuns(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	started := time.Unix(1, 0).UTC()
	stage := build.StageRun{RunID: "run", Name: "build", Status: "pending", Position: 1}
	for _, want := range []build.StageRun{
		stage,
		{RunID: "run", Name: "build", Status: "running", StartedAt: started, Position: 1},
		{RunID: "run", Name: "build", Status: "succeeded", StartedAt: started, FinishedAt: started.Add(time.Minute), Position: 1},
	} {
		if err := store.SaveStage(ctx, want); err != nil {
			t.Fatal(err)
		}
		stages, err := store.Stages(ctx, "run")
		if err != nil || len(stages) != 1 {
			t.Fatalf("stages = %+v, %v", stages, err)
		}
		if got := stages[0]; got.Status != want.Status || !got.StartedAt.Equal(want.StartedAt) || !got.FinishedAt.Equal(want.FinishedAt) {
			t.Errorf("stage = %+v, want %+v", got, want)
		}
	}
}

func TestLatestRunStatusesReportsNewestRunPerCommit(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	start := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, run := range []build.Run{
		// Saved newest first, within one second, so order must come from the time.
		{ID: "new", Repository: "repo", Commit: "a", Status: "succeeded", StartedAt: start.Add(time.Millisecond)},
		{ID: "old", Repository: "repo", Commit: "a", Status: "failed", StartedAt: start},
		{ID: "other", Repository: "elsewhere", Commit: "b", Status: "failed", StartedAt: start},
	} {
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	statuses, err := store.LatestRunStatuses(ctx, "repo")
	if err != nil {
		t.Fatal(err)
	}
	if len(statuses) != 1 || statuses["a"] != "succeeded" {
		t.Fatalf("statuses = %v, want only commit a succeeded", statuses)
	}
}

func TestPackageConsumersCountsEachBuildOnce(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for index, id := range []string{"older", "newer"} {
		if err := store.SaveRun(ctx, build.Run{ID: id, Status: "succeeded", StartedAt: time.Unix(int64(index+1), 0)}); err != nil {
			t.Fatal(err)
		}
		for _, alias := range []string{"a", "b"} {
			if err := store.SaveRunPackage(ctx, build.RunPackage{
				RunID: id, Role: build.PackageConsumed, Alias: alias, Package: "acme/lib",
				Selector: "1.0", Digest: "digest", Commit: "commit",
			}); err != nil {
				t.Fatal(err)
			}
		}
	}
	consumers, total, err := store.PackageConsumers(ctx, "acme/lib", "digest", "commit", "none", 1, 0)
	if err != nil || total != 2 || len(consumers) != 1 || consumers[0].RunID != "newer" {
		t.Fatalf("consumers = %+v, total = %d, err = %v", consumers, total, err)
	}
	// Another commit that published the same contents is a different version.
	if _, total, err := store.PackageConsumers(ctx, "acme/lib", "digest", "other", "none", 10, 0); err != nil || total != 0 {
		t.Fatalf("other commit: total = %d, err = %v", total, err)
	}
	// So is the same content in another signing profile.
	if _, total, err := store.PackageConsumers(ctx, "acme/lib", "digest", "commit", "production", 10, 0); err != nil || total != 0 {
		t.Fatalf("other profile: total = %d, err = %v", total, err)
	}
}

func TestPackageIndexKeepsLabelSetsApart(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), DatabaseFile)
	store, err := OpenStore(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	// As a version from before label sets and profiles left it.
	for _, statement := range []string{
		`DROP TABLE package_set_labels`,
		`CREATE TABLE package_labels (package TEXT NOT NULL, label TEXT NOT NULL, entry TEXT NOT NULL, PRIMARY KEY (package, label))`,
		`ALTER TABLE run_packages DROP COLUMN profile`,
		`INSERT INTO run_packages VALUES ('old','published','','acme/lib','1.0','digest','commit','repository','old')`,
	} {
		if _, err := store.db.ExecContext(ctx, statement); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.Close(); err != nil {
		t.Fatal(err)
	}
	if store, err = OpenStore(ctx, path); err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	records, err := store.RunPackages(ctx, "old")
	if err != nil || len(records) != 1 || records[0].Profile != packagestore.ProfileNone {
		t.Fatalf("earlier record = %+v, %v; want it unsigned", records, err)
	}
	pkg := packagestore.Package{Name: "acme/lib", Owner: "repository", Labels: []packagestore.Label{
		{Name: "1.0", Entry: "ordinary"}, {Set: "production", Name: "1.0", Entry: "promoted"},
	}}
	// Twice, because indexing replaces what was there.
	for range 2 {
		if err := store.IndexPackage(ctx, pkg); err != nil {
			t.Fatal(err)
		}
	}
	var count int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM package_set_labels`).Scan(&count); err != nil || count != 2 {
		t.Fatalf("indexed labels = %d, %v, want 2", count, err)
	}
}

func TestOutcomesFindsFinishedBuildsOfAnIdentity(t *testing.T) {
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
	start := time.Unix(1000, 0).UTC()
	save := func(id, status, identity, reused string, minutes int) {
		t.Helper()
		if err := store.SaveRun(ctx, build.Run{ID: id, Repository: "git:1", Commit: "abc", Status: status, Trigger: "manual",
			StartedAt: start.Add(time.Duration(minutes) * time.Minute), EffectiveIdentity: identity, ReusedRun: reused}); err != nil {
			t.Fatal(err)
		}
	}
	// A run recorded before base identities existed is matched on its
	// effective identity; a rebuild is matched on its base identity.
	if err := store.SaveRun(ctx, build.Run{ID: "rebuild", Repository: "git:1", Commit: "abc", Status: "succeeded",
		Trigger: "manual", StartedAt: start.Add(time.Minute), EffectiveIdentity: "sha256:marked",
		BaseIdentity: "sha256:1", RebuildReason: "base image patched"}); err != nil {
		t.Fatal(err)
	}
	save("older", "succeeded", "sha256:1", "", 0)
	save("newer", "succeeded", "sha256:1", "", 2)
	save("failed", "failed", "sha256:1", "", 3)
	save("running", "running", "sha256:1", "", 4)
	save("reuse", "succeeded", "sha256:1", "newer", 5)
	save("other", "succeeded", "sha256:2", "", 6)
	built, err := store.Outcomes(ctx, "sha256:1")
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, run := range built {
		ids = append(ids, run.ID)
	}
	if strings.Join(ids, ",") != "failed,newer,rebuild,older" {
		t.Fatalf("outcomes = %v, want failed,newer,rebuild,older", ids)
	}
	if built[2].RebuildReason != "base image patched" || built[2].BaseIdentity != "sha256:1" {
		t.Fatalf("rebuild read back as %+v", built[2])
	}
	runs, err := store.Runs(ctx, "reuse")
	if err != nil || len(runs) != 1 || runs[0].ReusedRun != "newer" {
		t.Fatalf("reuse = %+v err=%v", runs, err)
	}
	if none, err := store.Outcomes(ctx, ""); err != nil || len(none) != 0 {
		t.Fatalf("empty identity found %v err=%v", none, err)
	}
}

func TestFailuresAreStoredAndLinkedToTheRunThatPassed(t *testing.T) {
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
	start := time.Unix(1000, 0).UTC()
	save := func(id, kind string, minutes int) {
		t.Helper()
		run := build.Run{ID: id, Repository: "git:1", Commit: "abc", Status: "failed", Trigger: "manual",
			StartedAt: start.Add(time.Duration(minutes) * time.Minute), EffectiveIdentity: "sha256:1", BaseIdentity: "sha256:1",
			Failure: &build.Failure{Kind: kind, Stage: "test", Step: 2, Command: "npm test", ExitStatus: 1, Excerpt: "1 failing"}}
		if err := store.SaveRun(ctx, run); err != nil {
			t.Fatal(err)
		}
	}
	save("flaky", build.FailureBuild, 0)
	save("outage", build.FailureInfrastructure, 1)
	if err := store.MarkPassedOnRetry(ctx, "sha256:1", "retry", false); err != nil {
		t.Fatal(err)
	}
	runs, err := store.Runs(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	byID := map[string]build.Run{}
	for _, run := range runs {
		byID[run.ID] = run
	}
	flaky := byID["flaky"]
	if flaky.Failure == nil || *flaky.Failure != (build.Failure{Kind: build.FailureBuild, Stage: "test", Step: 2,
		Command: "npm test", ExitStatus: 1, Excerpt: "1 failing"}) || flaky.PassedOnRetry != "retry" {
		t.Fatalf("flaky run read back as %+v (failure %+v)", flaky, flaky.Failure)
	}
	if byID["outage"].PassedOnRetry != "" {
		t.Fatal("an infrastructure failure was marked as passed on retry")
	}
	// A second pass does not move the link.
	if err := store.MarkPassedOnRetry(ctx, "sha256:1", "later", false); err != nil {
		t.Fatal(err)
	}
	if runs, _ := store.Runs(ctx, "flaky"); runs[0].PassedOnRetry != "retry" {
		t.Fatalf("link moved to %q", runs[0].PassedOnRetry)
	}
}
