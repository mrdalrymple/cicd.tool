package localdata

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"app/internal/build"
)

func TestRepositoryChecks(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	register := func(urls ...string) {
		t.Helper()
		var repositories []build.Repository
		for _, url := range urls {
			repositories = append(repositories, build.Repository{ID: url, URL: url, FullName: url})
		}
		if err := store.RegisterRepositories(ctx, repositories); err != nil {
			t.Fatal(err)
		}
	}
	next := func(want string, wantCount int) time.Time {
		t.Helper()
		url, at, count, err := store.NextRepositoryCheck(ctx)
		if err != nil || url != want || count != wantCount {
			t.Fatalf("next = %q of %d, %v; want %q of %d", url, count, err, want, wantCount)
		}
		return at
	}
	claim := func(url string, last, now time.Time, want bool) {
		t.Helper()
		if claimed, err := store.ClaimRepositoryCheck(ctx, url, last, now); err != nil || claimed != want {
			t.Fatalf("claim of %q = %v, %v; want %v", url, claimed, err, want)
		}
	}
	next("", 0)
	register("a", "b")
	if repositories, err := store.Repositories(ctx); err != nil || len(repositories) != 2 || len(repositories[0].Branches) != 0 {
		t.Fatalf("repositories = %+v, %v", repositories, err)
	}
	// Whole seconds must sort before fractions of the same second.
	second := time.Unix(1000, 0)
	claim("a", next("a", 2), second.Add(time.Millisecond), true)
	claim("a", time.Time{}, second, false) // another server was first
	claim("b", next("b", 2), second, true)
	claim("b", next("b", 2), second.Add(time.Second), true)
	if at := next("a", 2); !at.Equal(second.Add(time.Millisecond)) {
		t.Errorf("a was checked at %s", at)
	}

	// Registering again keeps what is known, and forgets what is gone.
	if err := store.SaveRepository(ctx, build.Repository{ID: "b", URL: "b", FullName: "b", Branches: []build.Branch{{Name: "main", Head: "one"}}}); err != nil {
		t.Fatal(err)
	}
	register("b", "c")
	next("c", 2)
	if repository, err := store.RepositoryByURL(ctx, "b"); err != nil || len(repository.Branches) != 1 {
		t.Errorf("b = %+v, %v", repository, err)
	}
	claim("c", time.Time{}, second.Add(time.Minute), true)
	next("b", 2)
	if err := store.CheckRepositorySoon(ctx, "c"); err != nil {
		t.Fatal(err)
	}
	if at := next("c", 2); !at.IsZero() {
		t.Errorf("c was checked at %s", at)
	}
}

func TestPushQueued(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, request := range []build.TriggerRequest{
		{RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main", Commit: "one", EventType: "push", Trigger: "webhook"},
		{RepositoryURL: "https://github.com/acme/tool.git", Ref: "refs/heads/main", Commit: "two", EventType: "manual", Trigger: "web"},
	} {
		if _, err := store.EnqueueBuild(ctx, request, 10); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := store.CancelBuilds(ctx); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		ref, commit string
		want        bool
	}{
		{"refs/heads/main", "one", true}, // also once it was cancelled
		{"refs/heads/other", "one", false},
		{"refs/heads/main", "two", false},
	} {
		if got, err := store.PushQueued(ctx, "https://github.com/acme/tool", test.ref, test.commit); err != nil || got != test.want {
			t.Errorf("PushQueued(%s, %s) = %v, %v", test.ref, test.commit, got, err)
		}
	}
}
