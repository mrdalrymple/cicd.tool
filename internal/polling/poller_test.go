package polling

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"cicd/internal/build"
	"cicd/internal/controlrepo"
)

func TestPollQueuesChangedBranchHeadsOnlyOnce(t *testing.T) {
	const repositoryURL = "https://github.com/acme/tool.git"
	store := &memoryStore{
		heads: map[string]map[string]string{
			repositoryURL: {"main": "old-main", "feature": "same"},
		},
		snapshots: map[string]bool{repositoryURL: true},
	}
	git := &fakeGit{repos: map[string]build.Repository{
		repositoryURL: {
			URL: repositoryURL,
			Branches: []build.Branch{
				{Name: "main", Head: "new-main"},
				{Name: "feature", Head: "same"},
				{Name: "new", Head: "new-branch"},
			},
		},
	}}
	queue := &recordingQueue{}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{{URL: repositoryURL}}},
		Store:       store,
		Git:         git,
		Queue:       queue,
		QueueLimit:  20,
		Concurrency: 2,
	}

	stats, err := poller.Poll(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if stats.Repositories != 1 || stats.BuildsQueued != 2 || len(queue.requests) != 2 {
		t.Fatalf("stats=%+v requests=%+v; want one repository and two changed heads", stats, queue.requests)
	}
	requests := map[string]build.TriggerRequest{}
	for _, request := range queue.requests {
		requests[request.Ref] = request
	}
	for ref, commit := range map[string]string{
		"refs/heads/main": "new-main",
		"refs/heads/new":  "new-branch",
	} {
		request, ok := requests[ref]
		if !ok || request.Commit != commit || request.Trigger != "poll" || request.EventType != "push" ||
			request.RepositoryURL != repositoryURL || request.EventID == "" {
			t.Errorf("request for %q = %+v, want poll trigger for %q", ref, request, commit)
		}
	}

	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(queue.requests) != 2 {
		t.Fatalf("poll queued %d requests after unchanged second scan, want no additional request", len(queue.requests))
	}
}

func TestPollSeedsNewRepositoryWithoutBuildingExistingHeads(t *testing.T) {
	const repositoryURL = "https://github.com/acme/new.git"
	store := &memoryStore{}
	git := &fakeGit{repos: map[string]build.Repository{
		repositoryURL: {URL: repositoryURL, Branches: []build.Branch{{Name: "main", Head: "first"}}},
	}}
	queue := &recordingQueue{}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{{URL: repositoryURL}}},
		Store:       store,
		Git:         git,
		Queue:       queue,
		QueueLimit:  20,
	}

	stats, err := poller.Poll(context.Background())
	if err != nil || stats.BuildsQueued != 0 || len(queue.requests) != 0 {
		t.Fatalf("initial poll stats=%+v requests=%+v err=%v; want baseline only", stats, queue.requests, err)
	}
	if len(store.repositories) != 1 || store.repositories[repositoryURL].URL != repositoryURL {
		t.Fatalf("cached repositories = %#v; want newly registered repository cached", store.repositories)
	}
	git.repos[repositoryURL] = build.Repository{
		URL: repositoryURL, Branches: []build.Branch{{Name: "main", Head: "second"}},
	}
	stats, err = poller.Poll(context.Background())
	if err != nil || stats.BuildsQueued != 1 || len(queue.requests) != 1 ||
		queue.requests[0].Commit != "second" {
		t.Fatalf("updated poll stats=%+v requests=%+v err=%v; want changed head queued", stats, queue.requests, err)
	}
}

func TestPollWarnsAndProcessesEquivalentRegistrationsOnce(t *testing.T) {
	const repositoryURL = "https://github.com/acme/tool"
	const duplicateURL = "https://github.com/acme/tool.git"
	store := &memoryStore{
		repositories: map[string]build.Repository{
			repositoryURL: {URL: repositoryURL},
			duplicateURL:  {URL: duplicateURL},
		},
	}
	var log strings.Builder
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{
			{URL: repositoryURL},
			{URL: duplicateURL},
		}},
		Store: store,
		Git: &fakeGit{repos: map[string]build.Repository{
			repositoryURL: {URL: repositoryURL},
		}},
		Queue: &recordingQueue{},
		Log:   &log,
	}

	for range 2 {
		stats, err := poller.Poll(context.Background())
		if err != nil || stats.Repositories != 1 {
			t.Fatalf("poll stats=%+v err=%v; want one repository checked", stats, err)
		}
	}
	if len(store.repositories) != 1 || store.repositories[repositoryURL].URL != repositoryURL {
		t.Fatalf("cached repositories = %#v; want only the first registration", store.repositories)
	}
	if got := strings.Count(log.String(), "Warning: these repository registrations"); got != 1 {
		t.Fatalf("duplicate warning count = %d, want one; log: %q", got, log.String())
	}
	if !strings.Contains(log.String(), repositoryURL) || !strings.Contains(log.String(), duplicateURL) {
		t.Fatalf("duplicate warning = %q; want both equivalent URLs listed", log.String())
	}
}

