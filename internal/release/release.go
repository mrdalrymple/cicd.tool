// Package release starts promotions from Git tags. Someone releases a build by
// pushing a tag to its commit, so whoever may push release tags to a repository
// may release it, and the Git host decides who that is.
//
// It compares the tags a repository has with the ones it saw before, instead of
// reacting to pushes, so a tag pushed while no server ran is found later. That
// happens whenever the local copy of a repository was brought up to date: by the
// regular check of all repositories, or for a webhook.
package release

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"sort"
	"strings"
	"sync"
	"time"

	"app/internal/build"
	"app/internal/signing"
	"app/internal/version"
)

// States of a release tag.
const (
	// StatusExisting is a tag that was there before its repository released by
	// tags. It starts nothing until it is pushed again.
	StatusExisting = "existing"
	// StatusWaiting is a tag that is still to be acted on. Detail says what for.
	StatusWaiting   = "waiting"
	StatusPromoting = "promoting"
	StatusReleased  = "released"
	// StatusRefused is a tag that cannot release its commit, and StatusFailed
	// one whose promotion failed. Someone has to do something about either.
	StatusRefused = "refused"
	StatusFailed  = "failed"
	StatusDeleted = "deleted"
)

// Tag is a release tag of a repository, and what became of it.
type Tag struct {
	RepositoryURL string `json:"repository_url"`
	Promotion     string `json:"promotion"`
	Name          string `json:"tag"`
	Commit        string `json:"commit"`
	// Object is the tag object of an annotated tag, or the commit. Making the
	// same annotated tag again gives another one.
	Object string `json:"-"`
	Status string `json:"status"`
	Detail string `json:"detail"`
	// EventID is the queue job that the tag waits for: of the build it asked for,
	// then of the promotion. RunID is the promotion's run.
	EventID   string    `json:"-"`
	RunID     string    `json:"run_id,omitempty"`
	UpdatedAt time.Time `json:"updated_at"`
}

// GitTag is a tag as the repository has it.
type GitTag struct{ Name, Commit, Object string }

type Store interface {
	Repositories(context.Context) ([]build.Repository, error)
	SaveRepository(context.Context, build.Repository) error
	RunsForCommit(ctx context.Context, repositoryID, commit string) ([]build.Run, error)
	HasActiveBuild(ctx context.Context, repositoryURL, commit string) (bool, error)
	// JobOutcome returns the state of the queue job of an event, and its error.
	JobOutcome(ctx context.Context, eventID string) (status, lastError string, found bool, err error)

	// ReleaseTags lists the tags of a repository, or of all for "".
	ReleaseTags(ctx context.Context, repositoryURL string) ([]Tag, error)
	// SaveReleaseTag replaces a tag that is still as it was read, or adds one
	// when was is zero. It reports whether it did.
	SaveReleaseTag(ctx context.Context, was, tag Tag) (bool, error)
	// ReleasePatterns returns the pattern that the tags of each promotion were
	// last looked for with.
	ReleasePatterns(ctx context.Context, repositoryURL string) (map[string]string, error)
	// SetReleasePattern forgets the promotion's tags, and starts again from the
	// given ones. It does nothing when the pattern is set already; "" removes it.
	SetReleasePattern(ctx context.Context, repositoryURL, promotion, pattern string, tags []Tag) error
	// CheckRepositorySoon puts a repository first in line for a check.
	CheckRepositorySoon(ctx context.Context, repositoryURL string) error
}

type Git interface {
	Refresh(context.Context, string) (build.Repository, error)
	Tags(ctx context.Context, repositoryURL string) ([]GitTag, error)
}

type Settings interface {
	ReleaseTags(repositoryURL string) (map[string]signing.TagPattern, error)
}

