package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"app/internal/build"
	"app/internal/packagestore"
	"app/internal/product"
	"app/internal/release"
)

type testStore struct{}

func (testStore) SaveRepository(context.Context, build.Repository) error { return nil }

func (testStore) Repositories(context.Context) ([]build.Repository, error) {
	return []build.Repository{{
		ID: "repo-1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool",
		Branches: []build.Branch{{Name: "main", Head: strings.Repeat("a", 40)}},
	}}, nil
}

type emptyRepositoryStore struct {
	testStore
}

func (emptyRepositoryStore) Repositories(context.Context) ([]build.Repository, error) {
	return nil, nil
}

func (testStore) Runs(context.Context, string) ([]build.Run, error) {
	return []build.Run{{ID: "run-1", Repository: "repo-1", Commit: strings.Repeat("a", 40), Status: "succeeded", StartedAt: time.Unix(1, 0).UTC()}}, nil
}

func (testStore) RunsForCommit(context.Context, string, string) ([]build.Run, error) {
	return []build.Run{{ID: "run-1", Repository: "repo-1", Commit: strings.Repeat("a", 40),
		Status: "succeeded", Trigger: "manual", StartedAt: time.Unix(1, 0).UTC(), Attempts: 1}}, nil
}

func (testStore) LatestRunStatuses(context.Context, string) (map[string]string, error) {
	return map[string]string{strings.Repeat("a", 40): "succeeded", strings.Repeat("b", 40): "failed"}, nil
}

func (s testStore) RecentRunStatuses(ctx context.Context, id string, _ int) (map[string]string, error) {
	return s.LatestRunStatuses(ctx, id)
}

func (testStore) StageLogsNow(_ context.Context, runID, name string) (map[string]string, map[string]int, bool, error) {
	if runID != "run-1" || name != "build" {
		return nil, nil, false, nil
	}
	return map[string]string{"stage_run": "compiled"}, map[string]int{"stage_run": 3}, true, nil
}

func (testStore) LiveLogAfter(_ context.Context, runID, stage, phase string, after int) (string, int, error) {
	return fmt.Sprintf("%s/%s/%s after %d", runID, stage, phase, after), after + 1, nil
}

func (testStore) RunPackages(_ context.Context, runID string) ([]build.RunPackage, error) {
	digest := "sha256:" + strings.Repeat("d", 64)
	return []build.RunPackage{
		{RunID: runID, Role: build.PackageConsumed, Alias: "lib", Package: "acme/lib", Selector: "1.0",
			Digest: digest, Commit: strings.Repeat("c", 40), Repository: "https://github.com/acme/lib", ProducerRunID: "run-1", Profile: "preprod"},
		{RunID: runID, Role: build.PackageDeclared, Package: "acme/docs", Profile: "preprod"},
		{RunID: runID, Role: build.PackageDeclared, Package: "acme/tool", Profile: "preprod"},
		{RunID: runID, Role: build.PackagePublished, Package: "acme/tool", Selector: "2.0",
			Digest: digest, Commit: strings.Repeat("a", 40), Repository: "https://github.com/acme/tool", ProducerRunID: runID},
	}, nil
}

func (testStore) ReleaseTags(context.Context, string) ([]release.Tag, error) {
	return []release.Tag{
		{Name: "v1", Status: release.StatusReleased}, {Name: "v2", Status: release.StatusRefused, Detail: "why"},
		{Name: "v3", Status: release.StatusExisting}, {Name: "v4", Status: release.StatusWaiting},
	}, nil
}

func (testStore) RetryReleaseTag(_ context.Context, _, _, tag string) (bool, error) {
	return tag == "v2", nil
}

func (testStore) PackageConsumers(context.Context, string, string, string, string, int, int) ([]build.PackageConsumer, int, error) {
	return []build.PackageConsumer{{RunID: "run-1", Status: "succeeded", Selector: "1.0"}}, 1, nil
}

func (testStore) Stages(context.Context, string) ([]build.StageRun, error) {
	return []build.StageRun{{
		RunID: "run-1", Name: "build", Status: "succeeded",
		Phases: []build.StagePhaseRun{{Name: "container_setup", Status: "succeeded", Detail: "Image reused."}},
		Host:   &build.StageHost{Machine: "node-7", Cluster: "prod-east", Pod: "pod-1"},
	}}, nil
}

type testRepositoryGit struct{}

func (testRepositoryGit) Commits(context.Context, string, string) ([]build.Commit, error) {
	return []build.Commit{{SHA: strings.Repeat("a", 40), Message: "first", Author: "Test",
		AuthoredAt: time.Unix(1, 0).UTC()}}, nil
}

