// Package polling checks the registered repositories for changes that no
// webhook reported.
package polling

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"sync"
	"time"

	"app/internal/activity"
	"app/internal/build"
)

const (
	// DefaultConcurrency is how many repositories are checked at once.
	DefaultConcurrency = 4
	// DefaultCloneConcurrency is how many repositories are cloned at once.
	// Cloning can take a lot of processor, disk and network.
	DefaultCloneConcurrency = 1
	// lookAgain is the longest the poller waits before it looks at the list of
	// repositories again. That is a local read, and finds what another process
	// or the control repo changed.
	lookAgain = 15 * time.Second
)

type ControlRepository interface {
	Head(context.Context) (string, error)
	Sync(context.Context) error
}

type RepositoryStore interface {
	RecordEvent(context.Context, build.Event) error
	PollingHeads(context.Context, string) (map[string]string, bool, error)
	SavePollingHeads(context.Context, string, map[string]string) error
	SaveRepository(context.Context, build.Repository) error
	// NextRepositoryCheck returns the repository last checked the longest ago,
	// when that was (zero for never), and how many repositories there are.
	NextRepositoryCheck(context.Context) (url string, checkedAt time.Time, count int, err error)
	// ClaimRepositoryCheck records that a repository is checked now, unless
	// another server got there first.
	ClaimRepositoryCheck(ctx context.Context, url string, last, now time.Time) (bool, error)
	// PushQueued reports whether a push was queued before.
	PushQueued(ctx context.Context, repositoryURL, ref, commit string) (bool, error)
	// RegisteredURL returns "" for a repository that is not registered.
	RegisteredURL(ctx context.Context, repositoryURL string) (string, error)
}

type RepositoryGit interface {
	// Cloned reports whether there is a local copy of a repository.
	Cloned(repositoryURL string) (bool, error)
	// Update brings the local copy of a repository up to date, cheaply when
	// nothing changed.
	Update(context.Context, string) (build.Repository, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
}

// Poller checks every registered repository once per interval. It spreads the
// checks evenly: whenever the interval divided by the number of repositories has
// passed, it checks the one that was last checked the longest ago. Repositories
// not checked since the poller started, and new ones, do not wait for that.
//
// The first check of a repository clones it. Those checks have a limit of their
// own, so that they neither overload the machine nor hold up the others.
type Poller struct {
	ControlRepo ControlRepository
	Store       RepositoryStore
	Git         RepositoryGit
	Queue       Queue
	Interval    time.Duration
	Concurrency int
	// CloneConcurrency is how many repositories are cloned at once. It does not
	// limit clones that something else asks for, such as a webhook.
	CloneConcurrency int
	QueueLimit       int
	Activity         *activity.Log
	// ControlRepoURL names the control repo in its events.
	ControlRepoURL string
	// Status shows a line about each finished round.
	Status func(string)
	// Register records which repositories the control repo lists, after a sync.
	Register func(context.Context) error
	// OnChecked is told of each repository whose local copy is up to date.
	OnChecked func(ctx context.Context, repositoryURL string) error
	// RefreshOnly keeps repositories up to date without building what changed.
	RefreshOnly bool

	mu     sync.Mutex
	active map[string]bool
	round  round
	// uncloned is how many repositories are being cloned or wait for it.
	uncloned int
	// lateReported is when the log last said that checks are behind.
	lateReported time.Time
}

type round struct {
	started time.Time
	// turns counts the repositories whose turn is over. One to be cloned gives
	// up its turn, so that a round does not last until everything is cloned.
	turns, checked, queued int
}

// Run checks repositories until ctx ends.
func (p *Poller) Run(ctx context.Context) error {
	if p.ControlRepo == nil || p.Store == nil || p.Git == nil || p.Queue == nil || p.Interval <= 0 {
		return fmt.Errorf("poller dependencies are not configured")
	}
	concurrency := p.Concurrency
	if concurrency < 1 {
		concurrency = DefaultConcurrency
	}
	cloneConcurrency := p.CloneConcurrency
	if cloneConcurrency < 1 {
		cloneConcurrency = DefaultCloneConcurrency
	}
	var group sync.WaitGroup
	defer group.Wait()
	group.Add(1)
	go func() {
		defer group.Done()
		p.followControlRepo(ctx)
	}()

	started := time.Now()
	p.active, p.round, p.uncloned = map[string]bool{}, round{started: started}, 0
	slots := make(chan struct{}, concurrency)
	cloneSlots := make(chan struct{}, cloneConcurrency)
	timer := time.NewTimer(0)
	defer timer.Stop()
	var latest time.Time // when the latest check began
	reported := ""
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
		}
		wait := lookAgain
		url, checkedAt, count, err := p.Store.NextRepositoryCheck(ctx)
		switch {
		case ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			// Repeating the same error every few seconds would hide the others.
			if reported != err.Error() {
				p.problem(ctx, "", "Could not look for repositories to check: %v", err)
			}
			reported = err.Error()
		case url != "":
			reported = ""
			first := checkedAt.Before(started)
			if !first {
				wait = min(wait, time.Until(latest.Add(p.Interval/time.Duration(count))))
			}
			if first || wait <= 0 {
				// If this cannot be told, the check reports why.
				if cloned, err := p.Git.Cloned(url); err == nil && !cloned {
					latest, wait = time.Now(), 0
					if p.begin(ctx, url, checkedAt, count, first) {
						p.handOver(ctx, count)
						group.Add(1)
						go func() {
							defer group.Done()
							p.clone(ctx, url, cloneSlots)
						}()
					}
					break
				}
				select {
				case <-ctx.Done():
					return ctx.Err()
				case slots <- struct{}{}:
				}
				// Checks that were missed, because all slots were taken or the
				// machine slept, are not made up for.
				latest, wait = time.Now(), 0
				if !p.begin(ctx, url, checkedAt, count, first) {
					<-slots
					break
				}
				group.Add(1)
				go func() {
					defer group.Done()
					defer func() { <-slots }()
					p.finish(ctx, url, count)
				}()
			}
		}
		timer.Reset(wait)
	}
}

