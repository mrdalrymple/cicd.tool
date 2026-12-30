package activity

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"time"
)

const (
	// settle is how long a change waits to be saved, so that what is over
	// quickly is not saved at all and many changes become one.
	settle = time.Second
	// beat is how often a process that is doing something says so again.
	beat = 10 * time.Second
	// RunningFor is how long that counts. What a process did when it was
	// killed is gone after this time.
	RunningFor = 3 * beat
)

// Now is what the system is doing at a time.
type Now struct {
	At time.Time `json:"at"`
	// Queued is how many builds wait for a worker.
	Queued int `json:"queued"`
	// Running has what goes on, the oldest first. At is when it started.
	Running []Event `json:"running"`
}

// Start tells that something goes on until the returned function is called. It
// is not an event: record those as well where they matter. Like Record, it
// does not wait for the store.
func (l *Log) Start(ctx context.Context, event Event) (finished func()) {
	if l == nil || l.store == nil {
		return func() {}
	}
	event = l.complete(ctx, event)
	l.mu.Lock()
	l.started++
	id := l.started
	l.running[id] = event
	l.mu.Unlock()
	l.tellChanged()
	return func() {
		l.mu.Lock()
		delete(l.running, id)
		l.mu.Unlock()
		l.tellChanged()
	}
}

func (l *Log) tellChanged() {
	select {
	case l.changed <- struct{}{}:
	default: // it is told already
	}
}

// share saves what this process is doing, for the pages of every server.
func (l *Log) share() {
	defer close(l.shared)
	ticker := time.NewTicker(beat)
	defer ticker.Stop()
	saved := false // the store may have something of this process
	reported := ""
	for open := true; open; {
		select {
		case <-l.closing:
			open = false
		case <-ticker.C:
		case <-l.changed:
			select {
			case <-l.closing:
				open = false
			case <-time.After(settle):
			}
		}
		select {
		case <-l.changed: // what follows includes it
		default:
		}
		var running []Event
		if open {
			running = l.runningNow()
		}
		if len(running) == 0 && !saved {
			continue
		}
		ctx, cancel := context.WithTimeout(l.saving, saveTimeout)
		err := l.store.SaveRunning(ctx, l.process, time.Now(), running)
		cancel()
		problem := ""
		if err != nil {
			saved, problem = true, clean(err.Error())
			if problem != reported {
				fmt.Fprintf(l.out, "[activity] What this server is doing is missing on the Activity page: %s\n", problem)
			}
		} else {
			saved = len(running) > 0
		}
		reported = problem
	}
}

func (l *Log) runningNow() []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	running := make([]Event, 0, len(l.running))
	for _, event := range l.running {
		running = append(running, event)
	}
	SortByAge(running)
	return running
}

// SortByAge puts the oldest event first.
func SortByAge(events []Event) {
	slices.SortFunc(events, func(a, b Event) int {
		return cmp.Or(a.At.Compare(b.At), cmp.Compare(a.Repository, b.Repository), cmp.Compare(a.Message, b.Message))
	})
}