func (testRepositoryGit) CommitMessage(_ context.Context, _, commit string) (string, bool, error) {
	if commit != strings.Repeat("a", 40) {
		return "", false, errors.New("unexpected commit " + commit)
	}
	return "first", true, nil
}

func (testRepositoryGit) Refresh(_ context.Context, url string) (build.Repository, error) {
	return build.Repository{ID: "github:42", URL: url, Branches: []build.Branch{{Name: "fetched", Head: "one"}}}, nil
}

func (testRepositoryGit) Tags(context.Context, string) ([]release.GitTag, error) {
	return []release.GitTag{{Name: "v1", Commit: "one"}}, nil
}

func TestBuildsNameTheirCommit(t *testing.T) {
	handler := Handler{Store: testStore{}, Git: testRepositoryGit{}, Queue: &testQueue{}}
	for _, path := range []string{"/api/runs/run-1", "/api/repositories/repo-1/commits/" + strings.Repeat("a", 40) + "/builds"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"commit_message":"first"`) {
			t.Errorf("%s = %d %s", path, response.Code, response.Body.String())
		}
	}
}

func TestACommitWithoutBuildsIsDescribed(t *testing.T) {
	handler := Handler{Store: unbuiltStore{}, Git: testRepositoryGit{}, Queue: &testQueue{}}
	for commit, want := range map[string]string{
		strings.Repeat("a", 40): `"commit_message":"first","commit_message_error":""`,
		strings.Repeat("b", 40): `"commit_message":"","commit_message_error":"unexpected commit`,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/repositories/repo-1/commits/"+commit+"/builds", nil))
		if body := response.Body.String(); response.Code != http.StatusOK || !strings.Contains(body, want) ||
			!strings.Contains(body, `"builds":[]`) || !strings.Contains(body, `"commit_url":"https://github.com/acme/tool/commit/`+commit) {
			t.Errorf("%d %s; want %s", response.Code, body, want)
		}
	}
}

type unbuiltStore struct{ testStore }

func (unbuiltStore) RunsForCommit(context.Context, string, string) ([]build.Run, error) {
	return nil, nil
}

type testQueue struct {
	requests   []build.TriggerRequest
	stats      build.QueueStats
	cancelled  int
	enqueueErr error
	blocked    []build.BlockedBuild
	retried    []string
}

type testOperationalReporter struct {
	stats build.OperationalStats
}

func (r testOperationalReporter) BuildOperationalStats(context.Context, time.Time) (build.OperationalStats, error) {
	return r.stats, nil
}

func (q *testQueue) EnqueueBuild(ctx context.Context, request build.TriggerRequest, _ int) (bool, error) {
	if q.enqueueErr != nil {
		return false, q.enqueueErr
	}
	if active, _ := q.HasActiveBuild(ctx, request.RepositoryURL, request.Commit); active {
		return false, nil
	}
	q.requests = append(q.requests, request)
	return true, nil
}

func TestBuildRequestReturnsPipelineValidationErrorToUser(t *testing.T) {
	queue := &testQueue{enqueueErr: &build.PipelineValidationError{
		Err: errors.New("required file " + product.PipelineFile + " is missing"),
	}}
	handler := Handler{Store: testStore{}, Queue: queue}
	request := httptest.NewRequest(http.MethodPost, "/api/builds", strings.NewReader(
		`{"repository_url":"https://github.com/acme/tool.git","commit":"`+strings.Repeat("a", 40)+`"}`))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(response.Body.String(), "required file "+product.PipelineFile+" is missing") {
		t.Fatalf("build response = %d %q; want actionable pipeline validation error", response.Code, response.Body.String())
	}
	if len(queue.requests) != 0 {
		t.Fatalf("queued requests = %d, want invalid pipeline rejected before enqueue", len(queue.requests))
	}
}

func (q *testQueue) HasActiveBuild(_ context.Context, repositoryURL, commit string) (bool, error) {
	for _, request := range q.requests {
		if request.RepositoryURL == repositoryURL && request.Commit == commit {
			return true, nil
		}
	}
	return false, nil
}

func (q *testQueue) BuildJobStates(_ context.Context, repositoryURL string) (map[string]string, error) {
	states := map[string]string{}
	for _, request := range q.requests {
		if request.RepositoryURL == repositoryURL {
			states[request.Commit] = "queued"
		}
	}
	for _, item := range q.blocked {
		if item.RepositoryURL == repositoryURL {
			states[item.Commit] = "blocked"
		}
	}
	return states, nil
}

func (q *testQueue) BuildQueueStats(context.Context) (build.QueueStats, error) {
	return q.stats, nil
}

