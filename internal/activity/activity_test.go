package activity

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

type fakeStore struct {
	mu     sync.Mutex
	saved  []Event
	err    error
	blocks chan struct{}
	// running has what was running at each save.
	running []string
	process string
}

func (s *fakeStore) SaveActivity(ctx context.Context, events []Event) error {
	if s.blocks != nil {
		select {
		case <-s.blocks:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	s.saved = append(s.saved, events...)
	return nil
}

func (s *fakeStore) SaveRunning(ctx context.Context, process string, _ time.Time, running []Event) error {
	if s.blocks != nil {
		select {
		case <-s.blocks:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.err != nil {
		return s.err
	}
	line := ""
	for _, event := range running {
		line += event.Message
	}
	s.running, s.process = append(s.running, line), process
	return nil
}

type output struct {
	mu   sync.Mutex
	text bytes.Buffer
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

func TestRecordPrintsAndSaves(t *testing.T) {
	store, out := &fakeStore{}, &output{}
	log := New(store, out, "web-1")
	ctx := NeededBy(context.Background(), "job 7", 7)
	log.Record(ctx, Event{Component: Git, Repository: "https://example.com/acme/tool", Message: "Cloning" + For(ctx) + "."})
	log.Save(ctx, Event{Component: Poll, Message: "A round."})
	log.Close()
	log.Record(ctx, Event{Component: Server, Message: "Too late to save."})
	log.Close()
	if want := "[git] https://example.com/acme/tool: Cloning, needed by job 7.\n[server] Too late to save.\n"; out.String() != want {
		t.Errorf("printed %q, want %q", out, want)
	}
	if len(store.saved) != 2 || store.saved[0].Job != 7 || store.saved[0].Instance != "web-1" || store.saved[0].At.IsZero() {
		t.Errorf("saved %+v", store.saved)
	}
	var none *Log
	none.Record(ctx, Event{})
	none.Save(ctx, Event{})
	none.RecordAtMost(ctx, "", 0, Event{})
	none.Close()
}

func TestNobodyWaitsForTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, out := &fakeStore{blocks: make(chan struct{})}, &output{}
		log := New(store, out, "web-1")
		started := time.Now()
		for range maxWaiting + 100 {
			log.Save(context.Background(), Event{Component: Poll, Message: "busy"})
			synctest.Wait()
		}
		if waited := time.Since(started); waited != 0 {
			t.Errorf("recording took %s", waited)
		}
		close(store.blocks)
		log.Close()
		if missing := maxWaiting + 100 - len(store.saved); missing != 99 || !strings.Contains(out.String(), "99 are missing") {
			t.Errorf("%d events are missing, and the console says %q", missing, out)
		}
	})
}

func TestCloseDoesNotWaitForLong(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, out := &fakeStore{blocks: make(chan struct{})}, &output{}
		log := New(store, out, "web-1")
		for range 10 * maxBatch {
			log.Save(context.Background(), Event{Component: Poll, Message: "busy"})
		}
		started := time.Now()
		log.Close()
		if waited := time.Since(started); waited > saveTimeout {
			t.Errorf("Close took %s", waited)
		}
		if !strings.Contains(out.String(), "Events are missing") {
			t.Errorf("printed %q", out)
		}
	})
}

func TestAFailingStoreIsReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store, out := &fakeStore{err: errors.New("disk full")}, &output{}
		log := New(store, out, "web-1")
		save := func() {
			log.Save(context.Background(), Event{Component: Poll, Message: "x"})
			synctest.Wait()
		}
		save()
		save()
		store.mu.Lock()
		store.err = nil
		store.mu.Unlock()
		save()
		log.Close()
		if strings.Count(out.String(), "disk full") != 1 || !strings.Contains(out.String(), "saved again") || len(store.saved) != 1 {
			t.Errorf("saved %d, printed %q", len(store.saved), out)
		}
	})
}

func TestEventsAStrangerCanCauseAreCounted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &output{}
		log := New(nil, out, "web-1")
		for range 500 {
			log.RecordAtMost(context.Background(), "signature", time.Minute, Event{Component: Webhook, Message: "Bad signature."})
		}
		if out.String() != "[webhook] Bad signature.\n" {
			t.Errorf("printed %q", out)
		}
		time.Sleep(time.Minute)
		log.RecordAtMost(context.Background(), "signature", time.Minute, Event{Component: Webhook, Message: "Bad signature."})
		if !strings.Contains(out.String(), "Bad signature. 499 more since ") {
			t.Errorf("printed %q", out)
		}
	})
}

func TestMessagesHoldNoCredentialsAndFitOnALine(t *testing.T) {
	out := &output{}
	New(nil, out, "web-1").Record(context.Background(), Event{Component: Git, Repository: "https://me:hunter2@example.com/a", Message: "failed:\r\n fatal: " +
		"https://me:hunter2@example.com/a\n> Authorization: Basic aHVudGVyMg==\x1b[31m ghp_hunter2hunter2 " + strings.Repeat("long ", 1000)})
	got := out.String()
	if strings.Contains(got, "hunter2") || strings.Contains(got, "aHVudGVyMg") || strings.Contains(got, "\x1b") || strings.Count(got, "\n") != 1 || len(got) > 1200 {
		t.Errorf("printed %q", got)
	}
	if !strings.Contains(got, "failed: fatal: https://example.com/a > Authorization: ***") {
		t.Errorf("printed %q", got)
	}
}
