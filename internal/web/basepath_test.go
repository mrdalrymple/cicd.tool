package web

import (
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"app/internal/packagestore"
)

// A root-relative URL in a page or script that lacks the base path.
var unprefixedURL = regexp.MustCompile(`(?:href=|assign\()["']/["']|["']/(?:api|assets|runs|packages|reliability|credentials|status|repositories)\b`)

func TestPagesUnderABasePathLinkOnlyBelowIt(t *testing.T) {
	const base = "/cicd"
	pages := StripBasePath(base, Handler{
		Store: testStore{}, BasePath: base, ShowStatus: true, Packages: packagestore.Local{Root: t.TempDir()},
		Credentials: fakeCredentials{}, ShowReliability: func() bool { return true },
	})
	status := StripBasePath(base, StatusHandler{BasePath: base, ShowNavigation: true, ShowCredentials: true})
	setup := StripBasePath(base, SetupHandler{Setup: &fakeSetup{}, BasePath: base})
	for _, test := range []struct {
		handler http.Handler
		path    string
	}{
		{pages, ""}, {pages, "/"}, {pages, "/builds/repo-1"}, {pages, "/runs/run-1"}, {pages, "/repositories/repo-1"},
		{pages, "/packages"}, {pages, "/credentials"}, {pages, "/api/docs"}, {pages, "/assets/app.js"},
		{status, "/status"}, {setup, "/"},
	} {
		response := httptest.NewRecorder()
		test.handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, base+test.path, nil))
		body := response.Body.String()
		if response.Code != http.StatusOK || !strings.Contains(body, base+"/") || strings.Contains(body, basePathPlaceholder) {
			t.Errorf("GET %s%s = %d; want a page with links under %s", base, test.path, response.Code, base)
		}
		// pagePath compares paths that no longer have the base path.
		body = strings.ReplaceAll(body, "pagePath() === '/reliability", "")
		if found := unprefixedURL.FindString(body); found != "" {
			t.Errorf("GET %s%s has a URL outside %s: %s", base, test.path, base, found)
		}
	}
}

func TestStripBasePath(t *testing.T) {
	handler := StripBasePath("/cicd", http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		_, _ = writer.Write([]byte(request.URL.EscapedPath()))
	}))
	for path, want := range map[string]string{
		"/cicd": "/", "/cicd/": "/", "/cicd/status": "/status", "/cicd/builds/a%2Fb": "/builds/a%2Fb",
		"/healthz": "/healthz", "/cicd-other": "/cicd-other",
	} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Body.String() != want {
			t.Errorf("%s reached the server as %s, want %s", path, response.Body.String(), want)
		}
	}
}

func TestPagesAtTheRootHaveNoPlaceholder(t *testing.T) {
	response := httptest.NewRecorder()
	Handler{Store: testStore{}}.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if body := response.Body.String(); strings.Contains(body, basePathPlaceholder) || !strings.Contains(body, `src="/assets/app.js"`) {
		t.Error("the Builds page at the root does not load /assets/app.js")
	}
}