func (q *testQueue) CancelBuilds(context.Context) (int, error) {
	return q.cancelled, nil
}

func TestHandlerExposesRepositoryRunAndQueuedBuildRoutes(t *testing.T) {
	queue := &testQueue{}
	handler := Handler{Store: testStore{}, Git: testRepositoryGit{}, Queue: queue}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `id="repositories"`) ||
		!strings.Contains(response.Body.String(), "repository.FullName") ||
		!strings.Contains(response.Body.String(), `id="repository-filter"`) ||
		!strings.Contains(response.Body.String(), `id="branches-panel"`) ||
		!strings.Contains(response.Body.String(), `id="commits-panel"`) ||
		!strings.Contains(response.Body.String(), `id="builds-section"`) ||
		!strings.Contains(response.Body.String(), `id="start-build"`) ||
		!strings.Contains(response.Body.String(), "Build this commit") ||
		!strings.Contains(response.Body.String(), "data.active") ||
		!strings.Contains(response.Body.String(), "is queued and waiting for a worker.") ||
		!strings.Contains(response.Body.String(), "async function enqueueBuild") ||
		!strings.Contains(response.Body.String(), "function updateSelectionURL") ||
		!strings.Contains(response.Body.String(), "'/builds/' + encodeURIComponent(repositoryID)") ||
		!strings.Contains(response.Body.String(), "window.addEventListener('popstate', restoreSelectionFromURL)") ||
		!strings.Contains(response.Body.String(), "async function restoreSelectionFromURL") ||
		!strings.Contains(response.Body.String(), "Show 20 more commits") ||
		!strings.Contains(response.Body.String(), "function selectRepository(repository, updateHistory = true)") ||
		!strings.Contains(response.Body.String(), "navigator.clipboard.writeText(repository.URL)") ||
		!strings.Contains(response.Body.String(), "open.target = '_blank'") ||
		!strings.Contains(response.Body.String(), "open.rel = 'noopener noreferrer'") ||
		strings.Contains(response.Body.String(), "Copied repository URL") ||
		!strings.Contains(response.Body.String(), `src="/assets/app.js"`) ||
		!strings.Contains(sharedScript, "Container setup (image/Dockerfile)") ||
		!strings.Contains(sharedScript, "function stageBrowser") {
		t.Fatalf("index response does not render repositories: %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/repositories", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "acme/tool") {
		t.Fatalf("repositories response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/repositories/repo-1", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "loadBranch") ||
		!strings.Contains(response.Body.String(), "loadBuilds") ||
		!strings.Contains(response.Body.String(), "Container setup (image/Dockerfile)") {
		t.Fatalf("repository page response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/builds/repo-1/branches/main/commits/"+strings.Repeat("a", 40), nil))
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `id="repositories"`) ||
		!strings.Contains(response.Body.String(), "async function restoreSelectionFromURL") {
		t.Fatalf("commit route response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/repositories/repo-1/commits?branch=main", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"message":"first"`) ||
		!strings.Contains(response.Body.String(), `"build_status":{"`+strings.Repeat("a", 40)+`":"succeeded"}`) {
		t.Fatalf("repository commits response = %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/repositories/repo-1/commits?branch=not-a-branch", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("unknown branch response = %d %q, want 404", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/repositories/repo-1/commits/"+strings.Repeat("a", 40)+"/builds", nil))
	var buildResponse struct {
		Active bool `json:"active"`
		Builds []struct {
			Run    build.Run        `json:"run"`
			Stages []build.StageRun `json:"stages"`
		} `json:"builds"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &buildResponse); err != nil {
		t.Fatal(err)
	}
	if response.Code != http.StatusOK || len(buildResponse.Builds) != 1 ||
		buildResponse.Active ||
		buildResponse.Builds[0].Run.Trigger != "manual" ||
		len(buildResponse.Builds[0].Stages) != 1 ||
		len(buildResponse.Builds[0].Stages[0].Phases) != 1 ||
		buildResponse.Builds[0].Stages[0].Phases[0].Name != "container_setup" {
		t.Fatalf("commit builds response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"stages"`) {
		t.Fatalf("run detail response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/builds", strings.NewReader(`{"repository_url":"https://github.com/acme/tool.git","commit":"`+strings.Repeat("a", 40)+`"}`))
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted || len(queue.requests) != 1 {
		t.Fatalf("build response = %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/builds", strings.NewReader(
		`{"repository_url":"https://github.com/acme/tool.git","commit":"`+strings.Repeat("a", 40)+`"}`)))
	if response.Code != http.StatusConflict || len(queue.requests) != 1 {
		t.Fatalf("duplicate build response = %d %q; queued requests=%d, want conflict and one queued request",
			response.Code, response.Body.String(), len(queue.requests))
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet,
		"/api/repositories/repo-1/commits/"+strings.Repeat("a", 40)+"/builds", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"active":true`) {
		t.Fatalf("active commit builds response = %d %q; want active true", response.Code, response.Body.String())
	}
	if len(queue.requests) != 1 || queue.requests[0].Trigger != "web" {
		t.Fatalf("queued requests = %#v", queue.requests)
	}
	for _, path := range []string{"/status", "/api/status", "/reliability", "/api/reliability/settings"} {
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("regular UI route %s status = %d, want 404", path, response.Code)
		}
	}
}

func TestHandlerReturnsEmptyRepositoryArray(t *testing.T) {
	handler := Handler{Store: emptyRepositoryStore{}}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/repositories", nil))

	if response.Code != http.StatusOK || response.Body.String() != "[]\n" {
		t.Fatalf("empty repositories response = %d %q, want 200 []", response.Code, response.Body.String())
	}
}

func TestHandlerRequiresBearerTokenAndExposesHealth(t *testing.T) {
	handler := Handler{Store: testStore{}, AuthToken: "phase-four-token"}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated response = %d, want 401", response.Code)
	}

	response = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	request.Header.Set("Authorization", "Bearer phase-four-token")
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"status":"ok"`) {
		t.Fatalf("health response = %d %q", response.Code, response.Body.String())
	}
}

func (q *testQueue) BlockedBuilds(context.Context) ([]build.BlockedBuild, error) {
	return q.blocked, nil
}

func (q *testQueue) RetryBlockedBuild(_ context.Context, repositoryURL, commit string) (bool, error) {
	for _, item := range q.blocked {
		if item.RepositoryURL == repositoryURL && item.Commit == commit {
			q.retried = append(q.retried, commit)
			return true, nil
		}
	}
	return false, nil
}

func (q *testQueue) DismissBlockedBuild(context.Context, string, string) (bool, error) {
	return false, nil
}

func TestHandlerListsAndRetriesBlockedBuilds(t *testing.T) {
	commit := strings.Repeat("a", 40)
	queue := &testQueue{blocked: []build.BlockedBuild{{RepositoryURL: "repo", Commit: commit, Reason: "refused"}}}
	handler := Handler{Store: testStore{}, Queue: queue}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/builds/blocked", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"reason":"refused"`) {
		t.Fatalf("blocked response = %d %q", response.Code, response.Body.String())
	}

	for body, want := range map[string]int{
		`{"repository_url":"repo","commit":"` + commit + `"}`:  http.StatusAccepted,
		`{"repository_url":"other","commit":"` + commit + `"}`: http.StatusNotFound,
		`{}`: http.StatusBadRequest,
	} {
		response = httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/builds/blocked/retry", strings.NewReader(body)))
		if response.Code != want {
			t.Errorf("retry %s status = %d, want %d", body, response.Code, want)
		}
	}
	if len(queue.retried) != 1 {
		t.Fatalf("retried = %v, want one build", queue.retried)
	}
}

func TestHandlerCancelsQueuedBuilds(t *testing.T) {
	queue := &testQueue{stats: build.QueueStats{Queued: 3, Running: 1}, cancelled: 2}
	handler := Handler{Store: testStore{}, Queue: queue}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/scheduler/cancel", nil))
	if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"jobs":2`) {
		t.Fatalf("cancel response = %d %q", response.Code, response.Body.String())
	}
}

func TestHandlerServesOperationalDashboardAndStats(t *testing.T) {
	reporter := testOperationalReporter{stats: build.OperationalStats{
		Queue: build.QueueStats{Queued: 2, Running: 1},
		Workers: []build.WorkerHealth{{WorkerID: "worker-1", Status: build.WorkerStateUnavailable,
			Detail: "Docker daemon is unavailable", LastSeenAt: time.Unix(1, 0).UTC()}},
		BuildStartsByHour: []build.BuildStartBucket{{Weekday: "Monday", Hour: 10, Count: 3}},
		QueueWaitSamples:  2,
		Components:        []build.ComponentHealth{{Name: build.ComponentControlRepo, URL: "https://git.example.com/acme/control"}},
		Events: []build.Event{{
			Kind: "control_repo_updated", Message: "Control repository updated from old-sha to new-sha",
			CurrentSHA: "old-sha", UpdatedSHA: "new-sha", OccurredAt: time.Unix(1, 0).UTC(),
		}},
	}}
	handler := StatusHandler{Operations: reporter, QueueLimit: 50}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "<h1>Status</h1>") ||
		!strings.Contains(response.Body.String(), `const statusPath = "/api/status"`) {
		t.Fatalf("dashboard response = %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"queued":2`) ||
		!strings.Contains(response.Body.String(), `"queue_limit":50`) ||
		!strings.Contains(response.Body.String(), `"worker_id":"worker-1"`) ||
		!strings.Contains(response.Body.String(), `"detail":"Docker daemon is unavailable"`) ||
		!strings.Contains(response.Body.String(), `"weekday":"Monday"`) ||
		!strings.Contains(response.Body.String(), `"current_sha":"old-sha"`) ||
		!strings.Contains(response.Body.String(), `"diff_url":"https://git.example.com/acme/control/compare/old-sha...new-sha"`) ||
		!strings.Contains(response.Body.String(), `"updated_sha":"new-sha"`) {
		t.Fatalf("status API response = %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	body := response.Body.String()
	if response.Code != http.StatusOK || !strings.Contains(body, `id="events"`) ||
		!strings.Contains(body, "Recent events (last 10)") ||
		!strings.Contains(body, "<h2>Components</h2>") ||
		strings.Index(body, `id="control-repo"`) > strings.Index(body, "<h2>Components</h2>") ||
		!strings.Contains(body, `const controlRepoName = "control_repo"`) ||
		!strings.Contains(body, "stats.components") ||
		!strings.Contains(body, "linkOrText(event.message, event.diff_url)") {
		t.Fatalf("dashboard does not render recent events above the queue: %d %q", response.Code, body)
	}
}

func TestHandlerShowsStatusNavigationWhenEnabled(t *testing.T) {
	handler := Handler{Store: testStore{}, ShowStatus: true}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `href="/status"`) ||
		!strings.Contains(response.Body.String(), `aria-label="Primary navigation"`) ||
		!strings.Contains(response.Body.String(), `<meta name="viewport" content="width=device-width">`) ||
		!strings.Contains(response.Body.String(), `max-width:1250px;margin:2rem auto;padding:0 1rem`) {
		t.Fatalf("UI navigation response = %d %q", response.Code, response.Body.String())
	}
}

func TestStatusPageShowsTheTabBar(t *testing.T) {
	handler := StatusHandler{
		Operations: testOperationalReporter{stats: build.OperationalStats{
			Queue: build.QueueStats{Queued: 3},
		}},
		ShowNavigation: true, ShowReliability: func() bool { return true },
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	body := response.Body.String()
	if response.Code != http.StatusOK ||
		!strings.Contains(body, `fetch(statusPath`) ||
		!strings.Contains(body, `href="/">Builds</a>`) ||
		!strings.Contains(body, `href="/reliability">Reliability</a>`) ||
		!strings.Contains(body, `href="/status" aria-current="page">Status</a>`) ||
		!strings.Contains(body, `max-width:1250px;margin:2rem auto;padding:0 1rem`) ||
		!strings.Contains(body, `<p id="version">Version: `+product.BuildDescription()+`</p>`) {
		t.Fatalf("status page response = %d %q", response.Code, body)
	}
	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusNotFound {
		t.Fatalf("the status handler answered / with %d, want 404", response.Code)
	}
}

func TestStatusHandlerSupportsSeparateAPIAndPageSurfaces(t *testing.T) {
	api := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/api/status" {
			t.Errorf("proxied API path = %q", request.URL.Path)
		}
		if request.Header.Get("Authorization") != "Bearer upstream-token" {
			t.Errorf("proxied authorization = %q", request.Header.Get("Authorization"))
		}
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"queue":{"queued":4}}`))
	}))
	defer api.Close()

	ui := StatusHandler{
		Surface: StatusPage, AuthToken: "local-token",
		UpstreamURL:   api.URL + "/api/status",
		UpstreamToken: "upstream-token",
	}
	response := httptest.NewRecorder()
	ui.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "<h1>Status</h1>") {
		t.Fatalf("UI-only page response = %d %q", response.Code, response.Body.String())
	}
	response = httptest.NewRecorder()
	ui.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated proxied status API status = %d, want 401", response.Code)
	}
	response = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodGet, "/api/status", nil)
	request.Header.Set("Authorization", "Bearer local-token")
	ui.ServeHTTP(response, request)
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" ||
		!strings.Contains(response.Body.String(), `"queued":4`) {
		t.Fatalf("proxied status API response = %d %q", response.Code, response.Body.String())
	}

	apiOnly := StatusHandler{Surface: StatusAPI, Operations: testOperationalReporter{}}
	response = httptest.NewRecorder()
	apiOnly.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/status", nil))
	if response.Code != http.StatusUnauthorized && response.Code != http.StatusNotFound {
		t.Fatalf("API-only page status = %d, want no page", response.Code)
	}
	response = httptest.NewRecorder()
	apiOnly.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("API-only status API status = %d, want 200", response.Code)
	}
}

func TestHandlerServesOpenAPIAndAPIDocs(t *testing.T) {
	handler := Handler{Store: testStore{}}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
	if response.Code != http.StatusOK || response.Header().Get("Content-Type") != "application/json" {
		t.Fatalf("openapi response = %d %q", response.Code, response.Header().Get("Content-Type"))
	}
	var spec struct {
		Paths map[string]map[string]json.RawMessage `json:"paths"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &spec); err != nil {
		t.Fatalf("openapi is not valid JSON: %v", err)
	}
	for path, method := range map[string]string{
		"/api/repositories":                                        "get",
		"/api/repositories/{repositoryId}":                         "get",
		"/api/repositories/{repositoryId}/commits":                 "get",
		"/api/repositories/{repositoryId}/commits/{commit}/builds": "get",
		"/api/runs":                       "get",
		"/api/runs/{runId}":               "get",
		"/api/builds":                     "post",
		"/api/release-tags":               "get",
		"/api/status":                     "get",
		"/api/activity":                   "get",
		"/api/scheduler/cancel":           "post",
		"/api/reliability/settings":       "get",
		"/api/reliability/build-failures": "get",
		"/api/reliability/infrastructure": "get",
	} {
		if _, ok := spec.Paths[path][method]; !ok {
			t.Errorf("openapi is missing %s %s", method, path)
		}
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/docs", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "/api/openapi.json") {
		t.Fatalf("docs response = %d", response.Code)
	}
	if !strings.Contains(response.Body.String(), `href="/api/docs" aria-current="page"`) {
		t.Fatal("docs page should mark the API tab current")
	}

	protected := Handler{Store: testStore{}, AuthToken: "secret"}
	response = httptest.NewRecorder()
	protected.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/openapi.json", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated openapi status = %d", response.Code)
	}
}

