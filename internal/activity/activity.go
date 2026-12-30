// Package activity records what the system does, for the people running it:
// which webhook arrived, who clones what, which worker builds what. Each event
// is printed on the console and saved for the Activity page.
package activity

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
)

// The parts of the system that record events.
const (
	Server      = "server"
	Webhook     = "webhook"
	Poll        = "poll"
	Git         = "git"
	Queue       = "queue"
	Worker      = "worker"
	Maintenance = "maintenance"
)

// Event is one thing that happened.
type Event struct {
	ID        int64     `json:"id"`
	At        time.Time `json:"at"`
	Component string    `json:"component"`
	// Instance is the server process it happened in, by its host name: on
	// Kubernetes, the pod.
	Instance string `json:"instance"`
	// Problem marks what an administrator may have to act on.
	Problem bool `json:"problem,omitempty"`
	// Repository is the URL of the repository it is about, if any.
	Repository string `json:"repository,omitempty"`
	Commit     string `json:"commit,omitempty"`
	// Previous is the commit that Commit took the place of, for an update.
	Previous string `json:"previous,omitempty"`
	Job      int64  `json:"job,omitempty"`
	Run      string `json:"run,omitempty"`
	Message  string `json:"message"`
}

// Query selects events. At most one of After and Before is set; with neither,
// the newest events are returned.
type Query struct {
	After, Before int64
	Limit         int
	Component     string
	Instance      string
	// Repository is a part of the repository's URL.
	Repository string
	Problems   bool
}

// Page is an answer to a Query, oldest event first.
type Page struct {
	Events []Event `json:"events"`
	// More says that the query matches further events: newer ones for After,
	// older ones otherwise.
	More bool `json:"more"`
	// Next is what to ask After for the events that follow.
	Next int64 `json:"next"`
	// Components and Instances are the choices to filter by. They are left out
	// of answers to After and Before.
	Components []string `json:"components,omitempty"`
	Instances  []string `json:"instances,omitempty"`
}

// Store keeps events.
type Store interface {
	SaveActivity(context.Context, []Event) error
	// SaveRunning replaces what a process said it is doing. The time is when
	// it said so; nothing is said when the list is empty.
	SaveRunning(ctx context.Context, process string, at time.Time, running []Event) error
}

const (
	// maxWaiting is how many events may wait to be saved.
	maxWaiting = 4096
	maxBatch   = 256
	// saveTimeout bounds one save, and everything Close still saves.
	saveTimeout = 10 * time.Second
	maxMessage  = 1000
)

// Log records events. Nobody waits for an event to be saved, and one that
// cannot be saved is reported but fails nothing. A nil Log records nothing.
type Log struct {
	store    Store
	out      io.Writer
	instance string

	waiting chan Event
	done    chan struct{}
	// saving ends when Close has waited long enough.
	saving context.Context
	giveUp context.CancelFunc

	// process names this Log among those of all servers; two of them can run
	// on one host.
	process string
	changed chan struct{} // what is running
	closing chan struct{}
	shared  chan struct{}

	mu      sync.Mutex
	running map[int64]Event
	started int64
	closed  bool
	dropped int
	limited map[string]*limit
}

type limit struct {
	since time.Time
	more  int
}

// New returns a Log that prints to out and, unless store is nil, saves there
// until Close.
func New(store Store, out io.Writer, instance string) *Log {
	l := &Log{store: store, out: out, instance: instance, limited: map[string]*limit{}}
	if store != nil {
		l.waiting, l.done = make(chan Event, maxWaiting), make(chan struct{})
		l.saving, l.giveUp = context.WithCancel(context.Background())
		l.process, l.running = rand.Text(), map[int64]Event{}
		l.changed, l.closing, l.shared = make(chan struct{}, 1), make(chan struct{}), make(chan struct{})
		go l.save()
		go l.share()
	}
	return l
}

// Record prints an event and saves it.
func (l *Log) Record(ctx context.Context, event Event) {
	if l == nil {
		return
	}
	event = l.complete(ctx, event)
	about := ""
	if event.Repository != "" {
		about = event.Repository + ": "
	}
	fmt.Fprintf(l.out, "[%s] %s%s\n", event.Component, about, event.Message)
	l.enqueue(event)
}

// Save only saves an event, for one that is printed in another way.
func (l *Log) Save(ctx context.Context, event Event) {
	if l != nil {
		l.enqueue(l.complete(ctx, event))
	}
}

