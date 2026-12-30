package localdata

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"app/internal/activity"
	"app/internal/build"
)

func TestRunningBuildsAndOperations(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	const url = "https://example.com/acme/app"
	if err := store.RegisterRepositories(ctx, []build.Repository{{ID: "app", URL: url, FullName: "acme/app"}}); err != nil {
		t.Fatal(err)
	}
	start := time.Now().UTC().Add(-time.Hour).Truncate(time.Second)
	expect := func(now time.Time, queued int, want ...string) {
		t.Helper()
		running, err := store.Running(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, event := range running.Running {
			got = append(got, strings.TrimSpace(fmt.Sprintf("%s %s %d %s", event.Instance, event.Run, event.Job, event.Message)))
		}
		if !slices.Equal(got, want) || running.Queued != queued || !running.At.Equal(now) {
			t.Errorf("queued %d, running:\n%s\nwant %d:\n%s", running.Queued, strings.Join(got, "\n"), queued, strings.Join(want, "\n"))
		}
	}
	expect(time.Now(), 0)

	for _, request := range []build.TriggerRequest{
		{EventID: "1", RepositoryURL: url, Commit: "one", Trigger: "webhook"},
		{EventID: "2", RepositoryURL: url, Commit: "two", Trigger: "tag", Promotion: "production"},
	} {
		if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
	}
	if _, _, err := store.ClaimBuildJob(ctx, "host-1", time.Minute); err != nil {
		t.Fatal(err)
	}
	// The run of an earlier attempt is over; the one that runs now counts.
	for id, status := range map[string]string{"old": "failed", "run": "running"} {
		if err := store.SaveRun(ctx, build.Run{ID: id, Repository: "app", Commit: "one", Status: status, StartedAt: start}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	for process, at := range map[string]time.Time{"live": now.Add(-activity.RunningFor / 2), "killed": now.Add(-activity.RunningFor - time.Second)} {
		if err := store.SaveRunning(ctx, process, at, []activity.Event{{At: start.Add(time.Second), Instance: process, Message: "Cloning."}}); err != nil {
			t.Fatal(err)
		}
	}
	expect(now, 1, "host-1 run 1 Building, queued by webhook.", "live  0 Cloning.")

	if _, _, err := store.ClaimBuildJob(ctx, "host-2", time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := store.StartInlineBuild(ctx, build.TriggerRequest{RepositoryURL: url, Commit: "three", Trigger: "manual"}, "inline:laptop:42", time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRunning(ctx, "live", now, nil); err != nil {
		t.Fatal(err)
	}
	expect(now, 0, "host-1 run 1 Building, queued by webhook.", "host-2  2 Releasing (production), queued by tag.", "laptop  3 Building from the command line.")
	// Without a lease, a worker is gone and its builds with it.
	expect(now.Add(2*time.Minute), 0)

	if err := store.SaveRunning(ctx, "live", now.Add(2*time.Hour), nil); err != nil {
		t.Fatal(err)
	}
	var left int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM activity_running`).Scan(&left); err != nil || left != 0 {
		t.Errorf("%d dead processes are left, %v", left, err)
	}
}