func TestPagesShareLayoutSoTabSwitchesDoNotJump(t *testing.T) {
	for name, page := range map[string]string{
		"builds": indexPage, "repository": repositoryPage, "api": apiDocsPage, "run": runPage, "packages": packagesPage,
		"credentials": credentialsPage, "setup": setupPage, "activity": activityPage,
	} {
		if strings.Contains(page, "max-width:1") || strings.Contains(page, "margin:2rem auto") {
			t.Errorf("%s page sets its own body width; use the shared layout in writeNavigation", name)
		}
	}
	for _, path := range []string{"/", "/api/docs", "/runs/run-1", "/packages", "/credentials", "/reliability", "/reliability/infrastructure"} {
		response := httptest.NewRecorder()
		Handler{Store: testStore{}, Packages: packagestore.Local{Root: t.TempDir()}, Credentials: fakeCredentials{},
			Reliability: fakeReliability{}}.ServeHTTP(response,
			httptest.NewRequest(http.MethodGet, path, nil))
		if !strings.Contains(response.Body.String(), "body{max-width:1250px") {
			t.Errorf("%s does not include the shared layout", path)
		}
	}
	response := httptest.NewRecorder()
	serveStatusPage(response, navigationTabs{status: true}, nil)
	body := response.Body.String()
	if strings.Count(body, "max-width:1250px") != 1 {
		t.Error("status page should get its width only from the shared layout")
	}
}

