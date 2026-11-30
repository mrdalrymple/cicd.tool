package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"cicd/internal/build"
)

type testStore struct{}

func (testStore) Repositories(context.Context) ([]build.Repository, error) {
	return []build.Repository{{ID: "repo-1", URL: "https://github.com/acme/tool.git", FullName: "acme/tool"}}, nil
}

func (testStore) Runs(context.Context, string) ([]build.Run, error) {
	return []build.Run{{ID: "run-1", Repository: "repo-1", Commit: strings.Repeat("a", 40), Status: "succeeded", StartedAt: time.Unix(1, 0).UTC()}}, nil
}

func (testStore) Stages(context.Context, string) ([]build.StageRun, error) {
	return []build.StageRun{{RunID: "run-1", Name: "build", Status: "succeeded"}}, nil
}

type testQueue struct {
	requests  []build.TriggerRequest
	stats     build.QueueStats
	cancelled int
}

func (q *testQueue) EnqueueBuild(_ context.Context, request build.TriggerRequest, _ int) (bool, error) {
	q.requests = append(q.requests, request)
	return true, nil
}

func (q *testQueue) BuildQueueStats(context.Context) (build.QueueStats, error) {
	return q.stats, nil
}

func (q *testQueue) CancelBuilds(context.Context) (int, error) {
	return q.cancelled, nil
}

func TestHandlerExposesRepositoryRunAndQueuedBuildRoutes(t *testing.T) {
	queue := &testQueue{}
	handler := Handler{Store: testStore{}, Queue: queue}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `id="repositories"`) ||
		!strings.Contains(response.Body.String(), "repository.FullName") {
		t.Fatalf("index response does not render repositories: %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/repositories", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "acme/tool") {
		t.Fatalf("repositories response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"stages"`) {
		t.Fatalf("run detail response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	request := httptest.NewRequest(http.MethodPost, "/api/builds", strings.NewReader(`{"repository_url":"https://github.com/acme/tool.git","commit":"`+strings.Repeat("a", 40)+`"}`))
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusAccepted {
		t.Fatalf("build response = %d %q", response.Code, response.Body.String())
	}
	if len(queue.requests) != 1 || queue.requests[0].Trigger != "web" {
		t.Fatalf("queued requests = %#v", queue.requests)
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

func TestHandlerExposesDatabaseQueueStatsAndCancellation(t *testing.T) {
	queue := &testQueue{stats: build.QueueStats{Queued: 3, Running: 1}, cancelled: 2}
	handler := Handler{Store: testStore{}, Queue: queue}

	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/status", nil))
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"queued":3`) ||
		!strings.Contains(response.Body.String(), `"running":1`) {
		t.Fatalf("status response = %d %q", response.Code, response.Body.String())
	}

	response = httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, "/api/scheduler/cancel", nil))
	if response.Code != http.StatusAccepted || !strings.Contains(response.Body.String(), `"jobs":2`) {
		t.Fatalf("cancel response = %d %q", response.Code, response.Body.String())
	}
}
