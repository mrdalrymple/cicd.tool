// Package polling checks the registered repositories for changes that no
// webhook reported.
package polling

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"sync"
	"time"

	"app/internal/build"
)

const (
	// DefaultConcurrency is how many repositories are checked at once.
	DefaultConcurrency = 4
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
}

type RepositoryGit interface {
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
type Poller struct {
	ControlRepo ControlRepository
	Store       RepositoryStore
	Git         RepositoryGit
	Queue       Queue
	Interval    time.Duration
	Concurrency int
	QueueLimit  int
	Log         io.Writer
	// Status shows a line about each finished round.
	Status func(string)
	// Register records which repositories the control repo lists, after a sync.
	Register func(context.Context) error
	// OnChecked is told of each repository whose local copy is up to date.
	OnChecked func(ctx context.Context, repositoryURL string) error

	mu     sync.Mutex
	active map[string]bool
	round  round
	// lateReported is when the log last said that checks are behind.
	lateReported time.Time
}

type round struct {
	started         time.Time
	checked, queued int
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
	var group sync.WaitGroup
	defer group.Wait()
	group.Add(1)
	go func() {
		defer group.Done()
		p.followControlRepo(ctx)
	}()

	started := time.Now()
	p.active, p.round = map[string]bool{}, round{started: started}
	slots := make(chan struct{}, concurrency)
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
				p.log("Could not look for repositories to check: %v", err)
			}
			reported = err.Error()
		case url != "":
			reported = ""
			first := checkedAt.Before(started)
			if !first {
				wait = min(wait, time.Until(latest.Add(p.Interval/time.Duration(count))))
			}
			if first || wait <= 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case slots <- struct{}{}:
				}
				// Checks that were missed, because all slots were taken or the
				// machine slept, are not made up for.
				latest, wait = time.Now(), 0
				if !p.begin(ctx, url, checkedAt, first) {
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
func (p *Poller) begin(ctx context.Context, url string, checkedAt time.Time, first bool) bool {
	now := time.Now()
	claimed, err := p.Store.ClaimRepositoryCheck(ctx, url, checkedAt, now)
	if err != nil {
		if ctx.Err() == nil {
			p.log("%v", err)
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
		p.log("Checks are behind: the last check of %s was %s ago, and the interval is %s. If this stays, use a longer --poll-interval.",
			url, age.Round(time.Second), p.Interval)
	}
	if p.active[url] {
		return false // its last check is still going on
	}
	p.active[url] = true
	return true
}

func (p *Poller) finish(ctx context.Context, url string, count int) {
	queued, err := p.check(ctx, url)
	if err != nil && ctx.Err() == nil {
		p.log("Could not check %s: %v", url, err)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.active, url)
	p.round.checked++
	p.round.queued += queued
	if p.round.checked < count || ctx.Err() != nil {
		return
	}
	now := time.Now()
	if p.Status != nil {
		p.Status(fmt.Sprintf("[poll] %s Checked %d repositories in %s; queued %d builds.",
			now.Format("15:04:05"), p.round.checked, now.Sub(p.round.started).Round(time.Second), p.round.queued))
	}
	p.round = round{started: now}
}

func (p *Poller) log(format string, args ...any) {
	if p.Log != nil {
		fmt.Fprintf(p.Log, "[poll] "+format+"\n", args...)
	}
}

// followControlRepo syncs the control repo once per interval. The server has
// synced it when it started.
func (p *Poller) followControlRepo(ctx context.Context) {
	if head, err := p.ControlRepo.Head(ctx); err == nil {
		p.log("Control repo SHA: %s.", head)
	} else if ctx.Err() == nil {
		p.log("Read control repo SHA: %v", err)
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
			p.log("%v", err)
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
		p.log("Control repo updated: %s -> %s.", before, after)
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
		if !seen || branch.Head == "" || previous[branch.Name] == branch.Head {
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
