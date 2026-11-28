package github

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestDiscoverLoadsRepositoryBranchesAndHeadSHAs(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Header.Get("Authorization") != "Bearer test-token" {
			t.Errorf("authorization header = %q, want configured bearer token", request.Header.Get("Authorization"))
		}
		switch request.URL.Path {
		case "/repos/acme/tool":
			_, _ = writer.Write([]byte(`{"id":42,"full_name":"acme/tool","clone_url":"https://github.com/acme/tool.git"}`))
		case "/repos/acme/tool/branches":
			_, _ = writer.Write([]byte(`[{"name":"main","commit":{"sha":"abc123"}}]`))
		default:
			http.NotFound(writer, request)
		}
	}))
	defer server.Close()

	repo, err := (Client{HTTP: server.Client(), BaseURL: server.URL, Token: "test-token"}).
		Discover(context.Background(), "https://github.com/acme/tool")
	if err != nil {
		t.Fatal(err)
	}
	if repo.ID != "github:42" || repo.URL != "https://github.com/acme/tool.git" ||
		len(repo.Branches) != 1 || repo.Branches[0].Name != "main" || repo.Branches[0].Head != "abc123" {
		t.Fatalf("discovered repository = %#v", repo)
	}
}