func TestPollLogsAndRecordsControlRepoUpdate(t *testing.T) {
	const repositoryURL = "https://github.com/acme/tool.git"
	controlRepo := &fakeControlRepo{
		registrations: []controlrepo.Registration{{URL: repositoryURL}},
		head:          "before-sha",
		syncHead:      "after-sha",
	}
	store := &memoryStore{}
	var log strings.Builder
	poller := Poller{
		ControlRepo: controlRepo,
		Store:       store,
		Git: &fakeGit{repos: map[string]build.Repository{
			repositoryURL: {URL: repositoryURL},
		}},
		Queue: &recordingQueue{},
		Log:   &log,
	}

	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if len(store.events) != 1 {
		t.Fatalf("recorded events = %#v, want one control-repo update", store.events)
	}
	event := store.events[0]
	if event.Kind != "control_repo_updated" || event.CurrentSHA != "before-sha" ||
		event.UpdatedSHA != "after-sha" || !strings.Contains(event.Message, "before-sha to after-sha") {
		t.Fatalf("recorded event = %+v, want before/after control-repo SHAs", event)
	}
	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	wantLog := "[poll] Control repo SHA: before-sha.\n[poll] Control repo updated: before-sha -> after-sha.\n"
	if log.String() != wantLog {
		t.Fatalf("polling log = %q, want only startup SHA and update line %q", log.String(), wantLog)
	}
	if len(store.events) != 1 {
		t.Fatalf("recorded events after unchanged poll = %d, want one", len(store.events))
	}
}

func TestPollPrunesRepositoriesRemovedFromControlRepo(t *testing.T) {
	const registeredURL = "https://github.com/acme/current.git"
	const removedURL = "https://github.com/acme/removed.git"
	store := &memoryStore{
		repositories: map[string]build.Repository{
			registeredURL: {URL: registeredURL},
			removedURL:    {URL: removedURL},
		},
		heads: map[string]map[string]string{
			removedURL: {"main": "old"},
		},
		snapshots: map[string]bool{removedURL: true},
	}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{{URL: registeredURL}}},
		Store:       store,
		Git: &fakeGit{repos: map[string]build.Repository{
			registeredURL: {URL: registeredURL, Branches: []build.Branch{{Name: "main", Head: "current"}}},
		}},
		Queue: &recordingQueue{},
	}

	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, exists := store.repositories[removedURL]; exists {
		t.Fatalf("removed repository %q remains cached", removedURL)
	}
	if _, exists := store.snapshots[removedURL]; exists {
		t.Fatalf("removed repository %q retains a polling snapshot", removedURL)
	}
	if _, exists := store.repositories[registeredURL]; !exists {
		t.Fatalf("registered repository %q was removed from cache", registeredURL)
	}
}

func TestPollRetriesWhenDatabaseQueueRejectsRequest(t *testing.T) {
	const repositoryURL = "https://github.com/acme/tool.git"
	store := &memoryStore{
		heads:     map[string]map[string]string{repositoryURL: {"main": "old"}},
		snapshots: map[string]bool{repositoryURL: true},
	}
	git := &fakeGit{repos: map[string]build.Repository{
		repositoryURL: {URL: repositoryURL, Branches: []build.Branch{{Name: "main", Head: "new"}}},
	}}
	queue := &recordingQueue{err: errors.New("queue unavailable")}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{{URL: repositoryURL}}},
		Store:       store,
		Git:         git,
		Queue:       queue,
		QueueLimit:  20,
	}

	_, err := poller.Poll(context.Background())
	if err == nil {
		t.Fatal("Poll succeeded despite queue rejection")
	}
	if store.heads[repositoryURL]["main"] != "old" {
		t.Fatalf("poll snapshot advanced after enqueue failure: %#v", store.heads[repositoryURL])
	}
	queue.err = nil
	stats, err := poller.Poll(context.Background())
	if err != nil || stats.BuildsQueued != 1 {
		t.Fatalf("retry stats=%+v err=%v; want one queued build", stats, err)
	}
}

func TestPollReportsInvalidPipelineAndAdvancesSnapshot(t *testing.T) {
	const repositoryURL = "https://github.com/acme/tool.git"
	store := &memoryStore{
		heads:     map[string]map[string]string{repositoryURL: {"main": "old"}},
		snapshots: map[string]bool{repositoryURL: true},
	}
	git := &fakeGit{repos: map[string]build.Repository{
		repositoryURL: {URL: repositoryURL, Branches: []build.Branch{{Name: "main", Head: "new"}}},
	}}
	queue := &recordingQueue{err: &build.PipelineValidationError{Err: errors.New("missing pipeline")}}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: []controlrepo.Registration{{URL: repositoryURL}}},
		Store:       store,
		Git:         git,
		Queue:       queue,
		QueueLimit:  20,
	}

	_, err := poller.Poll(context.Background())
	var validationErr *build.PipelineValidationError
	if !errors.As(err, &validationErr) {
		t.Fatalf("Poll error = %v, want pipeline validation failure", err)
	}
	if store.heads[repositoryURL]["main"] != "new" {
		t.Fatalf("poll snapshot = %#v, want invalid immutable commit recorded to avoid repeated validation", store.heads[repositoryURL])
	}
	stats, err := poller.Poll(context.Background())
	if err != nil || stats.BuildsQueued != 0 || len(queue.requests) != 0 {
		t.Fatalf("second poll stats=%+v requests=%+v err=%v; want no repeated validation/enqueue", stats, queue.requests, err)
	}
}

