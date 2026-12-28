package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app/internal/build"
)

type testPromotions struct{ err error }

func (p testPromotions) PromotionNames() ([]string, error) { return []string{"production"}, p.err }
func (p testPromotions) CheckPromotion(_ context.Context, runID, name string) (build.TriggerRequest, error) {
	return build.TriggerRequest{RepositoryURL: "https://github.com/acme/tool.git", Commit: "a", PromotedRun: runID, Promotion: name}, p.err
}

func TestPromoteChecksThenQueues(t *testing.T) {
	post := func(handler Handler, contentType, body string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(http.MethodPost, "/api/promotions", strings.NewReader(body))
		request.Header.Set("Content-Type", contentType)
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		return response
	}
	const body, plain = `{"run_id":"run-1","promotion":"production"}`, "application/json"
	queue := &testQueue{}
	handler := Handler{Store: testStore{}, Queue: queue, Promotions: testPromotions{}}
	if response := post(handler, plain, body); response.Code != http.StatusAccepted {
		t.Fatalf("response = %d %s", response.Code, response.Body)
	}
	if got := queue.requests[0]; got.Promotion != "production" || got.PromotedRun != "run-1" || got.Trigger != "web" {
		t.Errorf("queued %+v", got)
	}
	if response := post(handler, plain, body); response.Code != http.StatusConflict {
		t.Errorf("while the commit's slot is taken: %d", response.Code)
	}
	// What a form on another site can send.
	if response := post(handler, "text/plain", body); response.Code != http.StatusUnsupportedMediaType {
		t.Errorf("a request that is not JSON: %d", response.Code)
	}
	for _, test := range []struct {
		err  error
		want int
	}{
		{fmt.Errorf("%w: not eligible", build.ErrPromotionRefused), http.StatusUnprocessableEntity},
		{fmt.Errorf("%w: no certificate", build.ErrInfrastructureUnavailable), http.StatusUnprocessableEntity},
		{errors.New("disk"), http.StatusInternalServerError},
	} {
		queue := &testQueue{}
		response := post(Handler{Store: testStore{}, Queue: queue, Promotions: testPromotions{test.err}}, plain, body)
		if response.Code != test.want || !strings.Contains(response.Body.String(), test.err.Error()) || len(queue.requests) != 0 {
			t.Errorf("%v: %d %s, queued %d", test.err, response.Code, response.Body, len(queue.requests))
		}
	}
}

func TestBuildDetailOffersPromotionsOnlyForBuilds(t *testing.T) {
	handler := Handler{Store: testStore{}, Promotions: testPromotions{}}
	for name, test := range map[string]struct {
		run  build.Run
		want int
	}{
		"succeeded": {build.Run{Status: "succeeded"}, 1},
		"failed":    {build.Run{Status: "failed"}, 0},
		"promotion": {build.Run{Status: "succeeded", Promotion: "production"}, 0},
	} {
		detail, err := handler.buildDetail(context.Background(), test.run, "https://github.com/acme/tool.git")
		if err != nil || len(detail.Promotions) != test.want {
			t.Errorf("%s: promotions = %v, %v", name, detail.Promotions, err)
		}
	}
	// A control repo that cannot be read must not take the page down.
	handler.Promotions = testPromotions{errors.New("bad yaml")}
	if detail, err := handler.buildDetail(context.Background(), build.Run{Status: "succeeded"}, "x"); err != nil || detail.PromotionError != "bad yaml" {
		t.Errorf("detail = %+v, %v", detail, err)
	}
}
