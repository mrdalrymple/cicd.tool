package polling

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"app/internal/activity"
	"app/internal/build"
)

const toolURL = "https://github.com/acme/tool.git"

func repository(url string, heads ...string) build.Repository {
	repo := build.Repository{ID: url, URL: url}
	for _, head := range heads {
		name, commit, _ := strings.Cut(head, "=")
		repo.Branches = append(repo.Branches, build.Branch{Name: name, Head: commit})
	}
	return repo
}

func newPoller(store *memoryStore, git *fakeGit, queue *recordingQueue) *Poller {
	return &Poller{ControlRepo: &fakeControlRepo{}, Store: store, Git: git, Queue: queue, Interval: time.Hour, QueueLimit: 20}
}

func urls(count int) []string {
	list := make([]string, count)
	for index := range list {
		list[index] = fmt.Sprintf("https://github.com/acme/repo-%02d", index)
	}
	return list
}

func TestChecksAreSpreadOverTheInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store, git := &memoryStore{}, &fakeGit{takes: time.Second}
		store.register(urls(12)...)
		var rounds []string
		poller := newPoller(store, git, &recordingQueue{})
		poller.Status = func(line string) { rounds = append(rounds, line) }
		started := time.Now()
		done := make(chan error)
		go func() { done <- poller.Run(ctx) }()

		// The first round does not wait: 12 checks of a second, 4 at a time.
		time.Sleep(10 * time.Second)
		synctest.Wait()
		if len(git.calls) != 12 || git.maxActive != DefaultConcurrency || git.calls[11].at.Sub(started) != 2*time.Second {
			t.Fatalf("first round: %d checks, %d at once, %v", len(git.calls), git.maxActive, git.calls)
		}
		if len(rounds) != 1 || !strings.Contains(rounds[0], "Checked 12 repositories in 3s; queued 0 builds.") {
			t.Errorf("rounds = %q", rounds)
		}
		// Then one check every five minutes, each repository once an hour.
		time.Sleep(2 * time.Hour)
		synctest.Wait()
		later := git.calls[12:]
		if len(later) != 24 {
			t.Fatalf("%d checks in two hours, want 24", len(later))
		}
		seen := map[string]int{}
		for index, call := range later {
			seen[call.url]++
			if index > 0 && call.at.Sub(later[index-1].at) != 5*time.Minute {
				t.Errorf("check %d began %s after the one before", index, call.at.Sub(later[index-1].at))
			}
		}
		for url, times := range seen {
			if times != 2 {
				t.Errorf("%s was checked %d times", url, times)
			}
		}
		// A new repository does not wait for its turn.
		store.register("https://github.com/acme/new")
		time.Sleep(lookAgain + time.Second)
		synctest.Wait()
		if last := git.calls[len(git.calls)-1]; last.url != "https://github.com/acme/new" {
			t.Errorf("the last check was of %s", last.url)
		}
		stop()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Errorf("Run = %v", err)
		}
	})
}

func TestSlowAndBrokenRepositoriesDoNotHoldUpOthers(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store := &memoryStore{}
		all := urls(6)
		store.register(all...)
		// The first hangs for hours, and the second cannot be reached.
		git := &fakeGit{slow: map[string]time.Duration{all[0]: 150 * time.Minute}, broken: map[string]bool{all[1]: true}}
		var log lockedLog
		poller := newPoller(store, git, &recordingQueue{})
		poller.Activity = activity.New(nil, &log, "test")
		done := make(chan error)
		go func() { done <- poller.Run(ctx) }()
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		counts := map[string]int{}
		for _, call := range git.calls {
			counts[call.url]++
		}
		if counts[all[0]] != 1 {
			t.Errorf("the slow repository was checked %d times, want only the check still going on", counts[all[0]])
		}
		for _, url := range all[1:] {
			if counts[url] != 3 {
				t.Errorf("%s was checked %d times, want once at the start and once an hour", url, counts[url])
			}
		}
		if got := strings.Count(log.String(), all[1]+": Could not check: unreachable"); got != 3 {
			t.Errorf("the failure was reported %d times: %s", got, &log)
		}
		stop()
		<-done
	})
}

