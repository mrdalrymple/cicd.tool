package release_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/localdata"
	"app/internal/release"
	"app/internal/signing"
	"app/internal/version"
)

const (
	repoURL = "https://github.com/acme/tool"
	pushURL = "https://github.com/acme/tool.git"
)

// fixture releases a repository whose commits have the version "1.<commit>".
type fixture struct {
	*testing.T
	*release.Releaser
	store    *localdata.Store
	tags     map[string]release.GitTag
	patterns map[string]signing.TagPattern
	// versionErr and promoteErr are what checking a commit or a build says.
	versionErr, promoteErr error
	clock                  time.Time
	runs                   int
	refreshed              int
}

func newFixture(t *testing.T) *fixture {
	store, err := localdata.OpenStore(context.Background(), filepath.Join(t.TempDir(), localdata.DatabaseFile))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	f := &fixture{T: t, store: store, tags: map[string]release.GitTag{}, clock: time.Unix(1000, 0).UTC(),
		patterns: map[string]signing.TagPattern{"production": "v{version}"}}
	if err := store.SaveRepository(context.Background(), build.Repository{ID: "r", URL: repoURL, FullName: "acme/tool"}); err != nil {
		t.Fatal(err)
	}
	f.restart()
	return f
}

// restart is a new server on the same database.
func (f *fixture) restart() {
	f.Releaser = &release.Releaser{Store: f.store, Git: f, Settings: f, Promoter: f, Queue: f.store, QueueLimit: 10,
		Now: func() time.Time { return f.clock }}
}

func (f *fixture) Refresh(context.Context, string) (build.Repository, error) {
	f.refreshed++
	return build.Repository{ID: "r", URL: repoURL, FullName: "acme/tool"}, nil
}

func (f *fixture) Tags(context.Context, string) ([]release.GitTag, error) {
	var tags []release.GitTag
	for _, tag := range f.tags {
		tags = append(tags, tag)
	}
	return tags, nil
}

func (f *fixture) ReleaseTags(string) (map[string]signing.TagPattern, error) { return f.patterns, nil }

func (f *fixture) ReleaseVersion(_ context.Context, _, commit, _ string) (string, error) {
	return "1." + commit, f.versionErr
}

func (f *fixture) CheckPromotion(_ context.Context, runID, promotion string) (build.TriggerRequest, error) {
	runs, err := f.store.Runs(context.Background(), runID)
	if err != nil {
		f.Fatal(err)
	}
	return build.TriggerRequest{RepositoryURL: repoURL, Commit: runs[0].Commit, Promotion: promotion, PromotedRun: runID}, f.promoteErr
}

// push points a tag at a commit; object tells annotated tags apart.
func (f *fixture) push(name, commit, object string) {
	f.tags[name] = release.GitTag{Name: name, Commit: commit, Object: object}
}

// check is a regular check of the repository, and then of what waits.
func (f *fixture) check() {
	f.Helper()
	if err := errors.Join(f.Checked(context.Background(), repoURL), f.Check(context.Background())); err != nil {
		f.Fatal(err)
	}
}

// expect looks at the tags once more and compares the state of one.
func (f *fixture) expect(name, status, detail string) release.Tag {
	f.Helper()
	f.check()
	tags, err := f.store.ReleaseTags(context.Background(), repoURL)
	if err != nil {
		f.Fatal(err)
	}
	for _, tag := range tags {
		if tag.Name == name {
			if tag.Status != status || !strings.Contains(tag.Detail, detail) {
				f.Fatalf("tag %s is %s (%s), want %s (%s)", name, tag.Status, tag.Detail, status, detail)
			}
			return tag
		}
	}
	if status != "" {
		f.Fatalf("tag %s is not known, want %s", name, status)
	}
	return release.Tag{}
}

