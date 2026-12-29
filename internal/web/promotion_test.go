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

type tagStore struct {
	testStore
	tag release.Tag
}

func (s tagStore) ReleaseTags(context.Context, string) ([]release.Tag, error) {
	return []release.Tag{s.tag}, nil
}

func TestAPackageSaysWhatBecameOfItsTag(t *testing.T) {
	entry := packagestore.Entry{}
	entry.Commit, entry.PromotedFrom = "one", []packagestore.Origin{{Tag: "v1"}}
	for want, tag := range map[string]release.Tag{
		"":        {Name: "v1", Commit: "one", Status: release.StatusReleased},
		"moved":   {Name: "v1", Commit: "two", Status: release.StatusRefused},
		"deleted": {Name: "v1", Commit: "one", Status: release.StatusDeleted},
	} {
		origins, err := Handler{Store: tagStore{tag: tag}}.packageOrigins(context.Background(), entry)
		if err != nil || origins[0].TagState != want {
			t.Errorf("%+v: origins = %+v, %v; want %q", tag, origins, err, want)
		}
	}
}