// RecordAtMost records an event unless one with the same key was recorded less
// than the given time ago. The next one that is recorded says how many were
// not. It is for events that a stranger can cause.
func (l *Log) RecordAtMost(ctx context.Context, key string, every time.Duration, event Event) {
	if l == nil {
		return
	}
	now := time.Now()
	l.mu.Lock()
	last := l.limited[key]
	if last != nil && now.Sub(last.since) < every {
		last.more++
		l.mu.Unlock()
		return
	}
	if last != nil && last.more > 0 {
		event.Message += fmt.Sprintf(" %d more since %s.", last.more, last.since.UTC().Format("15:04:05 MST"))
	}
	l.limited[key] = &limit{since: now}
	l.mu.Unlock()
	l.Record(ctx, event)
}

func (l *Log) complete(ctx context.Context, event Event) Event {
	if event.At.IsZero() {
		event.At = time.Now()
	}
	if event.Instance == "" {
		event.Instance = l.instance
	}
	if event.Job == 0 {
		event.Job = causeOf(ctx).job
	}
	// A user name alone stays in an SSH address, which needs it.
	event.Repository = urlPassword.ReplaceAllString(webUser.ReplaceAllString(event.Repository, "$1"), "://")
	event.Message = clean(event.Message)
	return event
}

func (l *Log) enqueue(event Event) {
	if l.store == nil {
		return
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return
	}
	select {
	case l.waiting <- event:
	default:
		l.dropped++
	}
}

func (l *Log) save() {
	defer close(l.done)
	reported := ""
	for event := range l.waiting {
		batch := []Event{event}
		for more := true; more && len(batch) < maxBatch; {
			select {
			case next, open := <-l.waiting:
				if more = open; open {
					batch = append(batch, next)
				}
			default:
				more = false
			}
		}
		err := l.saving.Err()
		if err == nil {
			ctx, cancel := context.WithTimeout(l.saving, saveTimeout)
			err = l.store.SaveActivity(ctx, batch)
			cancel()
		}
		l.mu.Lock()
		dropped := l.dropped
		l.dropped = 0
		l.mu.Unlock()
		if dropped > 0 {
			fmt.Fprintf(l.out, "[activity] Too many events at once: %d are missing on the Activity page.\n", dropped)
		}
		problem := ""
		if err != nil {
			problem = err.Error()
			// Repeating the same error for every event would hide the others.
			if problem != reported {
				fmt.Fprintf(l.out, "[activity] Events are missing on the Activity page: %s\n", clean(problem))
			}
		} else if reported != "" {
			fmt.Fprintln(l.out, "[activity] Events are saved again.")
		}
		reported = problem
	}
}

// Close saves what is waiting and that nothing runs here any more, but does not hold up a shutdown for long when
// the store does not answer. Events recorded afterwards are only printed.
func (l *Log) Close() {
	if l == nil || l.store == nil {
		return
	}
	l.mu.Lock()
	if !l.closed {
		l.closed = true
		close(l.waiting)
		close(l.closing)
	}
	l.mu.Unlock()
	timer := time.AfterFunc(saveTimeout, l.giveUp)
	defer timer.Stop()
	<-l.done
	<-l.shared
	l.giveUp()
}

type causeKey struct{}

type cause struct {
	what string
	job  int64
}

// NeededBy says what the work done with the context is for, such as "a
// webhook". A job is the build queue job it belongs to, or 0.
func NeededBy(ctx context.Context, what string, job int64) context.Context {
	return context.WithValue(ctx, causeKey{}, cause{what, job})
}

// For returns ", needed by ..." for a message, or "" when nothing said so.
func For(ctx context.Context) string {
	if what := causeOf(ctx).what; what != "" {
		return ", needed by " + what
	}
	return ""
}

func causeOf(ctx context.Context) cause {
	found, _ := ctx.Value(causeKey{}).(cause)
	return found
}

var (
	urlCredentials = regexp.MustCompile(`://[^/@\s]+@`)
	webUser        = regexp.MustCompile(`(?i)^(https?://)[^/@\s]*@`)
	urlPassword    = regexp.MustCompile(`://[^/@:\s]*:[^/@\s]*@`)
	authHeader     = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)((basic|bearer|token)\s+)?\S+`)
	hostTokens     = regexp.MustCompile(`\b(gh[a-z]_|github_pat_|glpat-)[A-Za-z0-9_-]+`)
)

// WithoutCredentials removes credentials that error texts may contain: those in
// URLs, authorization headers, and tokens of a known form.
func WithoutCredentials(text string) string {
	text = urlCredentials.ReplaceAllString(text, "://")
	text = authHeader.ReplaceAllString(text, "$1***")
	return hostTokens.ReplaceAllString(text, "***")
}

// clean makes a message safe to show on one line.
func clean(text string) string {
	text = strings.Join(strings.FieldsFunc(WithoutCredentials(text), func(r rune) bool {
		return unicode.IsSpace(r) || unicode.IsControl(r)
	}), " ")
	if runes := []rune(text); len(runes) > maxMessage {
		return string(runes[:maxMessage]) + "…"
	}
	return text
}