func TestTabsAreInOneOrderOnEveryServer(t *testing.T) {
	tabs := func(shown navigationTabs) string {
		response := httptest.NewRecorder()
		writeNavigation(response, "", shown)
		var labels []string
		for _, link := range strings.Split(response.Body.String(), "</a>") {
			if _, label, found := strings.Cut(link, `<a href="`); found {
				labels = append(labels, label[strings.LastIndex(label, ">")+1:])
			}
		}
		return strings.Join(labels, " ")
	}
	for want, shown := range map[string]navigationTabs{
		"Builds Packages Status Activity Credentials Reliability API": {status: true, credentials: true, reliability: true},
		"Builds Packages API": {},
		"Status Activity":     {status: true, credentials: true, reliability: true, statusOnly: true},
	} {
		if got := tabs(shown); got != want {
			t.Errorf("tabs = %s, want %s", got, want)
		}
	}
}

func TestOnlyPagesThatShowBuildsOfferTheirStyles(t *testing.T) {
	pages := Handler{Store: testStore{}, Packages: packagestore.Local{Root: t.TempDir()}, Credentials: fakeCredentials{}}
	for path, want := range map[string]bool{
		"/": true, "/runs/run-1": true, "/packages": false, "/credentials": false, "/api/docs": false, "/repositories/one": false,
	} {
		response := httptest.NewRecorder()
		pages.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || strings.Contains(response.Body.String(), `id="build-style"`) != want {
			t.Errorf("%s (%d): offers the build styles = %v, want %v", path, response.Code, !want, want)
		}
	}
}