// Promoter checks promotions; it is the build service.
type Promoter interface {
	// ReleaseVersion returns the version of a commit that may be promoted.
	ReleaseVersion(ctx context.Context, repositoryURL, commit, promotion string) (string, error)
	CheckPromotion(ctx context.Context, runID, promotion string) (build.TriggerRequest, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
}

// Releaser turns release tags into promotions.
type Releaser struct {
	Store      Store
	Git        Git
	Settings   Settings
	Promoter   Promoter
	Queue      Queue
	QueueLimit int
	Log        io.Writer
	Now        func() time.Time

	// observing has a lock for each repository, held from reading its tags until
	// they are recorded. One that hangs must not hold up the others.
	observing sync.Map
	// Only Check uses these. notBefore puts off checks that read from the remote.
	notBefore map[string]time.Time
	// asked is the patterns that a check of their repository was asked for.
	asked map[string]bool
}

const (
	// Interval is how often waiting tags are looked at.
	Interval = 15 * time.Second
	// recheck is how often a build that cannot be promoted yet is tried.
	recheck = time.Minute
)

// Run looks at release tags until ctx ends.
func (r *Releaser) Run(ctx context.Context) error {
	ticker := time.NewTicker(Interval)
	defer ticker.Stop()
	reported := ""
	for {
		// Repeating the same error every few seconds would hide the others.
		problem := ""
		if err := r.Check(ctx); err != nil && ctx.Err() == nil {
			problem = err.Error()
		}
		if problem != "" && problem != reported {
			r.log("Could not check release tags: %s", problem)
		}
		reported = problem
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

// Check acts on the tags that are waiting. It reads only the database, so it is
// cheap however many repositories there are. It must not run twice at once. It
// takes no lock: a tag that changed meanwhile is not saved.
func (r *Releaser) Check(ctx context.Context) error {
	repositories, err := r.Store.Repositories(ctx)
	if err != nil {
		return err
	}
	var problems []error
	byURL := make(map[string]build.Repository, len(repositories))
	for _, repo := range repositories {
		byURL[repo.URL] = repo
		if err := r.followPatterns(ctx, repo.URL); err != nil {
			problems = append(problems, fmt.Errorf("%s: %w", repo.URL, err))
		}
	}
	tags, err := r.Store.ReleaseTags(ctx, "")
	if err != nil {
		return err
	}
	for _, tag := range tags {
		repo, registered := byURL[tag.RepositoryURL]
		if !registered || tag.Status != StatusWaiting && tag.Status != StatusPromoting {
			continue
		}
		if err := r.advance(ctx, repo, tag); err != nil {
			problems = append(problems, fmt.Errorf("%s tag %s: %w", repo.URL, tag.Name, err))
		}
	}
	return errors.Join(problems...)
}

// Checked records the tags of a repository whose local copy was just brought up
// to date. Check acts on them.
func (r *Releaser) Checked(ctx context.Context, repositoryURL string) error {
	defer r.lock(repositoryURL)()
	if err := r.observe(ctx, repositoryURL); err != nil {
		return fmt.Errorf("look at release tags: %w", err)
	}
	return nil
}

// followPatterns forgets the tags of patterns that are no longer set, and asks
// for a check of a repository with a new one: until its tags are up to date,
// nobody knows which of them are old.
func (r *Releaser) followPatterns(ctx context.Context, repositoryURL string) error {
	patterns, known, err := r.patterns(ctx, repositoryURL)
	if err != nil {
		return err
	}
	for promotion, pattern := range patterns {
		key := strings.Join([]string{repositoryURL, promotion, string(pattern)}, "\x00")
		if known[promotion] == string(pattern) || r.asked[key] {
			continue
		}
		if err := r.Store.CheckRepositorySoon(ctx, repositoryURL); err != nil {
			return err
		}
		if r.asked == nil {
			r.asked = map[string]bool{}
		}
		r.asked[key] = true
	}
	return nil
}

// patterns returns the tag patterns of a repository, and those its tags were
// last looked for with. It forgets the tags of patterns that are gone.
func (r *Releaser) patterns(ctx context.Context, repositoryURL string) (map[string]signing.TagPattern, map[string]string, error) {
	patterns, err := r.Settings.ReleaseTags(repositoryURL)
	if err != nil {
		return nil, nil, err
	}
	known, err := r.Store.ReleasePatterns(ctx, repositoryURL)
	if err != nil {
		return nil, nil, err
	}
	for promotion := range known {
		if _, still := patterns[promotion]; !still {
			if err := r.Store.SetReleasePattern(ctx, repositoryURL, promotion, "", nil); err != nil {
				return nil, nil, err
			}
		}
	}
	return patterns, known, nil
}

// Pushed handles the Git host's notice that a tag was pushed or deleted. Check
// acts on what it records.
func (r *Releaser) Pushed(ctx context.Context, repositoryURL, name string, deleted bool) error {
	repositories, err := r.Store.Repositories(ctx)
	if err != nil {
		return err
	}
	var repo build.Repository
	for _, candidate := range repositories {
		if build.NormalizeRepositoryURL(candidate.URL) == build.NormalizeRepositoryURL(repositoryURL) {
			repo = candidate
		}
	}
	if repo.URL == "" {
		return fmt.Errorf("%s: %w", repositoryURL, build.ErrNotRegistered)
	}
	defer r.lock(repo.URL)()
	if deleted {
		// The tag may be back already, which the fetch below would not show.
		if err := r.change(ctx, repo.URL, name, func(tag *Tag) { tag.Status, tag.Detail = StatusDeleted, "" }); err != nil {
			return err
		}
	}
	if err := r.refresh(ctx, repo.URL); err != nil {
		return err
	}
	if err := r.observe(ctx, repo.URL); err != nil || deleted {
		return err
	}
	// This push may have come just after the pattern was set.
	return r.change(ctx, repo.URL, name, func(tag *Tag) {
		if tag.Status == StatusExisting {
			tag.Status = StatusWaiting
		}
	})
}

func (r *Releaser) lock(repositoryURL string) (unlock func()) {
	value, _ := r.observing.LoadOrStore(build.NormalizeRepositoryURL(repositoryURL), &sync.Mutex{})
	mutex := value.(*sync.Mutex)
	mutex.Lock()
	return mutex.Unlock
}

func (r *Releaser) refresh(ctx context.Context, repositoryURL string) error {
	repo, err := r.Git.Refresh(ctx, repositoryURL)
	if err != nil {
		return err
	}
	return r.Store.SaveRepository(ctx, repo)
}

// change edits the records of a tag, one for each promotion it starts.
func (r *Releaser) change(ctx context.Context, repositoryURL, name string, edit func(*Tag)) error {
	tags, err := r.Store.ReleaseTags(ctx, repositoryURL)
	if err != nil {
		return err
	}
	for _, was := range tags {
		if was.Name != name {
			continue
		}
		tag := was
		edit(&tag)
		if err := r.save(ctx, was, tag); err != nil {
			return err
		}
	}
	return nil
}

// observe records how the tags in the local copy of a repository, which must be
// up to date, differ from the ones seen before.
func (r *Releaser) observe(ctx context.Context, repositoryURL string) error {
	patterns, known, err := r.patterns(ctx, repositoryURL)
	if err != nil || len(patterns) == 0 {
		return err
	}
	present, err := r.Git.Tags(ctx, repositoryURL)
	if err != nil {
		return err
	}
	for promotion, pattern := range patterns {
		if known[promotion] == string(pattern) {
			continue
		}
		// Tags that are there already must not all be released at once.
		var existing []Tag
		for _, tag := range present {
			if _, matches := pattern.Match(tag.Name); matches {
				existing = append(existing, r.found(repositoryURL, promotion, tag, StatusExisting))
			}
		}
		if err := r.Store.SetReleasePattern(ctx, repositoryURL, promotion, string(pattern), existing); err != nil {
			return err
		}
	}
	recorded, err := r.Store.ReleaseTags(ctx, repositoryURL)
	if err != nil {
		return err
	}
	seen := map[string]Tag{}
	for _, tag := range recorded {
		seen[tag.Promotion+"\x00"+tag.Name] = tag
	}
	for promotion, pattern := range patterns {
		for _, tag := range present {
			if _, matches := pattern.Match(tag.Name); !matches {
				continue
			}
			key := promotion + "\x00" + tag.Name
			was := seen[key]
			delete(seen, key)
			if was.Object == tag.Object && was.Commit == tag.Commit && was.Status != StatusDeleted {
				continue
			}
			if err := r.save(ctx, was, r.found(repositoryURL, promotion, tag, StatusWaiting)); err != nil {
				return err
			}
		}
	}
	for _, was := range seen {
		if was.Status != StatusDeleted {
			tag := was
			tag.Status, tag.Detail = StatusDeleted, ""
			if err := r.save(ctx, was, tag); err != nil {
				return err
			}
		}
	}
	return nil
}

func (r *Releaser) found(repositoryURL, promotion string, tag GitTag, status string) Tag {
	return Tag{RepositoryURL: repositoryURL, Promotion: promotion, Name: tag.Name,
		Commit: tag.Commit, Object: tag.Object, Status: status, UpdatedAt: r.now()}
}

// advance takes a tag one step further: to its build, then to the promotion of
// that build, then to the promotion's result.
func (r *Releaser) advance(ctx context.Context, repo build.Repository, was Tag) error {
	tag := was
	to := func(status, detail string) error {
		tag.Status, tag.Detail = status, detail
		return r.save(ctx, was, tag)
	}
	runs, err := r.Store.RunsForCommit(ctx, repo.ID, tag.Commit)
	if err != nil {
		return err
	}
	// Runs come newest first. The store orders them, but nothing else relies on it.
	sort.SliceStable(runs, func(i, j int) bool { return runs[i].StartedAt.After(runs[j].StartedAt) })
	if tag.Status == StatusPromoting {
		status, detail, runID, err := r.follow(ctx, tag, runs)
		if err != nil {
			return err
		}
		tag.RunID = runID
		return to(status, detail)
	}

	patterns, err := r.Settings.ReleaseTags(repo.URL)
	if err != nil {
		return err
	}
	pattern := patterns[tag.Promotion]
	named, _ := pattern.Match(tag.Name)
	actual, err := r.Promoter.ReleaseVersion(ctx, repo.URL, tag.Commit, tag.Promotion)
	switch {
	case errors.Is(err, version.ErrNone):
		return to(StatusRefused, "The commit has no version file, so a tag cannot name its version.")
	case errors.Is(err, build.ErrPromotionRefused):
		return to(StatusRefused, err.Error())
	case err != nil:
		return to(StatusWaiting, err.Error())
	case named != actual:
		return to(StatusRefused, fmt.Sprintf("The tag names version %s, but its commit is version %s. The tag for this commit is %s.",
			named, actual, pattern.Tag(actual)))
	}

	active, err := r.Store.HasActiveBuild(ctx, repo.URL, tag.Commit)
	if err != nil {
		return err
	}
	if active {
		return to(StatusWaiting, waitingForBuild)
	}
	var latest, built build.Run
	for _, run := range runs {
		if run.Promotion != "" {
			continue
		}
		if latest.ID == "" {
			latest = run
		}
		if run.Status == "succeeded" {
			built = run
			break
		}
	}
	request := build.TriggerRequest{RepositoryURL: repo.URL, Commit: tag.Commit}
	switch {
	case built.ID != "":
		key := strings.Join([]string{tag.RepositoryURL, tag.Promotion, tag.Name, tag.Object, built.ID}, "\x00")
		if r.now().Before(r.notBefore[key]) {
			return nil
		}
		if request, err = r.Promoter.CheckPromotion(ctx, built.ID, tag.Promotion); err != nil {
			var unreleased *build.UnreleasedDependenciesError
			if errors.Is(err, build.ErrPromotionRefused) && !errors.As(err, &unreleased) {
				return to(StatusRefused, err.Error())
			}
			// Once the dependencies are released, or what was out of reach is
			// back, the release goes on.
			if r.notBefore == nil {
				r.notBefore = map[string]time.Time{}
			}
			r.notBefore[key] = r.now().Add(recheck)
			return to(StatusWaiting, err.Error())
		}
		delete(r.notBefore, key)
	case latest.Status == "failed":
		return to(StatusWaiting, fmt.Sprintf("The build of the commit failed (run %s). The release goes on once a build succeeds.", latest.ID))
	}
	if built.ID != "" {
		return r.queue(ctx, was, StatusPromoting, "", request)
	}
	if tag.EventID != "" {
		// The tag asked for a build already, which ended without a run. Asking
		// again would undo a cancellation, or repeat the error for ever.
		status, lastError, found, err := r.Store.JobOutcome(ctx, tag.EventID)
		if err != nil {
			return err
		}
		if found && status == "cancelled" {
			return to(StatusFailed, "The build of the commit was cancelled or dismissed.")
		}
		if found && status == "failed" {
			return to(StatusFailed, "The build of the commit could not start: "+lastError)
		}
	}
	return r.queue(ctx, was, StatusWaiting, waitingForBuild, request)
}

const waitingForBuild = "Waiting for the build of the commit that is queued, running or blocked."

// queue asks for the build or the promotion of a tag. The tag is changed first,
// so that only one server does so.
func (r *Releaser) queue(ctx context.Context, was Tag, status, detail string, request build.TriggerRequest) error {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return fmt.Errorf("generate a release ID: %w", err)
	}
	request.EventID = "tag-" + hex.EncodeToString(id)
	request.Ref, request.EventType, request.Trigger = "refs/tags/"+was.Name, "push", "tag"
	tag := was
	tag.Status, tag.Detail, tag.EventID, tag.RunID, tag.UpdatedAt = status, detail, request.EventID, "", r.now()
	saved, err := r.Store.SaveReleaseTag(ctx, was, tag)
	if err != nil || !saved {
		return err
	}
	added, err := r.Queue.EnqueueBuild(ctx, request, r.QueueLimit)
	if added {
		r.report(was, tag)
		return nil
	}
	back := was
	back.Detail = waitingForBuild
	if err != nil {
		back.Detail = err.Error()
	}
	var invalid *build.PipelineValidationError
	if errors.As(err, &invalid) {
		back.Status = StatusRefused
	}
	return r.save(ctx, tag, back)
}

// follow records how a queued promotion went.
func (r *Releaser) follow(ctx context.Context, tag Tag, runs []build.Run) (status, detail, runID string, err error) {
	job, lastError, found, err := r.Store.JobOutcome(ctx, tag.EventID)
	if err != nil {
		return "", "", "", err
	}
	if !found {
		// The server stopped before it queued the promotion.
		return StatusWaiting, "", "", nil
	}
	for _, run := range runs {
		if run.Tag == tag.Name && run.Promotion == tag.Promotion {
			runID = run.ID
			break
		}
	}
	switch job {
	case "succeeded":
		return StatusReleased, "", runID, nil
	case "failed", "cancelled":
		return StatusFailed, lastError, runID, nil
	case "blocked":
		return StatusPromoting, lastError, runID, nil
	}
	return StatusPromoting, "", runID, nil
}

// save records a changed tag. When something else changed it first, that wins
// and the next check goes on from there.
func (r *Releaser) save(ctx context.Context, was, tag Tag) error {
	if was.Status == tag.Status && was.Detail == tag.Detail && was.Object == tag.Object && was.Commit == tag.Commit &&
		was.RunID == tag.RunID && was.EventID == tag.EventID {
		return nil
	}
	tag.UpdatedAt = r.now()
	saved, err := r.Store.SaveReleaseTag(ctx, was, tag)
	if saved {
		r.report(was, tag)
	}
	return err
}

func (r *Releaser) report(was, tag Tag) {
	detail := ""
	if tag.Detail != "" {
		detail = ": " + tag.Detail
	}
	r.log("%s tag %s (%s) at %.12s: %s%s", tag.RepositoryURL, tag.Name, tag.Promotion, tag.Commit, tag.Status, detail)
}

func (r *Releaser) log(format string, args ...any) {
	if r.Log != nil {
		fmt.Fprintf(r.Log, "[release] "+format+"\n", args...)
	}
}

func (r *Releaser) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now().UTC()
}