// work does the next queued job, and returns its request.
func (f *fixture) work(jobErr error) build.TriggerRequest {
	f.Helper()
	ctx := context.Background()
	job, claimed, err := f.store.ClaimBuildJob(ctx, "worker", time.Minute)
	if err != nil || !claimed {
		f.Fatalf("nothing is queued (%v)", err)
	}
	f.runs++
	f.clock = f.clock.Add(time.Second)
	run := build.Run{ID: fmt.Sprintf("run-%d", f.runs), Repository: "r", Commit: job.Request.Commit, Status: "succeeded",
		StartedAt: f.clock, FinishedAt: f.clock, Promotion: job.Request.Promotion, PromotedRun: job.Request.PromotedRun}
	if run.Promotion != "" {
		run.Tag = strings.TrimPrefix(job.Request.Ref, "refs/tags/")
	}
	if jobErr != nil {
		run.Status = "failed"
	}
	if err := errors.Join(f.store.SaveRun(ctx, run), f.store.CompleteBuildJob(ctx, job, jobErr)); err != nil {
		f.Fatal(err)
	}
	return job.Request
}

func (f *fixture) idle() {
	f.Helper()
	if stats, err := f.store.BuildQueueStats(context.Background()); err != nil || stats.Queued != 0 {
		f.Fatalf("queue = %+v, %v; want nothing queued", stats, err)
	}
}

func TestATagBuildsThenReleasesItsCommit(t *testing.T) {
	f := newFixture(t)
	f.push("v1.0", "0", "0")
	f.push("nightly", "0", "0")
	f.expect("v1.0", release.StatusExisting, "")
	f.expect("nightly", "", "")
	f.idle()

	// Pushed while no server ran: the next one finds it.
	f.push("v1.7", "7", "object")
	f.restart()
	f.expect("v1.7", release.StatusWaiting, "Waiting for the build")
	if got := f.work(nil); got.Commit != "7" || got.Promotion != "" || got.Trigger != "tag" {
		t.Fatalf("built %+v", got)
	}
	f.expect("v1.7", release.StatusPromoting, "")
	f.restart()
	f.expect("v1.7", release.StatusPromoting, "")
	if got := f.work(nil); got.Promotion != "production" || got.PromotedRun != "run-1" || got.Ref != "refs/tags/v1.7" {
		t.Fatalf("promoted %+v", got)
	}
	if tag := f.expect("v1.7", release.StatusReleased, ""); tag.RunID != "run-2" {
		t.Errorf("released by %q", tag.RunID)
	}
	f.expect("v1.7", release.StatusReleased, "")
	f.idle()
}

func TestTagsThatCannotReleaseSayWhy(t *testing.T) {
	refused := fmt.Errorf("%w: not eligible", build.ErrPromotionRefused)
	for name, test := range map[string]struct {
		tag    string
		err    error
		status string
		detail string
	}{
		"another version": {"v1.8", nil, release.StatusRefused, "The tag for this commit is v1.7."},
		"no build number": {"v1", nil, release.StatusRefused, "The tag for this commit is v1.7."},
		"ineligible":      {"v1.7", refused, release.StatusRefused, "not eligible"},
		"unversioned":     {"v1.7", version.ErrNone, release.StatusRefused, "no version file"},
		"out of reach":    {"v1.7", errors.New("network"), release.StatusWaiting, "network"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.check()
			f.versionErr = test.err
			f.push(test.tag, "7", "7")
			f.expect(test.tag, test.status, test.detail)
			f.idle() // not even the build
			f.versionErr = nil
			if test.status == release.StatusRefused {
				f.expect(test.tag, release.StatusRefused, "")
				if found, err := f.store.RetryReleaseTag(context.Background(), pushURL, "production", test.tag); err != nil || !found {
					t.Fatalf("retry = %v, %v", found, err)
				}
			}
			if test.err != nil {
				f.expect(test.tag, release.StatusWaiting, "Waiting for the build")
			}
		})
	}
}

func TestAReleaseWaitsForItsDependencies(t *testing.T) {
	f := newFixture(t)
	f.check()
	f.push("v1.7", "7", "7")
	f.check()
	f.work(nil)
	f.promoteErr = &build.UnreleasedDependenciesError{Profile: "production", Packages: []string{"acme/lib"}}
	f.expect("v1.7", release.StatusWaiting, "promote these first: acme/lib")
	f.promoteErr = nil
	f.expect("v1.7", release.StatusWaiting, "acme/lib") // not checked every time
	f.clock = f.clock.Add(time.Minute)
	f.expect("v1.7", release.StatusPromoting, "")
	f.work(errors.New("the signer is down"))
	f.expect("v1.7", release.StatusFailed, "the signer is down")
	f.expect("v1.7", release.StatusFailed, "")
	f.idle()
}