func TestEveryPageSaysWhenTheServerIsInLocalMode(t *testing.T) {
	const label = `class="serve-mode"`
	get := func(handler http.Handler, path string) string {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response.Body.String()
	}
	for _, local := range []bool{true, false} {
		var lines []string
		if local {
			lines = []string{"Read from <C:/control> 100%d."}
		}
		pages := Handler{Store: testStore{}, Packages: packagestore.Local{Root: t.TempDir()}, Local: local}
		status := StatusHandler{LocalMode: lines}
		for path, handler := range map[string]http.Handler{
			"/": pages, "/packages": pages, "/api/docs": pages, StatusPath: status, ActivityPath: status,
			"/setup-page": SetupHandler{Local: local},
		} {
			if strings.Contains(get(handler, path), label) != local {
				t.Errorf("%s: labeled as local = %v, want %v", path, !local, local)
			}
		}
		if strings.Contains(get(status, StatusPath), "Read from &lt;C:/control&gt; 100%d.") != local {
			t.Errorf("local = %v: the status page does not match", local)
		}
	}
}

func TestHandlerServesStageLogs(t *testing.T) {
	handler := Handler{Store: testStore{}, AuthToken: "secret"}
	get := func(path, token string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, path, nil)
		if token != "" {
			request.Header.Set("Authorization", "Bearer "+token)
		}
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	response := get("/api/runs/run-1/stages/build/logs", "secret")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"stage_run":"compiled"`) {
		t.Fatalf("stage logs = %d %s", response.Code, response.Body.String())
	}
	if !strings.Contains(response.Body.String(), `"next":{"stage_run":3}`) {
		t.Fatalf("stage logs do not say where live output goes on: %s", response.Body.String())
	}
	response = get("/api/runs/run-1/stages/build/logs?phase=stage_run&after=3", "secret")
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `{"next":4,"text":"run-1/build/stage_run after 3"}`) {
		t.Fatalf("live logs = %d %s", response.Code, response.Body.String())
	}
	for _, after := range []string{"", "x", "-1"} {
		if response := get("/api/runs/run-1/stages/build/logs?phase=stage_run&after="+after, "secret"); response.Code != http.StatusBadRequest {
			t.Errorf("after=%q status = %d, want 400", after, response.Code)
		}
	}
	if response := get("/api/runs/run-1/stages/missing/logs", "secret"); response.Code != http.StatusNotFound {
		t.Fatalf("unknown stage status = %d, want 404", response.Code)
	}
	if response := get("/api/runs/run-1/stages/build/logs", ""); response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated status = %d, want 401", response.Code)
	}
}

func TestCommitBuildsLinkToTheCommitSource(t *testing.T) {
	sha := strings.Repeat("a", 40)
	response := httptest.NewRecorder()
	Handler{Store: testStore{}}.ServeHTTP(response,
		httptest.NewRequest(http.MethodGet, "/api/repositories/repo-1/commits/"+sha+"/builds", nil))
	want := `"commit_url":"https://github.com/acme/tool/commit/` + sha + `"`
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
		t.Fatalf("builds = %d %s; want %s", response.Code, response.Body.String(), want)
	}
}

func TestWhereStagesRanIsShownUnlessHidden(t *testing.T) {
	for _, hidden := range []bool{false, true} {
		for _, path := range []string{"/api/runs/run-1", "/api/repositories/repo-1/commits/" + strings.Repeat("a", 40) + "/builds"} {
			response := httptest.NewRecorder()
			Handler{Store: testStore{}, HideInfrastructure: hidden}.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
			body := response.Body.String()
			if response.Code != http.StatusOK || !strings.Contains(body, `"Name":"build"`) ||
				strings.Contains(body, `"machine":"node-7"`) == hidden || strings.Contains(body, `"Host"`) == hidden {
				t.Errorf("hidden %v: %s = %d %s", hidden, path, response.Code, body)
			}
		}
	}
}

func TestRunDetailListsPackagesAndSourceLinks(t *testing.T) {
	response := httptest.NewRecorder()
	Handler{Store: testStore{}}.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil))
	var detail struct {
		Repository *runRepository `json:"repository"`
		CommitURL  string         `json:"commit_url"`
		Inbox      []packageUse   `json:"inbox"`
		Outbox     []packageUse   `json:"outbox"`

		Unpublished []unpublishedPackage `json:"unpublished"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &detail); err != nil {
		t.Fatalf("run detail = %d %s: %v", response.Code, response.Body.String(), err)
	}
	if detail.Repository == nil || detail.Repository.FullName != "acme/tool" ||
		detail.CommitURL != "https://github.com/acme/tool/commit/"+strings.Repeat("a", 40) {
		t.Fatalf("repository = %+v, commit URL = %q", detail.Repository, detail.CommitURL)
	}
	if len(detail.Inbox) != 1 || len(detail.Outbox) != 1 {
		t.Fatalf("inbox = %+v, outbox = %+v", detail.Inbox, detail.Outbox)
	}
	if len(detail.Unpublished) != 1 || detail.Unpublished[0] != (unpublishedPackage{Name: "acme/docs", Profile: "preprod"}) {
		t.Fatalf("unpublished = %+v, want only the declared package that was not published", detail.Unpublished)
	}
	consumed := detail.Inbox[0]
	if consumed.Alias != "lib" || !consumed.ProducerExists ||
		consumed.Version != strings.Repeat("c", 12)+"-"+strings.Repeat("d", 12)+"-preprod" || consumed.Profile != "preprod" ||
		consumed.CommitURL != "https://github.com/acme/lib/commit/"+strings.Repeat("c", 40) {
		t.Fatalf("consumed package = %+v", consumed)
	}
}

