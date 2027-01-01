package localdata

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"app/internal/activity"
	"app/internal/build"
)

func TestActivityIsReadInPages(t *testing.T) {
	ctx := context.Background()
	store, err := OpenStore(ctx, filepath.Join(t.TempDir(), DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if err := store.RegisterRepositories(ctx, []build.Repository{{ID: "git:tool", URL: "https://github.com/acme/tool", FullName: "acme/tool"}}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 30, 12, 0, 0, 0, time.UTC)
	save := func(events ...activity.Event) {
		t.Helper()
		for index := range events {
			events[index].At = now
			now = now.Add(time.Hour)
		}
		if err := store.SaveActivity(ctx, events); err != nil {
			t.Fatal(err)
		}
	}
	read := func(query activity.Query, want string) activity.Page {
		t.Helper()
		page, err := store.Activity(ctx, query)
		if err != nil {
			t.Fatal(err)
		}
		got := fmt.Sprintf("next %d more %v:", page.Next, page.More)
		for _, event := range page.Events {
			got += " " + event.Message
		}
		if got != want {
			t.Errorf("%+v = %q, want %q", query, got, want)
		}
		return page
	}
	read(activity.Query{Limit: 2}, "next 0 more false:")
	save(activity.Event{Component: "server", Instance: "web", Message: "one"},
		activity.Event{Component: "webhook", Instance: "web", Repository: "https://github.com/Acme/tool.git", Message: "two"},
		activity.Event{Component: "git", Instance: "worker", Repository: "https://github.com/acme/tool.git", Commit: "abc", Job: 7, Run: "r", Message: "three"},
		activity.Event{Component: "git", Instance: "worker", Repository: "https://github.com/acme/other", Problem: true, Message: "four"})

	page := read(activity.Query{Limit: 2}, "next 4 more true: three four")
	if !slices.Equal(page.Components, []string{"git", "server", "webhook"}) || !slices.Equal(page.Instances, []string{"web", "worker"}) {
		t.Errorf("choices = %v, %v", page.Components, page.Instances)
	}
	if three := page.Events[0]; three.Commit != "abc" || three.Job != 7 || three.Run != "r" ||
		!three.At.Equal(time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)) || !page.Events[1].Problem {
		t.Errorf("events = %+v", page.Events)
	}
	read(activity.Query{Limit: 2, Before: 3}, "next 4 more false: one two")
	read(activity.Query{Limit: 2, After: 1}, "next 3 more true: two three")
	read(activity.Query{Limit: 2, After: 3}, "next 4 more false: four")
	read(activity.Query{Limit: 9, Component: "git", Instance: "worker"}, "next 4 more false: three four")
	read(activity.Query{Limit: 9, Repository: "acme/TOOL.git"}, "next 4 more false: two three")
	read(activity.Query{Limit: 9, Repository: "acme/t__l"}, "next 4 more false:")
	read(activity.Query{Limit: 9, Problems: true}, "next 4 more false: four")
	// What a filter leaves out is not asked for again.
	read(activity.Query{Limit: 9, After: 1, Component: "server"}, "next 4 more false:")

	if removed, err := store.PruneActivity(ctx, time.Date(2026, 12, 30, 14, 0, 0, 0, time.UTC)); err != nil || removed != 2 {
		t.Errorf("pruned %d, %v", removed, err)
	}
	read(activity.Query{Limit: 9}, "next 4 more false: three four")
	if removed, err := store.PruneActivity(ctx, now); err != nil || removed != 2 {
		t.Errorf("pruned %d, %v", removed, err)
	}
	// Later events still come after the ones already shown.
	read(activity.Query{Limit: 9, After: 4}, "next 4 more false:")
	save(activity.Event{Component: "server", Message: "five"})
	read(activity.Query{Limit: 9, After: 4}, "next 5 more false: five")
}
