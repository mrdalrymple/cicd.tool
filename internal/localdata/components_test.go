package localdata

import (
	"context"
	"testing"
	"time"

	"app/internal/build"
)

func TestComponentHealthPrefersRecentChecks(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	now := time.Now().UTC().Truncate(time.Millisecond) // as it is stored
	save := func(name, reporter, state, version string, age time.Duration) {
		t.Helper()
		if err := store.SaveComponentHealth(ctx, build.ComponentHealth{Name: name, Reporter: reporter, State: state,
			Version: version, CheckedAt: now.Add(-age), StaleAfter: 3 * time.Minute}); err != nil {
			t.Fatal(err)
		}
	}
	read := func() map[string]build.ComponentHealth {
		t.Helper()
		items, err := store.ComponentHealth(ctx, now)
		if err != nil {
			t.Fatal(err)
		}
		result := make(map[string]build.ComponentHealth)
		for _, item := range items {
			result[item.Name+"/"+item.Reporter] = item
		}
		if len(result) != len(items) {
			t.Fatalf("components = %+v, want one per reporter", items)
		}
		return result
	}
	save(build.ComponentAgents, "old-pod", build.ComponentOffline, "", time.Hour)
	save(build.ComponentAgents, "older-pod", build.ComponentOnline, "", 2*time.Hour)
	if got := read(); len(got) != 1 || got["agents/old-pod"].State != build.ComponentUnknown {
		t.Fatalf("components = %+v, want only the newest check, as unknown", got)
	}
	save(build.ComponentAgents, "pod", build.ComponentOnline, "", time.Second)
	if got := read(); len(got) != 1 || got["agents/pod"].State != build.ComponentOnline {
		t.Fatalf("components = %+v, want the running pod's check only", got)
	}
	save(build.ComponentAgents, "second", build.ComponentOffline, "", time.Second)
	if got := read(); len(got) != 2 || got["agents/second"].State != build.ComponentOffline {
		t.Fatalf("components = %+v, want both machines", got)
	}

	// A failed check keeps when it last worked.
	save(build.ComponentControlRepo, "", build.ComponentOnline, "abc", time.Minute)
	save(build.ComponentControlRepo, "", build.ComponentOffline, "abc", 0)
	repo := read()["control_repo/"]
	if repo.State != build.ComponentOffline || repo.Version != "abc" || !repo.LastOnlineAt.Equal(now.Add(-time.Minute)) {
		t.Fatalf("control repo = %+v, want offline with the last time it worked", repo)
	}

	if err := store.RemoveComponentHealth(ctx, "second"); err != nil {
		t.Fatal(err)
	}
	if _, err := store.PruneOperational(ctx, now.AddDate(0, 0, 8), OperationalRetention{WorkerDays: 7}); err != nil {
		t.Fatal(err)
	}
	if got := read(); len(got) != 0 {
		t.Fatalf("components after pruning = %+v", got)
	}
}
