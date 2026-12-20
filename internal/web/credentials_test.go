package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app/internal/packagestore"
	"time"
)

type fakeCredentials struct {
	err error
}

func (f fakeCredentials) CredentialInfo(context.Context) ([]CredentialInfo, error) {
	if f.err != nil {
		return nil, f.err
	}
	used := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	return []CredentialInfo{{
		Store: "team", StoreType: "builtin", Use: "pipelines", Name: "artifactory", Type: "basic", LastUsed: &used,
		Fields: []CredentialField{
			{Field: "username", Reference: "artifactory/username", Env: "ARTIFACTORY_USERNAME", State: CredentialSet},
			{Field: "password", Reference: "artifactory/password", Env: "ARTIFACTORY_PASSWORD", State: CredentialNotSet},
		},
	}}, nil
}

func (fakeCredentials) CredentialEvents(context.Context, int) ([]CredentialEvent, error) {
	return []CredentialEvent{{
		OccurredAt: time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC), Credential: "team/artifactory",
		Consumer: "repo acme/tool", Outcome: "denied", Detail: "not allowed",
	}}, nil
}

func TestCredentialsAPIListsDefinitionsAndEvents(t *testing.T) {
	handler := Handler{Store: testStore{}, Credentials: fakeCredentials{}}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
	body := response.Body.String()
	if response.Code != http.StatusOK {
		t.Fatalf("status = %d %s", response.Code, body)
	}
	for _, want := range []string{`"name":"artifactory"`, `"state":"not set"`, `"env":"ARTIFACTORY_PASSWORD"`, `"outcome":"denied"`} {
		if !strings.Contains(body, want) {
			t.Errorf("response lacks %s: %s", want, body)
		}
	}
}

// The packages server is a separate handler from the UI, but the tab bar must
// not lose a tab when the user moves between them.
func TestTabBarKeepsTheCredentialsTabOnAServerThatOnlyLinksToIt(t *testing.T) {
	handler := Handler{Store: testStore{}, Packages: packagestore.Local{Root: t.TempDir()}, ShowCredentials: true}
	for _, path := range []string{"/", "/packages", "/api/docs"} {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if !strings.Contains(response.Body.String(), `href="/credentials"`) {
			t.Errorf("%s lacks the credentials tab", path)
		}
	}
	// The tab is only a link: this server still has no credentials page.
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
	if response.Code != http.StatusNotFound {
		t.Errorf("/api/credentials = %d, want 404 without a credentials source", response.Code)
	}
}

func TestCredentialsPageAndTabAppearOnlyWhereServed(t *testing.T) {
	served := httptest.NewRecorder()
	Handler{Store: testStore{}, Credentials: fakeCredentials{}}.ServeHTTP(served,
		httptest.NewRequest(http.MethodGet, "/credentials", nil))
	if served.Code != http.StatusOK || !strings.Contains(served.Body.String(), `href="/credentials" aria-current="page"`) {
		t.Fatalf("credentials page = %d, want a page with its tab current", served.Code)
	}
	for _, path := range []string{"/credentials", "/api/credentials"} {
		response := httptest.NewRecorder()
		Handler{Store: testStore{}}.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusNotFound {
			t.Errorf("%s without credential access = %d, want 404", path, response.Code)
		}
	}
	other := httptest.NewRecorder()
	Handler{Store: testStore{}, Credentials: fakeCredentials{}}.ServeHTTP(other, httptest.NewRequest(http.MethodGet, "/", nil))
	if !strings.Contains(other.Body.String(), `href="/credentials"`) {
		t.Error("builds page lacks the credentials tab on a server that serves it")
	}
	bare := httptest.NewRecorder()
	Handler{Store: testStore{}}.ServeHTTP(bare, httptest.NewRequest(http.MethodGet, "/", nil))
	if strings.Contains(bare.Body.String(), `href="/credentials"`) {
		t.Error("builds page links a credentials page this server does not have")
	}
}

func TestCredentialsAPIRequiresAuthAndReportsFailures(t *testing.T) {
	protected := Handler{Store: testStore{}, Credentials: fakeCredentials{}, AuthToken: "secret"}
	response := httptest.NewRecorder()
	protected.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
	if response.Code != http.StatusUnauthorized {
		t.Errorf("unauthenticated status = %d, want 401", response.Code)
	}
	failing := Handler{Store: testStore{}, Credentials: fakeCredentials{err: errors.New("control repo is unreadable")}}
	response = httptest.NewRecorder()
	failing.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/credentials", nil))
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "unreadable") {
		t.Errorf("failure = %d %q, want 500 with the reason", response.Code, response.Body.String())
	}
}
