package source

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"
)

func TestAuthorizedEnvironmentScopesTheHeaderToTheHost(t *testing.T) {
	env, applied, err := authorizedEnvironment([]string{"PATH=/bin"}, "https://git.example.com/acme/tool.git", "user", "s3cret")
	if err != nil || !applied {
		t.Fatalf("applied = %v, %v", applied, err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:s3cret"))
	for _, entry := range []string{
		"GIT_CONFIG_KEY_0=http.https://git.example.com/.extraHeader",
		"GIT_CONFIG_VALUE_0=Authorization: " + want,
		"GIT_CONFIG_COUNT=1",
		"PATH=/bin",
	} {
		if !slices.Contains(env, entry) {
			t.Errorf("environment lacks %q: %v", entry, env)
		}
	}
}

func TestAuthorizedEnvironmentKeepsExistingGitConfig(t *testing.T) {
	env, _, err := authorizedEnvironment([]string{"GIT_CONFIG_COUNT=2", "GIT_CONFIG_KEY_0=a.b", "GIT_CONFIG_VALUE_0=c"},
		"http://host:8080/r.git", "u", "p")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range []string{"GIT_CONFIG_KEY_2=http.http://host:8080/.extraHeader", "GIT_CONFIG_COUNT=3", "GIT_CONFIG_KEY_0=a.b"} {
		if !slices.Contains(env, entry) {
			t.Errorf("environment lacks %q: %v", entry, env)
		}
	}
	if _, _, err := authorizedEnvironment([]string{"GIT_CONFIG_COUNT=x"}, "https://h/r", "u", "p"); err == nil {
		t.Error("a malformed GIT_CONFIG_COUNT was accepted")
	}
}

func TestAuthorizedEnvironmentLeavesSSHRemotesAlone(t *testing.T) {
	for _, remote := range []string{"git@github.com:acme/tool.git", "ssh://git@host/acme/tool.git", "/local/path"} {
		if _, applied, err := authorizedEnvironment(nil, remote, "u", "p"); applied || err != nil {
			t.Errorf("%s: applied = %v, %v; only HTTP(S) takes the credential", remote, applied, err)
		}
	}
	if _, _, err := authorizedEnvironment(nil, "https://h/r", "", "p"); err == nil {
		t.Error("an empty username was accepted")
	}
}

// A real git against a local server shows the header is sent, and sent first,
// without the credential being in the URL or the command line.
func TestRefreshSendsTheConfiguredCredentialToGit(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git is not installed")
	}
	var mu sync.Mutex
	var headers []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		headers = append(headers, request.Header.Get("Authorization"))
		mu.Unlock()
		http.Error(writer, "stop here", http.StatusForbidden)
	}))
	defer server.Close()

	var asked []string
	git := &Git{Root: t.TempDir(), Authorization: func(url string) (string, string, bool, error) {
		asked = append(asked, url)
		return "reader", "tok-123", true, nil
	}}
	_, err := git.Refresh(context.Background(), server.URL+"/acme/tool.git")
	if err == nil {
		t.Fatal("the server refused everything, so Refresh should fail")
	}
	if strings.Contains(err.Error(), "tok-123") {
		t.Errorf("the error contains the secret: %v", err)
	}
	want := "Basic " + base64.StdEncoding.EncodeToString([]byte("reader:tok-123"))
	mu.Lock()
	defer mu.Unlock()
	if len(headers) == 0 || headers[0] != want {
		t.Errorf("first request Authorization = %q (all %q), want %q", headers, headers, want)
	}
	if len(asked) != 1 {
		t.Errorf("credential asked for %d times, want 1 for the clone", len(asked))
	}
}

func TestRefreshReportsACredentialThatCannotBeRead(t *testing.T) {
	git := &Git{Root: t.TempDir(), Authorization: func(string) (string, string, bool, error) {
		return "", "", false, context.DeadlineExceeded
	}}
	if _, err := git.Refresh(context.Background(), "https://example.com/acme/tool.git"); err == nil ||
		!strings.Contains(err.Error(), "read credential") {
		t.Fatalf("error = %v, want the credential failure rather than a silent unauthenticated clone", err)
	}
}