func TestCloningHasItsOwnLimit(t *testing.T) {
	for _, test := range []struct{ setting, want int }{{0, 1}, {3, 3}} {
		synctest.Test(t, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			store := &memoryStore{}
			all := urls(20)
			store.register(all...)
			// All but the last two are new, and clone for two hours each.
			git := &fakeGit{takes: time.Second, slow: map[string]time.Duration{}, uncloned: map[string]bool{}}
			for _, url := range all[:18] {
				git.uncloned[url], git.slow[url] = true, 2*time.Hour
			}
			var rounds []string
			poller := newPoller(store, git, &recordingQueue{})
			poller.CloneConcurrency = test.setting
			poller.Status = func(line string) { rounds = append(rounds, line) }
			done := make(chan error)
			go func() { done <- poller.Run(ctx) }()

			time.Sleep(10 * time.Second)
			synctest.Wait()
			if len(git.calls) != test.want+2 {
				t.Errorf("limit %d: %d checks began, want %d clones and the 2 cloned ones", test.setting, len(git.calls), test.want)
			}
			if len(rounds) != 1 || !strings.Contains(rounds[0], "Checked 2 repositories in 1s; queued 0 builds. Still to clone: 18.") {
				t.Errorf("rounds = %q", rounds)
			}
			// One that is dropped while it waits is not cloned.
			store.forget(all[17])
			time.Sleep(90 * time.Hour)
			synctest.Wait()
			counts := map[string]int{}
			for _, call := range git.clones {
				counts[call.url]++
			}
			if len(counts) != 17 || len(git.clones) != 17 || counts[all[17]] != 0 {
				t.Errorf("clones = %v, want each remaining repository once", counts)
			}
			if git.maxCloning != test.want {
				t.Errorf("%d clones at once, want %d", git.maxCloning, test.want)
			}
			if last := rounds[len(rounds)-1]; !strings.Contains(last, "Checked 19 repositories") || strings.Contains(last, "clone") {
				t.Errorf("the last round = %q", last)
			}
			stop()
			<-done
		})
	}
}

func TestStoppingDoesNotWaitForClones(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store := &memoryStore{}
		all := urls(5)
		store.register(all...)
		git := &fakeGit{takes: time.Hour, uncloned: map[string]bool{}}
		for _, url := range all {
			git.uncloned[url] = true
		}
		poller := newPoller(store, git, &recordingQueue{})
		done := make(chan error)
		go func() { done <- poller.Run(ctx) }()
		time.Sleep(time.Minute)
		stopped := time.Now()
		stop()
		<-done
		if waited := time.Since(stopped); waited != 0 || len(git.calls) != 1 || len(poller.active) != 0 {
			t.Errorf("stopped after %s, %d clones, active %v", waited, len(git.calls), poller.active)
		}
	})
}

func TestChecksThatCannotKeepUpSaySo(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store := &memoryStore{}
		store.register(urls(40)...)
		var log lockedLog
		git := &fakeGit{takes: 30 * time.Second} // 5 minutes for a round
		poller := newPoller(store, git, &recordingQueue{})
		poller.Interval, poller.Activity = time.Minute, activity.New(nil, &log, "test")
		done := make(chan error)
		go func() { done <- poller.Run(ctx) }()
		time.Sleep(20 * time.Minute)
		if git.maxActive != DefaultConcurrency {
			t.Errorf("%d checks at once", git.maxActive)
		}
		if !strings.Contains(log.String(), "Checks are behind") || !strings.Contains(log.String(), "5m0s ago, and the interval is 1m0s") {
			t.Errorf("log = %s", &log)
		}
		stop()
		<-done
	})
}

func TestTwoServersShareTheChecksOfARound(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store, git := &memoryStore{}, &fakeGit{takes: time.Second}
		store.register(urls(10)...)
		var group sync.WaitGroup
		for range 2 {
			group.Go(func() { _ = newPoller(store, git, &recordingQueue{}).Run(ctx) })
		}
		time.Sleep(time.Minute)
		synctest.Wait()
		if len(git.calls) != 10 {
			t.Errorf("%d checks of 10 repositories", len(git.calls))
		}
		stop()
		group.Wait()
	})
}

func TestTheControlRepoIsSyncedOncePerInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, stop := context.WithCancel(t.Context())
		store := &memoryStore{}
		var log lockedLog
		registered := 0
		poller := newPoller(store, &fakeGit{}, &recordingQueue{})
		poller.ControlRepo = &fakeControlRepo{head: "before-sha", syncHead: "after-sha"}
		poller.Activity, poller.Register = activity.New(nil, &log, "test"), func(context.Context) error { registered++; return nil }
		done := make(chan error)
		go func() { done <- poller.Run(ctx) }()
		time.Sleep(2*time.Hour + time.Minute)
		synctest.Wait()
		if registered != 2 {
			t.Errorf("registered %d times in two hours", registered)
		}
		if want := "[poll] Control repo SHA: before-sha.\n[poll] Control repo updated: before-sha -> after-sha.\n"; log.String() != want {
			t.Errorf("log = %q, want %q", &log, want)
		}
		if len(store.events) != 1 || store.events[0].Kind != "control_repo_updated" ||
			store.events[0].CurrentSHA != "before-sha" || store.events[0].UpdatedSHA != "after-sha" {
			t.Errorf("events = %+v", store.events)
		}
		stop()
		<-done
	})
}

func TestCheckQueuesChangedHeadsOnce(t *testing.T) {
	store := &memoryStore{}
	git := &fakeGit{repos: map[string]build.Repository{toolURL: repository(toolURL, "main=one", "feature=same")}}
	queue := &recordingQueue{}
	poller := newPoller(store, git, queue)
	var told []string
	poller.OnChecked = func(_ context.Context, url string) error { told = append(told, url); return nil }
	check := func(want int) {
		t.Helper()
		if queued, err := poller.check(context.Background(), toolURL); err != nil || queued != want {
			t.Fatalf("queued %d builds, %v; want %d", queued, err, want)
		}
	}
	check(0) // what a new repository starts with is not built
	if store.repositories[toolURL].Branches[0].Head != "one" {
		t.Errorf("repository = %+v", store.repositories[toolURL])
	}
	git.repos[toolURL] = repository(toolURL, "main=two", "feature=same", "new=three", "hook=four")
	store.pushed = []string{"refs/heads/hook four", "refs/heads/other two"} // a webhook reported these
	check(2)
	check(0)
	var got []string
	for _, request := range queue.requests {
		got = append(got, request.Ref+" "+request.Commit)
		if request.Trigger != "poll" || request.EventType != "push" || request.RepositoryURL != toolURL || request.EventID == "" {
			t.Errorf("request = %+v", request)
		}
	}
	if want := []string{"refs/heads/main two", "refs/heads/new three"}; !slices.Equal(got, want) {
		t.Errorf("queued %q, want %q", got, want)
	}
	if len(told) != 3 {
		t.Errorf("told of %d checks, want 3", len(told))
	}
}

func TestCheckRetriesWhatTheQueueRejected(t *testing.T) {
	store := &memoryStore{}
	git := &fakeGit{repos: map[string]build.Repository{toolURL: repository(toolURL, "main=old")}}
	queue := &recordingQueue{}
	poller := newPoller(store, git, queue)
	if _, err := poller.check(context.Background(), toolURL); err != nil {
		t.Fatal(err)
	}
	git.repos[toolURL] = repository(toolURL, "main=new")
	queue.err = errors.New("queue unavailable")
	if _, err := poller.check(context.Background(), toolURL); err == nil || store.heads[toolURL]["main"] != "old" {
		t.Fatalf("error = %v, snapshot = %v; want an error and the old snapshot", err, store.heads[toolURL])
	}
	// A commit that cannot be built is reported once.
	var invalid *build.PipelineValidationError
	queue.err = &build.PipelineValidationError{Err: errors.New("missing pipeline")}
	if _, err := poller.check(context.Background(), toolURL); !errors.As(err, &invalid) {
		t.Fatalf("error = %v, want a validation failure", err)
	}
	if queued, err := poller.check(context.Background(), toolURL); err != nil || queued != 0 {
		t.Fatalf("second check = %d, %v; want nothing", queued, err)
	}
}

type fakeControlRepo struct{ head, syncHead string }

func (r *fakeControlRepo) Head(context.Context) (string, error) { return r.head, nil }

func (r *fakeControlRepo) Sync(context.Context) error {
	if r.syncHead != "" {
		r.head = r.syncHead
	}
	return nil
}

type memoryStore struct {
	mu           sync.Mutex
	checks       map[string]time.Time
	repositories map[string]build.Repository
	heads        map[string]map[string]string
	events       []build.Event
	pushed       []string
}

func (s *memoryStore) register(urls ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.checks == nil {
		s.checks = map[string]time.Time{}
	}
	for _, url := range urls {
		s.checks[url] = time.Time{}
	}
}

func (s *memoryStore) forget(url string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.checks, url)
}

