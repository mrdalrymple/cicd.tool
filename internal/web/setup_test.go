package web

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

type fakeSetup struct {
	submitted []string
	err       error
}

func (f *fakeSetup) Submit(_ context.Context, url, code string) error {
	f.submitted = append(f.submitted, url+" "+code)
	return f.err
}

func TestSetupHandlerServesOnlyTheSetupPageAndHealth(t *testing.T) {
	handler := SetupHandler{Setup: &fakeSetup{}, Status: StatusHandler{ShowNavigation: true}}
	get := func(path string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		return response
	}
	for _, path := range []string{"/", "/packages", "/builds/x/branches/main"} {
		response := get(path)
		body := response.Body.String()
		if response.Code != http.StatusOK || !strings.Contains(body, "Not configured yet") ||
			!strings.Contains(body, "body{max-width:1250px") || !strings.Contains(body, `href="/status">Status</a>`) {
			t.Fatalf("GET %s = %d %q", path, response.Code, body)
		}
	}
	if response := get("/healthz"); response.Code != http.StatusOK {
		t.Fatalf("/healthz = %d", response.Code)
	}
	if response := get(SetupPath); response.Code != http.StatusOK {
		t.Fatalf("GET %s = %d", SetupPath, response.Code)
	}
	if response := get("/api/repositories"); response.Code != http.StatusServiceUnavailable ||
		!strings.Contains(response.Body.String(), "not configured") {
		t.Fatalf("/api/repositories = %d %q", response.Code, response.Body.String())
	}
	if response := get("/status"); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "<h1>Status</h1>") {
		t.Fatalf("/status = %d", response.Code)
	}
}

func TestSetupHandlerSubmitsTheForm(t *testing.T) {
	post := func(handler SetupHandler, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodPost, SetupPath, strings.NewReader(body)))
		return response
	}
	setup := &fakeSetup{}
	if response := post(SetupHandler{Setup: setup}, `{"url":" https://example.com/c.git ","code":"abc"}`); response.Code != http.StatusOK {
		t.Fatalf("submit = %d %q", response.Code, response.Body.String())
	}
	if len(setup.submitted) != 1 || setup.submitted[0] != "https://example.com/c.git abc" {
		t.Fatalf("submitted %q", setup.submitted)
	}
	if response := post(SetupHandler{Setup: &fakeSetup{err: ErrSetupCode}}, `{"url":"u","code":"x"}`); response.Code != http.StatusForbidden {
		t.Fatalf("wrong code = %d", response.Code)
	}
	failed := post(SetupHandler{Setup: &fakeSetup{err: errors.New("clone control repo: not found")}}, `{"url":"u","code":"x"}`)
	if failed.Code != http.StatusBadRequest || !strings.Contains(failed.Body.String(), "clone control repo: not found") {
		t.Fatalf("failed clone = %d %q", failed.Code, failed.Body.String())
	}
	if response := post(SetupHandler{Setup: setup}, `not json`); response.Code != http.StatusBadRequest {
		t.Fatalf("bad body = %d", response.Code)
	}
}

func TestSetupHandlerNeedsTheAuthTokenWhenOneIsSet(t *testing.T) {
	handler := SetupHandler{Setup: &fakeSetup{}, AuthToken: "secret"}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/", nil))
	if response.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated GET / = %d", response.Code)
	}
}
