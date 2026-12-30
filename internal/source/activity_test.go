package source

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"app/internal/activity"
)

func TestClonesAndFetchesAreRecorded(t *testing.T) {
	root := t.TempDir()
	remote := filepath.Join(root, "remote")
	runGit(t, root, "init", "--quiet", "-b", "main", remote)
	commit := func() string {
		runGit(t, remote, "-c", "user.name=T", "-c", "user.email=t@example.com", "commit", "--allow-empty", "--quiet", "-m", "one")
		return strings.TrimSpace(runGit(t, remote, "rev-parse", "HEAD"))
	}
	commit()
	var out bytes.Buffer
	git := &Git{Root: filepath.Join(root, "mirrors"), Activity: activity.New(nil, &out, "web")}
	expect := func(want string) {
		t.Helper()
		got := strings.ReplaceAll(out.String(), "[git] "+remote+": ", "")
		if !regexp.MustCompile("^" + want + "$").MatchString(got) {
			t.Errorf("recorded %q, want %q", got, want)
		}
		out.Reset()
	}
	ctx := activity.NeededBy(context.Background(), "job 7", 7)
	if _, err := git.Update(ctx, remote); err != nil {
		t.Fatal(err)
	}
	expect(`Cloning, needed by job 7\.\nCloned in [\d.ms]+s\.\n`)
	if _, err := git.Update(ctx, remote); err != nil {
		t.Fatal(err)
	}
	expect("") // nothing new is not worth a line
	commit()
	if _, err := git.Update(ctx, remote); err != nil {
		t.Fatal(err)
	}
	expect(`Fetched in [\d.ms]+s, needed by job 7\.\n`)
	id := commit()
	if err := git.EnsureCommit(ctx, remote, id); err != nil {
		t.Fatal(err)
	}
	expect(`Fetched commit ` + id[:12] + ` in [\d.ms]+s, needed by job 7\.\n`)
	if err := git.EnsureCommit(ctx, filepath.Join(root, "missing"), id); err == nil {
		t.Error("a missing repository was cloned")
	}
	if !strings.Contains(out.String(), "Failed: clone repository") {
		t.Errorf("recorded %q", &out)
	}
}

func TestAFailureDoesNotShowTheGitCredential(t *testing.T) {
	const secret = "hunter2-value"
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		// What a careless host or proxy might send back.
		writer.Header().Set("Content-Type", "text/plain")
		writer.WriteHeader(http.StatusForbidden)
		_, _ = writer.Write([]byte("bad token " + secret))
	}))
	defer server.Close()
	var out bytes.Buffer
	git := &Git{Root: t.TempDir(), Activity: activity.New(nil, &out, "web"),
		Authorization: func(string) (string, string, bool, error) { return "user", secret, true, nil }}
	err := git.EnsureCommit(context.Background(), server.URL+"/acme/tool", strings.Repeat("a", 40))
	if err == nil {
		t.Fatal("the clone succeeded")
	}
	if !strings.Contains(err.Error(), "bad token ***") || strings.Contains(err.Error()+out.String(), secret) {
		t.Errorf("error %q, recorded %q", err, &out)
	}
}