func (s *memoryStore) RegisteredURL(_ context.Context, url string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, found := s.checks[url]; !found {
		return "", nil
	}
	return url, nil
}

func (s *memoryStore) NextRepositoryCheck(context.Context) (string, time.Time, int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	next := ""
	for url, at := range s.checks {
		if next == "" || at.Before(s.checks[next]) || at.Equal(s.checks[next]) && url < next {
			next = url
		}
	}
	return next, s.checks[next], len(s.checks), nil
}

func (s *memoryStore) ClaimRepositoryCheck(_ context.Context, url string, last, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.checks[url].Equal(last) {
		return false, nil
	}
	s.checks[url] = now
	return true, nil
}

func (s *memoryStore) PushQueued(_ context.Context, _, ref, commit string) (bool, error) {
	return slices.Contains(s.pushed, ref+" "+commit), nil
}

func (s *memoryStore) RecordEvent(_ context.Context, event build.Event) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.events = append(s.events, event)
	return nil
}

func (s *memoryStore) SaveRepository(_ context.Context, repository build.Repository) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.repositories == nil {
		s.repositories = map[string]build.Repository{}
	}
	s.repositories[repository.URL] = repository
	return nil
}

func (s *memoryStore) PollingHeads(_ context.Context, url string) (map[string]string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	heads, seen := s.heads[url]
	return heads, seen, nil
}

func (s *memoryStore) SavePollingHeads(_ context.Context, url string, heads map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heads == nil {
		s.heads = map[string]map[string]string{}
	}
	s.heads[url] = heads
	return nil
}

type gitCall struct {
	url string
	at  time.Time
}

type fakeGit struct {
	mu                sync.Mutex
	repos             map[string]build.Repository
	takes             time.Duration
	slow              map[string]time.Duration
	broken            map[string]bool
	calls             []gitCall
	active, maxActive int
	uncloned          map[string]bool
	clones            []gitCall

	cloning, maxCloning int
}

func (g *fakeGit) Cloned(url string) (bool, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.uncloned[url], nil
}

func (g *fakeGit) Update(ctx context.Context, url string) (build.Repository, error) {
	g.mu.Lock()
	g.calls = append(g.calls, gitCall{url, time.Now()})
	g.active++
	g.maxActive = max(g.maxActive, g.active)
	repo, takes := g.repos[url], max(g.takes, g.slow[url])
	cloning := g.uncloned[url]
	if cloning {
		g.clones = append(g.clones, gitCall{url, time.Now()})
		g.cloning++
		g.maxCloning = max(g.maxCloning, g.cloning)
	}
	g.mu.Unlock()
	defer func() {
		g.mu.Lock()
		g.active--
		if cloning {
			g.cloning--
			delete(g.uncloned, url)
			delete(g.slow, url)
		}
		g.mu.Unlock()
	}()
	select {
	case <-ctx.Done():
		return build.Repository{}, ctx.Err()
	case <-time.After(takes):
	}
	if g.broken[url] {
		return build.Repository{}, errors.New("unreachable")
	}
	return repo, nil
}

type recordingQueue struct {
	requests []build.TriggerRequest
	err      error
}

func (q *recordingQueue) EnqueueBuild(_ context.Context, request build.TriggerRequest, _ int) (bool, error) {
	if q.err != nil {
		return false, q.err
	}
	q.requests = append(q.requests, request)
	return true, nil
}

type lockedLog struct {
	mu   sync.Mutex
	text strings.Builder
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.text.String()
}

func TestRefreshOnlyKeepsUpWithoutBuilding(t *testing.T) {
	store := &memoryStore{}
	git := &fakeGit{repos: map[string]build.Repository{toolURL: repository(toolURL, "main=one")}}
	queue := &recordingQueue{}
	poller := newPoller(store, git, queue)
	poller.RefreshOnly = true
	check := func(want int) {
		t.Helper()
		if queued, err := poller.check(context.Background(), toolURL); err != nil || queued != want {
			t.Fatalf("queued %d builds, %v; want %d", queued, err, want)
		}
	}
	check(0)
	git.repos[toolURL] = repository(toolURL, "main=two")
	check(0)
	if head := store.repositories[toolURL].Branches[0].Head; head != "two" {
		t.Errorf("the branch is at %q; it was not refreshed", head)
	}
	// What was pushed meanwhile is not built when building is turned on.
	poller.RefreshOnly = false
	check(0)
	git.repos[toolURL] = repository(toolURL, "main=three")
	check(1)
}
