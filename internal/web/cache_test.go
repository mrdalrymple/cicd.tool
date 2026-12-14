package web

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"app/internal/build"
)

type countingStore struct {
	testStore
	reads *atomic.Int32
}

func (s countingStore) Runs(ctx context.Context, id string) ([]build.Run, error) {
	s.reads.Add(1)
	return s.testStore.Runs(ctx, id)
}

func (s countingStore) RunPackages(context.Context, string) ([]build.RunPackage, error) {
	return nil, nil
}

func TestWatchersShareOneReadOfABuild(t *testing.T) {
	var reads atomic.Int32
	cache := NewResponseCache(time.Second)
	clock := time.Unix(100, 0)
	cache.now = func() time.Time { return clock }
	handler := Handler{Store: countingStore{reads: &reads}, Cache: cache}
	get := func(etag string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodGet, "/api/runs/run-1", nil)
		request.Header.Set("If-None-Match", etag)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}

	var watchers sync.WaitGroup
	for range 50 {
		watchers.Go(func() { get("") })
	}
	watchers.Wait()
	first := get("")
	if reads.Load() != 1 || first.Code != http.StatusOK {
		t.Fatalf("reads = %d, status = %d; want one read", reads.Load(), first.Code)
	}

	etag := first.Header().Get("ETag")
	if unchanged := get(etag); unchanged.Code != http.StatusNotModified || unchanged.Body.Len() != 0 {
		t.Fatalf("unchanged build = %d with %d bytes", unchanged.Code, unchanged.Body.Len())
	}
	clock = clock.Add(2 * time.Second)
	if later := get(etag); later.Code != http.StatusNotModified || reads.Load() != 2 {
		t.Fatalf("after expiry: status = %d, reads = %d", later.Code, reads.Load())
	}
}

func TestQueuedBuildShowsAtOnce(t *testing.T) {
	queue := &testQueue{}
	handler := Handler{Store: testStore{}, Queue: queue, Cache: NewResponseCache(time.Hour)}
	sha := strings.Repeat("e", 40)
	statuses := func() string {
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/repositories/repo-1/build-statuses", nil))
		return response.Body.String()
	}
	if strings.Contains(statuses(), sha) {
		t.Fatal("commit has a status before it is queued")
	}
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/api/builds", strings.NewReader(
		`{"repository_url":"https://github.com/acme/tool.git","commit":"`+sha+`"}`)))
	if got := statuses(); !strings.Contains(got, `"`+sha+`":"queued"`) {
		t.Fatalf("statuses after queueing = %s", got)
	}
}