func TestHandlerServesBuildPageAndSharedAssets(t *testing.T) {
	handler := Handler{Store: testStore{}}
	for path, want := range map[string]string{
		"/runs/run-1":     "showBuilds(container, [build], false)",
		"/assets/app.js":  "function buildCard(",
		"/assets/app.css": ".package-list",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), want) {
			t.Errorf("%s = %d, want it to contain %q", path, response.Code, want)
		}
	}
}

func TestPolledCommitListShowsQueuedBuilds(t *testing.T) {
	sha := strings.Repeat("a", 40)
	queue := &testQueue{requests: []build.TriggerRequest{
		{RepositoryURL: "https://github.com/acme/tool.git", Commit: sha}}}
	response := httptest.NewRecorder()
	Handler{Store: testStore{}, Git: testRepositoryGit{}, Queue: queue}.ServeHTTP(response,
		httptest.NewRequest(http.MethodGet, "/api/repositories/repo-1/commits?branch=main", nil))
	if response.Code != http.StatusOK || response.Header().Get("ETag") == "" ||
		!strings.Contains(response.Body.String(), `"`+sha+`":"queued"`) {
		t.Fatalf("commits = %d %v %s", response.Code, response.Header(), response.Body.String())
	}
}

func TestBuildRequestCarriesARebuildReason(t *testing.T) {
	commit := strings.Repeat("a", 40)
	post := func(queue *testQueue, reason string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		Handler{Store: testStore{}, Queue: queue}.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/builds",
			strings.NewReader(`{"repository_url":"https://github.com/acme/tool.git","commit":"`+commit+`","rebuild_reason":`+reason+`}`)))
		return response
	}
	queue := &testQueue{}
	if response := post(queue, `"  base image patched "`); response.Code != http.StatusAccepted {
		t.Fatalf("rebuild response = %d %q", response.Code, response.Body.String())
	}
	if len(queue.requests) != 1 || queue.requests[0].RebuildReason != "base image patched" {
		t.Fatalf("queued %+v, want the trimmed reason", queue.requests)
	}
	for _, reason := range []string{`""`, `"  "`, `"two\nlines"`} {
		queue := &testQueue{}
		if response := post(queue, reason); response.Code != http.StatusBadRequest || len(queue.requests) != 0 {
			t.Errorf("reason %s: response %d, queued %d; want it refused", reason, response.Code, len(queue.requests))
		}
	}
}

func TestRefreshingARepository(t *testing.T) {
	handler := Handler{Store: testStore{}, Git: testRepositoryGit{}}
	for path, want := range map[string]int{
		"/api/repositories/repo-1/refresh":  http.StatusOK,
		"/api/repositories/unknown/refresh": http.StatusNotFound,
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, path, nil))
		if response.Code != want || want == http.StatusOK && !strings.Contains(response.Body.String(), "fetched") {
			t.Errorf("%s = %d: %s", path, response.Code, response.Body)
		}
	}
}
