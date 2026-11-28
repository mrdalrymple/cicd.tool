package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"cicd/internal/build"
)

func TestWebhookValidatesSignatureDeduplicatesAndUsesSharedTrigger(t *testing.T) {
	body := `{"after":"abc123","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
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
	if trigger.calls != 1 || trigger.repoURL != "https://github.com/acme/tool.git" ||
		trigger.commit != "abc123" || trigger.source != "webhook" {
		t.Fatalf("trigger calls = %#v, want one webhook trigger", trigger)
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

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type recordingTrigger struct {
	calls   int
	repoURL string
	commit  string
	source  string
}

func (t *recordingTrigger) Trigger(_ context.Context, repoURL, commit, source string) (build.Run, error) {
	t.calls++
	t.repoURL, t.commit, t.source = repoURL, commit, source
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
