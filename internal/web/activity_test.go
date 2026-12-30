package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"app/internal/activity"
)

type fakeActivity struct{ queries []activity.Query }

func (f *fakeActivity) Activity(_ context.Context, query activity.Query) (activity.Page, error) {
	f.queries = append(f.queries, query)
	return activity.Page{Events: []activity.Event{{ID: 7, Message: "Cloning."}}, Next: 7}, nil
}

func request(handler http.Handler, path, token string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(http.MethodGet, path, nil)
	if token != "" {
		request.Header.Set("Authorization", "Bearer "+token)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestActivityOnEveryStatusSurface(t *testing.T) {
	reader := &fakeActivity{}
	both := StatusHandler{Activity: reader, AuthToken: "secret", ShowNavigation: true, BasePath: "/app"}
	api := StatusHandler{Surface: StatusAPI, Activity: reader, AuthToken: "secret"}
	upstream := httptest.NewServer(api)
	defer upstream.Close()
	page := StatusHandler{Surface: StatusPage, AuthToken: "local", UpstreamURL: upstream.URL + StatusAPIPath, UpstreamToken: "secret"}

	// The page asks for the token, so it opens without one; its data does not.
	body := request(both, ActivityPath, "").Body.String()
	for _, want := range []string{`href="/app/activity" aria-current="page"`, `href="/app/">Builds`, "body{max-width:1250px", "linked = true", "'/app/api/activity'"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}
	body = request(page, ActivityPath, "").Body.String()
	if !strings.Contains(body, `href="/status">Status`) || strings.Contains(body, "Builds</a>") || !strings.Contains(body, "linked = false") {
		t.Error("the page of a server with nothing else should link only to Status")
	}
	if body := request(page, StatusPath, "").Body.String(); !strings.Contains(body, `href="/activity">Activity`) {
		t.Error("the Status page does not link to the Activity page")
	}
	if code := request(api, ActivityPath, "secret").Code; code != http.StatusNotFound {
		t.Errorf("an API-only server answered the page with %d", code)
	}
	for _, test := range []struct {
		handler http.Handler
		token   string
	}{{both, "secret"}, {api, "secret"}, {page, "local"}} {
		const path = ActivityAPIPath + "?after=3&component=git&instance=web&repository=acme%2Ftool&problems=1&limit=10"
		if code := request(test.handler, path, "").Code; code != http.StatusUnauthorized {
			t.Errorf("without a token = %d", code)
		}
		reader.queries = nil
		response := request(test.handler, path, test.token)
		if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `"message":"Cloning."`) {
			t.Errorf("activity = %d %s", response.Code, response.Body)
		}
		want := activity.Query{After: 3, Component: "git", Instance: "web", Repository: "acme/tool", Problems: true, Limit: 10}
		if len(reader.queries) != 1 || reader.queries[0] != want {
			t.Errorf("queries = %+v, want %+v", reader.queries, want)
		}
	}
	setup := SetupHandler{Status: both}
	if response := request(setup, ActivityPath, ""); !strings.Contains(response.Body.String(), "<h1>Activity</h1>") {
		t.Errorf("before the setup, the page is %d %.200s", response.Code, response.Body)
	}
}

var runningNow = activity.Now{Queued: 2, Running: []activity.Event{{Repository: "https://github.com/acme/tool", Commit: "abc", Message: "Building."}}}

func (f *fakeActivity) Running(context.Context, time.Time) (activity.Now, error) {
	return runningNow, nil
}

func (s someActivity) Running(context.Context, time.Time) (activity.Now, error) {
	return activity.Now{Running: []activity.Event{}}, nil
}

func TestActivityAnswersWithWhatIsRunning(t *testing.T) {
	handler := StatusHandler{Activity: &fakeActivity{}}
	for _, query := range []string{"", "?after=3&component=git"} {
		body := request(handler, ActivityAPIPath+query, "").Body.String()
		for _, want := range []string{`"queued":2`, `"message":"Building.","commit_url":"https://github.com/acme/tool/commit/abc"`} {
			if !strings.Contains(body, want) {
				t.Errorf("%q: %s lacks %s", query, body, want)
			}
		}
	}
	if body := request(handler, ActivityAPIPath+"?before=3", "").Body.String(); strings.Contains(body, `"now"`) {
		t.Errorf("older events came with what is running: %s", body)
	}
}

type fakeLinks struct{ err error }

func (f fakeLinks) CommitURL(repositoryURL, sha string) (string, error) {
	return repositoryURL + "/commit/" + sha, f.err
}

func (f fakeLinks) DiffURL(repositoryURL, from, to string) (string, error) {
	return repositoryURL + "/diff/" + from + "/" + to, f.err
}

func (f fakeLinks) DefinitionURL(_ context.Context, repositoryURL string) (string, error) {
	return "https://host/control#" + repositoryURL, f.err
}

type someActivity []activity.Event

func (s someActivity) Activity(context.Context, activity.Query) (activity.Page, error) {
	return activity.Page{Events: s, Next: 3}, nil
}

func TestActivityLinks(t *testing.T) {
	events := someActivity{
		{ID: 1, Repository: "https://github.com/acme/tool", Commit: "abc", Previous: "old", Message: "Push."},
		{ID: 2, Repository: "https://github.com/acme/tool", Message: "Cloning."},
		{ID: 3, Message: "Started."},
	}
	for name, test := range map[string]struct {
		links ActivityLinks
		want  []string
		count int // of definition links
	}{
		"control repo": {fakeLinks{}, []string{`"commit_url":"https://github.com/acme/tool/commit/abc"`,
			`"definition_url":"https://host/control#https://github.com/acme/tool"`, `"next":3`,
			`"diff_url":"https://github.com/acme/tool/diff/old/abc"`}, 2},
		"none":       {nil, []string{`"commit_url":"https://github.com/acme/tool/commit/abc"`, `"diff_url":"https://github.com/acme/tool/compare/old...abc"`}, 0},
		"unreadable": {fakeLinks{errors.New("bad YAML")}, []string{`"link_error":"bad YAML"`, `"message":"Push."`}, 2},
	} {
		body := request(StatusHandler{Activity: events, Links: test.links}, ActivityAPIPath, "").Body.String()
		for _, want := range test.want {
			if !strings.Contains(body, want) {
				t.Errorf("%s: %s lacks %s", name, body, want)
			}
		}
		if got := strings.Count(body, `"definition_url"`); got != test.count || strings.Count(body, `"commit_url"`) != 1 {
			t.Errorf("%s: %s", name, body)
		}
	}
}

func TestActivityQueries(t *testing.T) {
	handler := StatusHandler{Activity: &fakeActivity{}}
	for query, want := range map[string]int{
		"": 200, "?limit=1000": 200, "?limit=0": 400, "?limit=1001": 400, "?limit=x": 400,
		"?after=0": 400, "?before=-1": 400, "?after=1&before=2": 400,
	} {
		if response := request(handler, ActivityAPIPath+query, ""); response.Code != want {
			t.Errorf("%q = %s, want %d", query, fmt.Sprint(response.Code, " ", response.Body), want)
		}
	}
}