func TestPollBoundsRepositoryConcurrency(t *testing.T) {
	registrations := make([]controlrepo.Registration, 8)
	repos := make(map[string]build.Repository, len(registrations))
	for i := range registrations {
		url := fmt.Sprintf("https://github.com/acme/repo-%d.git", i)
		registrations[i] = controlrepo.Registration{URL: url}
		repos[url] = build.Repository{URL: url}
	}
	git := &fakeGit{repos: repos}
	store := &memoryStore{}
	poller := Poller{
		ControlRepo: &fakeControlRepo{registrations: registrations},
		Store:       store,
		Git:         git,
		Queue:       &recordingQueue{},
		Concurrency: 2,
	}
	if _, err := poller.Poll(context.Background()); err != nil {
		t.Fatal(err)
	}
	if git.maxActive > 2 {
		t.Fatalf("maximum concurrent repository refreshes = %d, want at most 2", git.maxActive)
	}
	if git.maxActive < 2 {
		t.Fatalf("maximum concurrent repository refreshes = %d, want parallel work", git.maxActive)
	}
}

type fakeControlRepo struct {
	registrations []controlrepo.Registration
	head          string
	syncHead      string
}

func (r *fakeControlRepo) Head(context.Context) (string, error) { return r.head, nil }

func (r *fakeControlRepo) Sync(context.Context) error {
	if r.syncHead != "" {
		r.head = r.syncHead
	}
	return nil
}

func (r *fakeControlRepo) Repositories(context.Context) ([]controlrepo.Registration, error) {
	return r.registrations, nil
}

type memoryStore struct {
	mu           sync.Mutex
	repositories map[string]build.Repository
	heads        map[string]map[string]string
	snapshots    map[string]bool
	events       []build.Event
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
		s.repositories = make(map[string]build.Repository)
	}
	s.repositories[repository.URL] = repository
	return nil
}

func (s *memoryStore) PruneRepositories(_ context.Context, repositoryURLs []string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	registered := make(map[string]struct{}, len(repositoryURLs))
	for _, repositoryURL := range repositoryURLs {
		registered[repositoryURL] = struct{}{}
	}
	for repositoryURL := range s.repositories {
		if _, ok := registered[repositoryURL]; !ok {
			delete(s.repositories, repositoryURL)
		}
	}
	for repositoryURL := range s.snapshots {
		if _, ok := registered[repositoryURL]; !ok {
			delete(s.snapshots, repositoryURL)
			delete(s.heads, repositoryURL)
		}
	}
	return nil
}

func (s *memoryStore) PollingHeads(_ context.Context, repositoryURL string) (map[string]string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	heads := make(map[string]string)
	for branch, head := range s.heads[repositoryURL] {
		heads[branch] = head
	}
	return heads, s.snapshots[repositoryURL], nil
}

func (s *memoryStore) SavePollingHeads(_ context.Context, repositoryURL string, heads map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.heads == nil {
		s.heads = make(map[string]map[string]string)
	}
	if s.snapshots == nil {
		s.snapshots = make(map[string]bool)
	}
	s.heads[repositoryURL] = heads
	s.snapshots[repositoryURL] = true
	return nil
}

type fakeGit struct {
	mu        sync.Mutex
	repos     map[string]build.Repository
	active    int
	maxActive int
}

func (g *fakeGit) Refresh(_ context.Context, repositoryURL string) (build.Repository, error) {
	g.mu.Lock()
	g.active++
	if g.active > g.maxActive {
		g.maxActive = g.active
	}
	repo := g.repos[repositoryURL]
	g.mu.Unlock()
	time.Sleep(5 * time.Millisecond)
	g.mu.Lock()
	g.active--
	g.mu.Unlock()
	if repo.URL == "" {
		return build.Repository{}, fmt.Errorf("unknown repository %q", repositoryURL)
	}
	return repo, nil
}

type recordingQueue struct {
	mu       sync.Mutex
	requests []build.TriggerRequest
	err      error
	seen     map[string]bool
}

func (q *recordingQueue) EnqueueBuild(_ context.Context, request build.TriggerRequest, _ int) (bool, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.err != nil {
		return false, q.err
	}
	if q.seen == nil {
		q.seen = make(map[string]bool)
	}
	if q.seen[request.EventID] {
		return false, nil
	}
	q.seen[request.EventID] = true
	q.requests = append(q.requests, request)
	return true, nil
}
