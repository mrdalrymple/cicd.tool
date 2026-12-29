package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app/internal/build"
	"app/internal/packagestore"
	"app/internal/release"
	"app/internal/signing"
)

type testReleaseTags struct{ err error }

func (p testReleaseTags) ReleaseTags(string) (map[string]signing.TagPattern, error) {
	if p.err != nil {
		return nil, p.err
	}
	return map[string]signing.TagPattern{"production": "v{version}"}, nil
}

func TestReleaseTagsNeedingAttentionAreListedAndRetried(t *testing.T) {
	handler := Handler{Store: testStore{}}
	serve := func(method, path, body string) *httptest.ResponseRecorder {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(method, path, strings.NewReader(body)))
		return response
	}
	var tags []release.Tag
	if err := json.Unmarshal(serve(http.MethodGet, "/api/release-tags", "").Body.Bytes(), &tags); err != nil ||
		len(tags) != 2 || tags[0].Name != "v2" || tags[1].Name != "v4" {
		t.Errorf("tags = %+v, %v", tags, err)
	}
	for tag, want := range map[string]int{"v2": http.StatusAccepted, "v1": http.StatusNotFound, "": http.StatusBadRequest} {
		if got := serve(http.MethodPost, "/api/release-tags/retry", `{"repository_url":"r","promotion":"p","tag":"`+tag+`"}`).Code; got != want {
			t.Errorf("retry of %q = %d, want %d", tag, got, want)
		}
	}
	// Permission to release is the Git host's to give, so no page starts one.
	if got := serve(http.MethodPost, "/api/promotions", `{"run_id":"run-1","promotion":"production"}`).Code; got != http.StatusNotFound {
		t.Errorf("promoting over HTTP = %d", got)
	}
}

func TestBuildDetailNamesTheReleaseTag(t *testing.T) {
	handler := Handler{Store: testStore{}, ReleaseTags: testReleaseTags{}}
	for name, test := range map[string]struct {
		run  build.Run
		want int
	}{
		"succeeded":   {build.Run{Status: "succeeded", Version: "1.0.0.4"}, 1},
		"failed":      {build.Run{Status: "failed", Version: "1.0.0.4"}, 0},
		"promotion":   {build.Run{Status: "succeeded", Version: "1.0.0.4", Promotion: "production"}, 0},
		"unversioned": {build.Run{Status: "succeeded"}, 0},
	} {
		detail, err := handler.buildDetail(context.Background(), test.run, "https://github.com/acme/tool.git")
		if err != nil || len(detail.ReleaseTags) != test.want || test.want == 1 && detail.ReleaseTags[0].Tag != "v1.0.0.4" {
			t.Errorf("%s: tags = %v, %v", name, detail.ReleaseTags, err)
		}
	}
	// A control repo that cannot be read must not take the page down.
	handler.ReleaseTags = testReleaseTags{errors.New("bad yaml")}
	if detail, err := handler.buildDetail(context.Background(), build.Run{Status: "succeeded", Version: "1"}, "x"); err != nil || detail.ReleaseTagError != "bad yaml" {
		t.Errorf("detail = %+v, %v", detail, err)
	}
}

func TestAPackageSaysWhatBecameOfItsTag(t *testing.T) {
	for _, test := range []struct{ repository, commit, tag, want, now string }{
		{"https://github.com/acme/tool", "one", "v1", "", ""},
		{"https://github.com/acme/tool", "two", "v1", "moved", "one"},
		{"https://github.com/acme/tool", "one", "v2", "deleted", ""},
		{"https://github.com/acme/tool", "one", "", "", ""}, // promoted without a tag
		{"https://github.com/acme/gone", "one", "v1", "unknown", ""},
	} {
		entry := packagestore.Entry{}
		entry.Repository, entry.Commit, entry.PromotedFrom = test.repository, test.commit, []packagestore.Origin{{Tag: test.tag}}
		origins := Handler{Store: testStore{}, Git: testRepositoryGit{}}.packageOrigins(context.Background(), entry)
		if origins[0].TagState != test.want || origins[0].TagCommit != test.now {
			t.Errorf("%+v: origins = %+v", test, origins)
		}
	}
}
