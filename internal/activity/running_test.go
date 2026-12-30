package activity

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

func TestWhatIsRunningIsShared(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		store := &fakeStore{}
		log, other := New(store, &output{}, "web"), New(&fakeStore{}, &output{}, "web")
		if log.process == other.process {
			t.Error("two servers on one host share a name")
		}
		other.Close()
		expect := func(when string, want ...string) {
			t.Helper()
			synctest.Wait()
			store.mu.Lock()
			defer store.mu.Unlock()
			if !slices.Equal(store.running, want) {
				t.Errorf("%s: saved %q, want %q", when, store.running, want)
			}
			store.running = nil
		}
		ctx := NeededBy(context.Background(), "job 7", 7)
		log.Start(ctx, Event{Message: "quick;"})()
		time.Sleep(3*beat + settle)
		expect("what was over at once and an idle server")

		first := log.Start(ctx, Event{Message: "first;"})
		time.Sleep(settle / 2)
		second := log.Start(ctx, Event{Message: "second;"})
		time.Sleep(settle)
		expect("both started", "first;second;")
		time.Sleep(2 * beat)
		expect("still running", "first;second;", "first;second;")
		first()
		first() // nothing more happens
		time.Sleep(settle)
		expect("one finished", "second;")
		log.Close()
		expect("closed", "")
		second()
	})
}

func TestStartDoesNotWaitForTheStore(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &output{}
		log := New(&fakeStore{blocks: make(chan struct{})}, out, "web")
		started := time.Now()
		for range 100 {
			defer log.Start(context.Background(), Event{Message: "Cloning."})()
		}
		if waited := time.Since(started); waited != 0 {
			t.Errorf("Start took %s", waited)
		}
		time.Sleep(settle)
		started = time.Now()
		log.Close()
		if waited := time.Since(started); waited > saveTimeout {
			t.Errorf("Close took %s", waited)
		}
	})
}

func TestAFailureToShareIsReportedOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		out := &output{}
		log := New(&fakeStore{err: errors.New("disk full")}, out, "web")
		log.Start(context.Background(), Event{Message: "Cloning."})
		time.Sleep(5 * beat)
		log.Close()
		if strings.Count(out.String(), "is missing on the Activity page: disk full") != 1 {
			t.Errorf("printed %q", out)
		}
	})
	var none *Log
	none.Start(context.Background(), Event{})()
	New(nil, &output{}, "web").Start(context.Background(), Event{})()
}
