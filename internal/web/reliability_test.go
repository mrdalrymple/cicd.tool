package web

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app/internal/build"
	"app/internal/localdata"
)

type fakeReliability struct {
	filters *[]localdata.ReliabilityFilter
}

func (f fakeReliability) BuildFailures(_ context.Context, filter localdata.ReliabilityFilter) ([]localdata.StepFailures, error) {
	if f.filters != nil {
		*f.filters = append(*f.filters, filter)
	}
	return []localdata.StepFailures{
		{Repository: "https://example.com/acme/tool", Stage: "test", StepKey: "k", StepCommand: "npm test",
			Kind: build.FailureBuild, Failures: 3, PassedOnRetry: 2, Runs: 40, LastRunID: "run-1"},
		{Repository: "https://example.com/acme/tool", Stage: "test", Kind: build.FailureKilled, Failures: 1,
			LastRunID: "gone"},
	}, nil
}

func (f fakeReliability) Infrastructure(context.Context, localdata.ReliabilityFilter) (localdata.InfrastructureReport, error) {
	return localdata.InfrastructureReport{Runs: 50, Failures: []localdata.InfrastructureFailures{
		{Stage: "build", Phase: "container_setup", Failures: 2, Repositories: 1, LastRunID: "run-1"}}}, nil
}

func (fakeReliability) OldestReliabilityDay(context.Context) (string, error) {
	return "2026-07-01", nil
}

func TestReliabilityAPIFiltersAndLinksTheLatestRun(t *testing.T) {
	var filters []localdata.ReliabilityFilter
	handler := Handler{Store: testStore{}, Reliability: fakeReliability{filters: &filters},
		ReliabilitySettings: func() ReliabilityState {
			return ReliabilityState{Enabled: false, EnabledSource: "control repo", RetentionDays: 90, RetentionSource: "config.yaml"}
		}}
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}

	response := get("/api/reliability/build-failures?repository=https://example.com/acme/tool&since=2026-12-01&kind=build")
	var body struct {
		Since string `json:"since"`
		Steps []struct {
			Kind    string `json:"kind"`
			LastRun struct {
				ID     string `json:"id"`
				Exists bool   `json:"exists"`
			} `json:"last_run"`
		} `json:"steps"`
	}
	if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != http.StatusOK {
		t.Fatalf("build failures = %d %q", response.Code, response.Body.String())
	}
	if len(body.Steps) != 1 || body.Steps[0].Kind != build.FailureBuild || !body.Steps[0].LastRun.Exists ||
		body.Since != "2026-12-01" || len(filters) != 1 || filters[0].Repository != "https://example.com/acme/tool" ||
		filters[0].Until == "" {
		t.Fatalf("body = %+v, filters = %+v; want the build failure, its run, and the filter passed on", body, filters)
	}

	for _, bad := range []string{"?since=yesterday", "?kind=infrastructure", "?since=2026-12-02&until=2026-12-01"} {
		if response := get("/api/reliability/build-failures" + bad); response.Code != http.StatusBadRequest {
			t.Errorf("%s = %d, want 400", bad, response.Code)
		}
	}
	if response := get("/api/reliability/infrastructure"); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), `"runs":50`) || !strings.Contains(response.Body.String(), `"container_setup"`) {
		t.Fatalf("infrastructure = %d %q", response.Code, response.Body.String())
	}
	if response := get("/api/reliability/settings"); !strings.Contains(response.Body.String(), `"enabled":false`) ||
		!strings.Contains(response.Body.String(), `"oldest_day":"2026-07-01"`) {
		t.Fatalf("settings = %q", response.Body.String())
	}
	if response := get("/reliability/infrastructure"); response.Code != http.StatusOK ||
		!strings.Contains(response.Body.String(), "Infrastructure failures") {
		t.Fatalf("page = %d", response.Code)
	}
}

func TestTheReliabilityTabFollowsTheSwitch(t *testing.T) {
	on := true
	handler := Handler{Store: testStore{}, ShowReliability: func() bool { return on }}
	page := func() string {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
		return response.Body.String()
	}
	if !strings.Contains(page(), `href="/reliability">Reliability</a>`) {
		t.Fatal("the tab is missing while the summary is on")
	}
	on = false
	if strings.Contains(page(), `href="/reliability"`) {
		t.Fatal("the tab is shown while the summary is off")
	}
}
