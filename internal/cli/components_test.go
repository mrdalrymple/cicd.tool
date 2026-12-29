package cli

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"app/internal/build"
)

type savedComponents struct {
	items   []build.ComponentHealth
	removed string
}

func (s *savedComponents) SaveComponentHealth(_ context.Context, item build.ComponentHealth) error {
	s.items = append(s.items, item)
	return nil
}

func (s *savedComponents) RemoveComponentHealth(_ context.Context, reporter string) error {
	s.removed = reporter
	return nil
}

type fakeSynced struct{ remote string }

func (f fakeSynced) RemoteURL(context.Context) (string, error) { return f.remote, nil }
func (f fakeSynced) Head(context.Context) (string, error)      { return "abc123", nil }
func (f fakeSynced) CommitURL(_, sha string) (string, error) {
	return "https://host/commit/" + sha, nil
}

func TestControlRepoReporterKeepsTheVersionInUseAndHidesCredentials(t *testing.T) {
	store := &savedComponents{}
	report := controlRepoReporter(store, fakeSynced{"https://me:secret@github.com/acme/control.git"}, func() time.Duration { return time.Minute }, io.Discard)
	report(context.Background(), nil)
	report(context.Background(), errors.New("fetch https://me:secret@github.com/acme/control.git: could not resolve host"))
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	report(stopped, errors.New("stopped"))
	if len(store.items) != 2 {
		t.Fatalf("saved %d checks, want 2: a sync cut off by a stop says nothing", len(store.items))
	}
	ok, failed := store.items[0], store.items[1]
	if ok.State != build.ComponentOnline || ok.Summary != "github.com/acme/control" || ok.URL != "https://github.com/acme/control" ||
		ok.Version != "abc123" || ok.VersionURL != "https://host/commit/abc123" {
		t.Errorf("synced = %+v", ok)
	}
	if failed.State != build.ComponentOffline || failed.Version != "abc123" ||
		!strings.Contains(failed.Detail, "could not resolve host") || strings.Contains(failed.Detail, "secret") {
		t.Errorf("failed = %+v", failed)
	}
}

func TestReportComponentsTellsOfflineFromNotAvailable(t *testing.T) {
	store := &savedComponents{}
	ctx, cancel := context.WithCancel(context.Background())
	down := func(context.Context) error { return errors.New("refused") }
	checks := []componentCheck{
		{health: build.ComponentHealth{Name: "up"}, check: func(context.Context) error { return nil }},
		{health: build.ComponentHealth{Name: "down"}, check: down},
		{health: build.ComponentHealth{Name: "optional", State: build.ComponentUnavailable}, check: down},
		{health: build.ComponentHealth{Name: "fixed", State: build.ComponentUnavailable}},
	}
	time.AfterFunc(200*time.Millisecond, cancel)
	reportComponents(ctx, store, "pod", checks, time.Hour, io.Discard)
	states := map[string]string{}
	for _, item := range store.items {
		states[item.Name] = item.State
		if item.Reporter != "pod" || item.CheckedAt.IsZero() || item.StaleAfter == 0 {
			t.Errorf("saved %+v", item)
		}
	}
	if states["up"] != build.ComponentOnline || states["down"] != build.ComponentOffline ||
		states["optional"] != build.ComponentUnavailable || states["fixed"] != build.ComponentUnavailable {
		t.Errorf("states = %v", states)
	}
	if store.removed != "pod" {
		t.Error("a stopped worker left its checks behind")
	}
}