func TestAFailedBuildIsNotRepeated(t *testing.T) {
	f := newFixture(t)
	f.check()
	f.push("v1.7", "7", "7")
	f.check()
	f.work(errors.New("exit status 1"))
	f.expect("v1.7", release.StatusWaiting, "failed (run run-1)")
	f.idle()
}

func TestMovedAndDeletedTags(t *testing.T) {
	f := newFixture(t)
	f.check()
	f.push("v1.7", "7", "7")
	f.check()
	f.work(nil)
	f.check()
	f.work(nil)
	f.expect("v1.7", release.StatusReleased, "")

	f.push("v1.7", "8", "8")
	if tag := f.expect("v1.7", release.StatusRefused, "its commit is version 1.8"); tag.Commit != "8" {
		t.Errorf("tag = %+v", tag)
	}
	delete(f.tags, "v1.7")
	f.expect("v1.7", release.StatusDeleted, "")
	f.idle()
	// Pushing it again releases again: this is also how to ask once more.
	f.push("v1.7", "7", "7")
	f.expect("v1.7", release.StatusPromoting, "")
}

func TestTheGitHostsNoticeOfATag(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	// The first look at the repository's tags is caused by this very push.
	f.push("v1.6", "6", "6")
	f.push("v1.7", "7", "7")
	if err := f.Pushed(ctx, pushURL, "v1.7", false); err != nil {
		t.Fatal(err)
	}
	f.expect("v1.7", release.StatusWaiting, "")
	f.expect("v1.6", release.StatusExisting, "")
	f.work(nil)
	f.check()
	f.work(nil)
	f.expect("v1.7", release.StatusReleased, "")
	// Told late, or twice.
	if err := f.Pushed(ctx, pushURL, "v1.7", false); err != nil {
		t.Fatal(err)
	}
	f.expect("v1.7", release.StatusReleased, "")
	// Deleted and back before anyone looked.
	if err := f.Pushed(ctx, pushURL, "v1.7", true); err != nil {
		t.Fatal(err)
	}
	f.expect("v1.7", release.StatusPromoting, "")
	if err := f.Pushed(ctx, "https://github.com/acme/unknown", "v1.7", false); err == nil {
		t.Error("a tag of an unregistered repository was accepted")
	}
}

func TestAnotherPatternStartsOver(t *testing.T) {
	f := newFixture(t)
	f.check()
	f.push("v1.7", "7", "7")
	f.push("tool-1.7", "7", "7")
	f.patterns = map[string]signing.TagPattern{"production": "tool-{version}"}
	f.expect("tool-1.7", release.StatusExisting, "")
	f.expect("v1.7", "", "")
	f.idle()
	f.patterns = nil
	f.expect("tool-1.7", "", "")
	f.patterns = map[string]signing.TagPattern{"production": "v{version}"}
	f.expect("v1.7", release.StatusExisting, "")
	f.idle()

	// A repository that is no longer registered is forgotten.
	if err := f.store.PruneRepositories(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if err := f.Check(context.Background()); err != nil {
		t.Fatal(err)
	}
	if tags, err := f.store.ReleaseTags(context.Background(), ""); err != nil || len(tags) != 0 {
		t.Errorf("tags = %+v, %v", tags, err)
	}
}

func TestABuildThatNeverRanIsNotAskedForAgain(t *testing.T) {
	ctx := context.Background()
	claim := func(f *fixture) localdata.BuildJob {
		job, claimed, err := f.store.ClaimBuildJob(ctx, "worker", time.Minute)
		if err != nil || !claimed {
			f.Fatalf("nothing is queued (%v)", err)
		}
		return job
	}
	for name, test := range map[string]struct {
		end    func(*fixture) error
		detail string
	}{
		"dismissed": {func(f *fixture) error {
			if err := f.store.BlockBuildJob(ctx, claim(f), errors.New("no package")); err != nil {
				return err
			}
			f.expect("v1.7", release.StatusWaiting, "blocked")
			_, err := f.store.DismissBlockedBuild(ctx, repoURL, "7")
			return err
		}, "cancelled or dismissed"},
		"cancelled": {func(f *fixture) error { _, err := f.store.CancelBuilds(ctx); return err }, "cancelled or dismissed"},
		"no remote": {func(f *fixture) error { return f.store.CompleteBuildJob(ctx, claim(f), errors.New("no remote")) }, "no remote"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.check()
			f.push("v1.7", "7", "7")
			f.check()
			if err := test.end(f); err != nil {
				t.Fatal(err)
			}
			f.expect("v1.7", release.StatusFailed, test.detail)
			f.expect("v1.7", release.StatusFailed, test.detail)
			f.idle()
			if found, err := f.store.RetryReleaseTag(ctx, repoURL, "production", "v1.7"); err != nil || !found {
				t.Fatalf("retry = %v, %v", found, err)
			}
			f.expect("v1.7", release.StatusWaiting, "Waiting for the build")
			f.work(nil)
			f.expect("v1.7", release.StatusPromoting, "")
		})
	}
}

