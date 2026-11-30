package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cicd/internal/build"
)

func TestWebhookValidatesSignatureDeduplicatesAndUsesSharedTrigger(t *testing.T) {
	commit := strings.Repeat("a", 40)
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	trigger := &recordingTrigger{}
	store := &deliveryStore{seen: make(map[string]bool)}
	handler := WebhookHandler{Secret: "secret", Trigger: trigger, Store: store}

	for i := 0; i < 2; i++ {
		request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
		request.Header.Set("X-GitHub-Event", "push")
		request.Header.Set("X-GitHub-Delivery", "delivery-1")
		request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("webhook status = %d, want 202: %s", response.Code, response.Body.String())
		}
	}
	if trigger.calls != 1 || trigger.request.RepositoryURL != "https://github.com/acme/tool.git" ||
		trigger.request.Ref != "refs/heads/main" || trigger.request.Commit != commit ||
		trigger.request.EventID != "delivery-1" || trigger.request.EventType != "push" ||
		trigger.request.Trigger != "webhook" {
		t.Fatalf("trigger calls = %#v, want one webhook trigger", trigger)
	}
}

func TestControlRepoWebhookSyncsWithoutTriggeringBuild(t *testing.T) {
	commit := strings.Repeat("b", 40)
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"https://github.com/acme/control.git"}}`
	trigger := &recordingTrigger{}
	store := &deliveryStore{seen: make(map[string]bool)}
	controlRepo := &recordingControlRepo{}
	refreshed := 0
	handler := WebhookHandler{
		Secret:            "secret",
		Trigger:           trigger,
		Store:             store,
		ControlRepo:       controlRepo,
		OnControlRepoSync: func(context.Context) error { refreshed++; return nil },
	}

	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "control-delivery")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusAccepted || controlRepo.syncs != 1 || refreshed != 1 || trigger.calls != 0 {
		t.Fatalf("status=%d syncs=%d refreshes=%d trigger calls=%d, want accepted control sync and no build",
			response.Code, controlRepo.syncs, refreshed, trigger.calls)
	}
}

func TestFailedControlRepoSyncDoesNotClaimDelivery(t *testing.T) {
	commit := strings.Repeat("c", 40)
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"https://github.com/acme/control.git"}}`
	store := &deliveryStore{seen: make(map[string]bool)}
	handler := WebhookHandler{
		Secret:      "secret",
		Store:       store,
		ControlRepo: &recordingControlRepo{syncErr: errors.New("sync failed")},
	}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "control-delivery")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusInternalServerError || store.seen["control-delivery"] {
		t.Fatalf("status=%d delivery claimed=%v, want 500 and unclaimed delivery",
			response.Code, store.seen["control-delivery"])
	}
}

func TestWebhookRejectsInvalidSignature(t *testing.T) {
	trigger := &recordingTrigger{}
	handler := WebhookHandler{Secret: "secret", Trigger: trigger, Store: &deliveryStore{seen: map[string]bool{}}}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook",
		strings.NewReader(`{"after":"abc","repository":{"clone_url":"https://github.com/acme/tool.git"}}`))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery")
	request.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || trigger.calls != 0 {
		t.Fatalf("response=%d trigger calls=%d, want unauthorized and no trigger", response.Code, trigger.calls)
	}
}

func TestWebhookRejectsPushWithoutFullCommitAndRef(t *testing.T) {
	body := `{"after":"abc","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	trigger := &recordingTrigger{}
	store := &deliveryStore{seen: map[string]bool{}}
	handler := WebhookHandler{Secret: "secret", Trigger: trigger, Store: store}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery-invalid")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || trigger.calls != 0 || store.seen["delivery-invalid"] {
		t.Fatalf("response=%d trigger calls=%d delivery claimed=%v, want invalid request rejected before dispatch",
			response.Code, trigger.calls, store.seen["delivery-invalid"])
	}
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type recordingTrigger struct {
	calls   int
	request build.TriggerRequest
}

func (t *recordingTrigger) TriggerRequest(_ context.Context, request build.TriggerRequest) (build.Run, error) {
	t.calls++
	t.request = request
	return build.Run{Status: "succeeded"}, nil
}

type deliveryStore struct {
	seen map[string]bool
}

func (s *deliveryStore) ClaimDelivery(_ context.Context, id string) (bool, error) {
	if s.seen[id] {
		return false, nil
	}
	s.seen[id] = true
	return true, nil
}

type recordingControlRepo struct {
	syncs   int
	syncErr error
}

func (*recordingControlRepo) MatchesRemote(context.Context, string) (bool, error) {
	return true, nil
}

func (r *recordingControlRepo) Sync(context.Context) error {
	r.syncs++
	return r.syncErr
}