// begin claims the check of a repository, and reports whether to do it.
func (p *Poller) begin(ctx context.Context, url string, checkedAt time.Time, count int, first bool) bool {
	now := time.Now()
	claimed, err := p.Store.ClaimRepositoryCheck(ctx, url, checkedAt, now)
	if err != nil {
		if ctx.Err() == nil {
			p.problem(ctx, url, "%v", err)
			// Do not try again at once.
			select {
			case <-ctx.Done():
			case <-time.After(time.Second):
			}
		}
		return false
	}
	if !claimed {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if age := now.Sub(checkedAt); !first && age > p.Interval*3/2 && now.Sub(p.lateReported) > p.Interval {
		p.lateReported = now
		p.problem(ctx, url, "Checks are behind: the last check was %s ago, and the interval is %s. If this stays, use a longer --poll-interval.",
			age.Round(time.Second), p.Interval)
	}
	if p.active[url] {
		// Its last check is still going on, or it waits to be cloned.
		p.endTurn(ctx, count)
		return false
	}
	p.active[url] = true
	return true
}

// handOver ends the turn of a repository that is to be cloned.
func (p *Poller) handOver(ctx context.Context, count int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.uncloned++
	p.endTurn(ctx, count)
}

// clone does the first check of a repository once a clone slot is free.
func (p *Poller) clone(ctx context.Context, url string, slots chan struct{}) {
	defer func() {
		p.mu.Lock()
		defer p.mu.Unlock()
		delete(p.active, url)
		p.uncloned--
	}()
	select {
	case <-ctx.Done():
		return
	case slots <- struct{}{}:
	}
	defer func() { <-slots }()
	// The wait can be long enough for the control repo to have dropped it.
	registered, err := p.Store.RegisteredURL(ctx, url)
	if err == nil && registered == "" {
		return
	}
	queued := 0
	if err == nil {
		queued, err = p.check(ctx, url)
	}
	if err != nil && ctx.Err() == nil {
		p.problem(ctx, url, "Could not check: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	p.round.checked++
	p.round.queued += queued
}

func (p *Poller) finish(ctx context.Context, url string, count int) {
	queued, err := p.check(ctx, url)
	if err != nil && ctx.Err() == nil {
		p.problem(ctx, url, "Could not check: %v", err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, url)
	p.round.checked++
	p.round.queued += queued
	if ctx.Err() == nil {
		p.endTurn(ctx, count)
	}
}

// endTurn counts a turn, and reports the round when it was the last one. The
// caller holds the lock.
func (p *Poller) endTurn(ctx context.Context, count int) {
	p.round.turns++
	if p.round.turns < count {
		return
	}
	now := time.Now()
	line := fmt.Sprintf("Checked %d repositories in %s; queued %d builds.",
		p.round.checked, now.Sub(p.round.started).Round(time.Second), p.round.queued)
	if p.uncloned > 0 {
		line += fmt.Sprintf(" Still to clone: %d.", p.uncloned)
	}
	if p.Status != nil {
		p.Status("[poll] " + now.Format("15:04:05") + " " + line)
	}
	p.Activity.Save(ctx, activity.Event{Component: activity.Poll, Message: line})
	p.round = round{started: now}
}

func (p *Poller) problem(ctx context.Context, repositoryURL, format string, args ...any) {
	p.Activity.Record(ctx, activity.Event{Component: activity.Poll, Problem: true, Repository: repositoryURL, Message: fmt.Sprintf(format, args...)})
}

func (p *Poller) noteControlRepo(ctx context.Context, previous, commit, format string, args ...any) {
	p.Activity.Record(ctx, activity.Event{Component: activity.Poll, Repository: p.ControlRepoURL, Commit: commit, Previous: previous,
		Message: fmt.Sprintf(format, args...)})
}

// followControlRepo syncs the control repo once per interval. The server has
// synced it when it started.
func (p *Poller) followControlRepo(ctx context.Context) {
	if head, err := p.ControlRepo.Head(ctx); err == nil {
		p.noteControlRepo(ctx, "", head, "Control repo SHA: %s.", head)
	} else if ctx.Err() == nil {
		p.problem(ctx, "", "Read control repo SHA: %v", err)
	}
	ticker := time.NewTicker(p.Interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		if err := p.SyncControlRepo(ctx); err != nil && ctx.Err() == nil {
			p.problem(ctx, "", "%v", err)
		}
	}
}

// SyncControlRepo syncs the control repo, records an update as an event, and
// registers the repositories it lists.
func (p *Poller) SyncControlRepo(ctx context.Context) error {
	before, err := p.ControlRepo.Head(ctx)
	if err != nil {
		return fmt.Errorf("read current control repo SHA: %w", err)
	}
	if err := p.ControlRepo.Sync(ctx); err != nil {
		return fmt.Errorf("sync control repo: %w", err)
	}
	after, err := p.ControlRepo.Head(ctx)
	if err != nil {
		return fmt.Errorf("read refreshed control repo SHA: %w", err)
	}
	if before != after {
		p.noteControlRepo(ctx, before, after, "Control repo updated: %s -> %s.", before, after)
		if err := p.Store.RecordEvent(ctx, build.Event{
			Kind:       "control_repo_updated",
			Message:    fmt.Sprintf("Control repository updated from %s to %s", before, after),
			CurrentSHA: before,
			UpdatedSHA: after,
		}); err != nil {
			return fmt.Errorf("record control repo update event: %w", err)
		}
	}
	if p.Register == nil {
		return nil
	}
	return p.Register(ctx)
}

// check updates the local copy of a repository, queues builds of the branch
// heads that changed, and returns how many.
func (p *Poller) check(ctx context.Context, repositoryURL string) (int, error) {
	ctx = activity.NeededBy(ctx, "a regular check", 0)
	current, err := p.Git.Update(ctx, repositoryURL)
	if err != nil {
		return 0, err
	}
	if err := p.Store.SaveRepository(ctx, current); err != nil {
		return 0, fmt.Errorf("cache checked repository: %w", err)
	}
	queued, err := p.queueChanged(ctx, repositoryURL, current)
	if p.OnChecked != nil {
		err = errors.Join(err, p.OnChecked(ctx, repositoryURL))
	}
	return queued, err
}

func (p *Poller) queueChanged(ctx context.Context, repositoryURL string, current build.Repository) (int, error) {
	previous, seen, err := p.Store.PollingHeads(ctx, repositoryURL)
	if err != nil {
		return 0, fmt.Errorf("read polling snapshot: %w", err)
	}
	heads := make(map[string]string, len(current.Branches))
	for _, branch := range current.Branches {
		heads[branch.Name] = branch.Head
	}
	if seen && maps.Equal(previous, heads) {
		return 0, nil
	}
	queued := 0
	var invalid []error
	for _, branch := range current.Branches {
		// The heads of a new repository are where it starts, not changes.
		if p.RefreshOnly || !seen || branch.Head == "" || previous[branch.Name] == branch.Head {
			continue
		}
		ref := "refs/heads/" + branch.Name
		known, err := p.Store.PushQueued(ctx, repositoryURL, ref, branch.Head)
		if err != nil {
			return queued, err
		}
		if known {
			continue // a webhook reported it
		}
		added, err := p.Queue.EnqueueBuild(ctx, build.TriggerRequest{
			RepositoryURL: repositoryURL,
			Ref:           ref,
			Commit:        branch.Head,
			EventID:       pollEventID(repositoryURL, branch.Name, branch.Head),
			EventType:     "push",
			Trigger:       "poll",
		}, p.QueueLimit)
		if err != nil {
			var validationErr *build.PipelineValidationError
			if errors.As(err, &validationErr) {
				invalid = append(invalid, fmt.Errorf("skip build of branch %q: %w", branch.Name, err))
				continue
			}
			return queued, fmt.Errorf("queue build of branch %q: %w", branch.Name, err)
		}
		if added {
			queued++
		}
	}
	if err := p.Store.SavePollingHeads(ctx, repositoryURL, heads); err != nil {
		return queued, fmt.Errorf("save polling snapshot: %w", err)
	}
	return queued, errors.Join(invalid...)
}

func pollEventID(repositoryURL, branch, commit string) string {
	sum := sha256.Sum256([]byte(repositoryURL + "\x00" + branch + "\x00" + commit))
	return "poll-" + hex.EncodeToString(sum[:])
}
