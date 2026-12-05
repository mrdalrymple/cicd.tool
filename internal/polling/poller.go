package polling

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sync"

	"cicd/internal/build"
	"cicd/internal/controlrepo"
)

const DefaultConcurrency = 4

type ControlRepository interface {
	Head(context.Context) (string, error)
	Sync(context.Context) error
	Repositories(context.Context) ([]controlrepo.Registration, error)
}

type RepositoryStore interface {
	RecordEvent(context.Context, build.Event) error
	PollingHeads(context.Context, string) (map[string]string, bool, error)
	SavePollingHeads(context.Context, string, map[string]string) error
	SaveRepository(context.Context, build.Repository) error
	PruneRepositories(context.Context, []string) error
}

type RepositoryGit interface {
	Refresh(context.Context, string) (build.Repository, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
}

type Poller struct {
	ControlRepo ControlRepository
	Store       RepositoryStore
	Git         RepositoryGit
	Queue       Queue
	Concurrency int
	QueueLimit  int
	Log         io.Writer

	controlRepoMu      sync.Mutex
	startupSHAReported bool
	duplicateWarningMu sync.Mutex
	warnedDuplicates   map[string]struct{}
}

type Stats struct {
	Repositories int
	BuildsQueued int
}

func (p *Poller) Poll(ctx context.Context) (Stats, error) {
	if p.ControlRepo == nil || p.Store == nil || p.Git == nil || p.Queue == nil {
		return Stats{}, fmt.Errorf("poller dependencies are not configured")
	}
	currentSHA, updatedSHA, err := p.syncControlRepo(ctx)
	if err != nil {
		return Stats{}, err
	}
	if currentSHA != updatedSHA {
		if err := p.Store.RecordEvent(ctx, build.Event{
			Kind:       "control_repo_updated",
			Message:    fmt.Sprintf("Control repository updated from %s to %s", currentSHA, updatedSHA),
			CurrentSHA: currentSHA,
			UpdatedSHA: updatedSHA,
		}); err != nil {
			return Stats{}, fmt.Errorf("record control repo update event: %w", err)
		}
	}
	registrations, err := p.ControlRepo.Repositories(ctx)
	if err != nil {
		return Stats{}, fmt.Errorf("read configured repositories: %w", err)
	}
	registrations, duplicates := controlrepo.UniqueRegistrations(registrations)
	p.warnDuplicateRegistrations(duplicates)
	repositoryURLs := make([]string, len(registrations))
	for index, registration := range registrations {
		repositoryURLs[index] = registration.URL
	}
	if err := p.Store.PruneRepositories(ctx, repositoryURLs); err != nil {
		return Stats{}, fmt.Errorf("prune repositories removed from control repo: %w", err)
	}
	workers := p.Concurrency
	if workers < 1 {
		workers = DefaultConcurrency
	}
	if workers > len(registrations) {
		workers = len(registrations)
	}
	if workers == 0 {
		return Stats{}, nil
	}

	jobs := make(chan controlrepo.Registration)
	results := make(chan repositoryResult, len(registrations))
	var group sync.WaitGroup
	for range workers {
		group.Add(1)
		go func() {
			defer group.Done()
			for registration := range jobs {
				result := p.pollRepository(ctx, registration.URL)
				results <- result
			}
		}()
	}

	sent := 0
	for _, registration := range registrations {
		select {
		case jobs <- registration:
			sent++
		case <-ctx.Done():
			close(jobs)
			group.Wait()
			return Stats{}, ctx.Err()
		}
	}
	close(jobs)
	group.Wait()
	close(results)

	stats := Stats{}
	var pollErrors []error
	for result := range results {
		stats.Repositories++
		stats.BuildsQueued += result.buildsQueued
		if result.err != nil {
			pollErrors = append(pollErrors, result.err)
		}
	}
	if stats.Repositories != sent {
		return stats, fmt.Errorf("poll results incomplete: checked %d of %d repositories", stats.Repositories, sent)
	}
	return stats, errors.Join(pollErrors...)
}

func (p *Poller) warnDuplicateRegistrations(duplicates []controlrepo.DuplicateRegistration) {
	if p.Log == nil {
		return
	}
	warning := controlrepo.DuplicateRegistrationWarning(duplicates)
	if warning == "" {
		return
	}
	p.duplicateWarningMu.Lock()
	defer p.duplicateWarningMu.Unlock()
	if p.warnedDuplicates == nil {
		p.warnedDuplicates = make(map[string]struct{})
	}
	if _, warned := p.warnedDuplicates[warning]; warned {
		return
	}
	p.warnedDuplicates[warning] = struct{}{}
	fmt.Fprintln(p.Log, "[poll] "+warning)
}

func (p *Poller) syncControlRepo(ctx context.Context) (string, string, error) {
	p.controlRepoMu.Lock()
	defer p.controlRepoMu.Unlock()

	currentSHA, err := p.ControlRepo.Head(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read current control repo SHA: %w", err)
	}
	if p.Log != nil && !p.startupSHAReported {
		fmt.Fprintf(p.Log, "[poll] Control repo SHA: %s.\n", currentSHA)
		p.startupSHAReported = true
	}
	if err := p.ControlRepo.Sync(ctx); err != nil {
		return "", "", fmt.Errorf("sync control repo: %w", err)
	}
	updatedSHA, err := p.ControlRepo.Head(ctx)
	if err != nil {
		return "", "", fmt.Errorf("read refreshed control repo SHA: %w", err)
	}
	if p.Log != nil && currentSHA != updatedSHA {
		fmt.Fprintf(p.Log, "[poll] Control repo updated: %s -> %s.\n", currentSHA, updatedSHA)
	}
	return currentSHA, updatedSHA, nil
}

type repositoryResult struct {
	buildsQueued int
	err          error
}

func (p *Poller) pollRepository(ctx context.Context, repositoryURL string) repositoryResult {
	previousHeads, hasSnapshot, err := p.Store.PollingHeads(ctx, repositoryURL)
	if err != nil {
		return repositoryResult{err: fmt.Errorf("read polling snapshot for %q: %w", repositoryURL, err)}
	}
	current, err := p.Git.Refresh(ctx, repositoryURL)
	if err != nil {
		return repositoryResult{err: fmt.Errorf("refresh repository %q: %w", repositoryURL, err)}
	}
	if err := p.Store.SaveRepository(ctx, current); err != nil {
		return repositoryResult{err: fmt.Errorf("cache refreshed repository %q: %w", repositoryURL, err)}
	}
	currentHeads := make(map[string]string, len(current.Branches))
	for _, branch := range current.Branches {
		currentHeads[branch.Name] = branch.Head
	}
	if !hasSnapshot {
		if err := p.Store.SavePollingHeads(ctx, repositoryURL, currentHeads); err != nil {
			return repositoryResult{err: fmt.Errorf("save initial repository snapshot %q: %w", repositoryURL, err)}
		}
		return repositoryResult{}
	}

	queued := 0
	var validationErrors []error
	for _, branch := range current.Branches {
		if branch.Head == "" || previousHeads[branch.Name] == branch.Head {
			continue
		}
		eventID := pollEventID(repositoryURL, branch.Name, branch.Head)
		added, err := p.Queue.EnqueueBuild(ctx, build.TriggerRequest{
			RepositoryURL: repositoryURL,
			Ref:           "refs/heads/" + branch.Name,
			Commit:        branch.Head,
			EventID:       eventID,
			EventType:     "push",
			Trigger:       "poll",
		}, p.QueueLimit)
		if err != nil {
			var validationErr *build.PipelineValidationError
			if errors.As(err, &validationErr) {
				validationErrors = append(validationErrors,
					fmt.Errorf("skip poll build for %q branch %q: %w", repositoryURL, branch.Name, err))
				continue
			}
			return repositoryResult{buildsQueued: queued, err: fmt.Errorf("queue poll build for %q %s: %w", repositoryURL, branch.Name, err)}
		}
		if added {
			queued++
		}
	}
	if err := p.Store.SavePollingHeads(ctx, repositoryURL, currentHeads); err != nil {
		return repositoryResult{buildsQueued: queued, err: fmt.Errorf("save refreshed polling snapshot %q: %w", repositoryURL, err)}
	}
	return repositoryResult{buildsQueued: queued, err: errors.Join(validationErrors...)}
}

func pollEventID(repositoryURL, branch, commit string) string {
	sum := sha256.Sum256([]byte(repositoryURL + "\x00" + branch + "\x00" + commit))
	return "poll-" + hex.EncodeToString(sum[:])
}