func TestANewPatternAsksForACheckOnce(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	if err := f.store.RegisterRepositories(ctx, []build.Repository{{ID: "r", URL: repoURL, FullName: "acme/tool"}, {ID: "s", URL: "other", FullName: "other"}}); err != nil {
		t.Fatal(err)
	}
	next := func() (string, time.Time) {
		t.Helper()
		url, at, _, err := f.store.NextRepositoryCheck(ctx)
		if err != nil {
			t.Fatal(err)
		}
		return url, at
	}
	claim := func(url string, at time.Time) {
		t.Helper()
		f.clock = f.clock.Add(time.Second)
		if claimed, err := f.store.ClaimRepositoryCheck(ctx, url, at, f.clock); err != nil || !claimed {
			t.Fatalf("claim = %v, %v", claimed, err)
		}
	}
	for range 2 {
		url, at := next()
		claim(url, at)
	}
	delete(f.patterns, "production")
	f.patterns["beta"] = "b{version}"
	f.push("b1.6", "6", "6")
	if err := f.Check(ctx); err != nil {
		t.Fatal(err)
	}
	// Nobody knows yet whether the tag is old, so it is not known at all.
	if tags, err := f.store.ReleaseTags(ctx, repoURL); err != nil || len(tags) != 0 {
		t.Errorf("tags = %+v, %v", tags, err)
	}
	url, at := next()
	if url != "other" && url != repoURL || !at.IsZero() {
		t.Fatalf("next check = %s at %s, want one that is due now", url, at)
	}
	claim(url, at)
	if _, at := next(); at.IsZero() {
		claim("other", at)
	}
	// A repository that cannot be reached is not asked for again and again.
	if err := f.Check(ctx); err != nil {
		t.Fatal(err)
	}
	if _, at := next(); at.IsZero() {
		t.Error("another check was asked for")
	}
	f.expect("b1.6", release.StatusExisting, "")
}

// hangingPromoter does not answer about one commit until it is released.
type hangingPromoter struct {
	*fixture
	asked, release chan struct{}
}

func (p hangingPromoter) ReleaseVersion(ctx context.Context, url, commit, promotion string) (string, error) {
	close(p.asked)
	<-p.release
	return p.fixture.ReleaseVersion(ctx, url, commit, promotion)
}

func TestAHangingRemoteDoesNotHoldUpChecks(t *testing.T) {
	ctx := context.Background()
	f := newFixture(t)
	f.check()
	f.push("v1.7", "7", "7")
	promoter := hangingPromoter{f, make(chan struct{}), make(chan struct{})}
	f.Promoter = promoter
	if err := f.Checked(ctx, repoURL); err != nil {
		t.Fatal(err)
	}
	done := make(chan error)
	go func() { done <- f.Check(ctx) }()
	<-promoter.asked
	checked := make(chan error)
	go func() { checked <- f.Checked(ctx, repoURL) }()
	select {
	case err := <-checked:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(10 * time.Second):
		t.Error("the check waits for the hanging one")
	}
	close(promoter.release)
	if err := <-done; err != nil {
		t.Error(err)
	}
}
