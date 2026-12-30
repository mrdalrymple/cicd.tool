package web

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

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
