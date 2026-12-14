package web

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type brokenLinks struct{}

func (brokenLinks) CommitURL(string, string) (string, error) {
	return "", errors.New("parse control repo registry: bad source_links")
}

// A mistake in the control repo must not hide the builds needed to find it.
func TestBuildViewsSurviveBrokenLinkConfiguration(t *testing.T) {
	handler := Handler{Store: testStore{}, Links: brokenLinks{}}
	for _, path := range []string{
		"/api/runs/run-1",
		"/api/repositories/repo-1/commits/" + strings.Repeat("a", 40) + "/builds",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK ||
			!strings.Contains(response.Body.String(), `"commit_url":""`) ||
			!strings.Contains(response.Body.String(), "bad source_links") {
			t.Errorf("%s = %d %s; want the build, no link, and the reason", path, response.Code, response.Body.String())
		}
	}
}
