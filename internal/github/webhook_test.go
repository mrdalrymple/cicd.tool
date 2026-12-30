package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"

	"app/internal/build"
	"app/internal/product"
)

func TestWebhookValidatesSignatureDeduplicatesAndQueuesBuild(t *testing.T) {
	commit := strings.Repeat("a", 40)
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	queue := &recordingQueue{}
	store := &deliveryStore{seen: make(map[string]bool)}
	handler := WebhookHandler{Secret: "secret", Queue: queue, QueueLimit: 20, Store: store}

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
	if len(queue.requests) != 1 || queue.requests[0].RepositoryURL != "https://github.com/acme/tool.git" ||
		queue.requests[0].Ref != "refs/heads/main" || queue.requests[0].Commit != commit ||
		queue.requests[0].EventID != "delivery-1" || queue.requests[0].EventType != "push" ||
		queue.requests[0].Trigger != "webhook" {
		t.Fatalf("queued requests = %#v, want one webhook build", queue.requests)
	}
}

func TestControlRepoWebhookSyncsWithoutTriggeringBuild(t *testing.T) {
	commit := strings.Repeat("b", 40)
	body := `{"ref":"refs/heads/main","after":"` + commit + `","repository":{"clone_url":"https://github.com/acme/control.git"}}`
	queue := &recordingQueue{}
	store := &deliveryStore{seen: make(map[string]bool)}
	controlRepo := &recordingControlRepo{}
	refreshed := 0
	handler := WebhookHandler{
		Secret:            "secret",
		Queue:             queue,
		QueueLimit:        20,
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

	if response.Code != http.StatusAccepted || controlRepo.syncs != 1 || refreshed != 1 || len(queue.requests) != 0 {
		t.Fatalf("status=%d syncs=%d refreshes=%d queued builds=%d, want accepted control sync and no build",
			response.Code, controlRepo.syncs, refreshed, len(queue.requests))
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
	queue := &recordingQueue{}
	handler := WebhookHandler{Secret: "secret", Queue: queue, QueueLimit: 20, Store: &deliveryStore{seen: map[string]bool{}}}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook",
		strings.NewReader(`{"after":"abc","repository":{"clone_url":"https://github.com/acme/tool.git"}}`))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery")
	request.Header.Set("X-Hub-Signature-256", "sha256=deadbeef")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusUnauthorized || len(queue.requests) != 0 {
		t.Fatalf("response=%d queued builds=%d, want unauthorized and no build", response.Code, len(queue.requests))
	}
}

func TestWebhookRejectsPushWithoutFullCommitAndRef(t *testing.T) {
	body := `{"after":"abc","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	queue := &recordingQueue{}
	store := &deliveryStore{seen: map[string]bool{}}
	handler := WebhookHandler{Secret: "secret", Queue: queue, QueueLimit: 20, Store: store}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "delivery-invalid")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusBadRequest || len(queue.requests) != 0 || store.seen["delivery-invalid"] {
		t.Fatalf("response=%d queued builds=%d delivery claimed=%v, want invalid request rejected before enqueue",
			response.Code, len(queue.requests), store.seen["delivery-invalid"])
	}
}

func TestWebhookReturnsServiceUnavailableWhenDatabaseQueueIsFull(t *testing.T) {
	body := `{"ref":"refs/heads/main","after":"` + strings.Repeat("a", 40) +
		`","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	handler := WebhookHandler{
		Secret: "secret", Queue: &recordingQueue{err: build.ErrQueueFull}, QueueLimit: 1,
		Store: &deliveryStore{seen: map[string]bool{}},
	}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "full-delivery")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	if response.Code != http.StatusServiceUnavailable {
		t.Fatalf("webhook status = %d, want 503 when database queue is full", response.Code)
	}
}

func TestWebhookReturnsPipelineValidationFailure(t *testing.T) {
	body := `{"ref":"refs/heads/main","after":"` + strings.Repeat("a", 40) +
		`","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	handler := WebhookHandler{
		Secret: "secret",
		Queue: &recordingQueue{err: &build.PipelineValidationError{
			Err: errors.New("required file " + product.PipelineFile + " is missing"),
		}},
		QueueLimit: 1,
		Store:      &deliveryStore{seen: map[string]bool{}},
	}
	request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
	request.Header.Set("X-GitHub-Event", "push")
	request.Header.Set("X-GitHub-Delivery", "invalid-pipeline")
	request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)

	if response.Code != http.StatusUnprocessableEntity ||
		!strings.Contains(response.Body.String(), "required file "+product.PipelineFile+" is missing") {
		t.Fatalf("webhook response = %d %q; want pipeline validation failure", response.Code, response.Body.String())
	}
}

func sign(secret string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

type recordingQueue struct {
	requests []build.TriggerRequest
	seen     map[string]bool
	err      error
}

func (q *recordingQueue) EnqueueBuild(_ context.Context, request build.TriggerRequest, _ int) (bool, error) {
	if q.err != nil {
		return false, q.err
	}
	if q.seen == nil {
		q.seen = make(map[string]bool)
	}
	if q.seen[request.EventID] {
		return false, nil
	}
	q.seen[request.EventID] = true
	q.requests = append(q.requests, request)
	return true, nil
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

func (r *recordingControlRepo) Head(context.Context) (string, error) {
	return fmt.Sprintf("head-%d", r.syncs), nil
}

func (r *recordingControlRepo) Sync(context.Context) error {
	r.syncs++
	return r.syncErr
}

func TestTagPushesReleaseInsteadOfBuilding(t *testing.T) {
	queue := &recordingQueue{}
	var told []string
	handler := WebhookHandler{Secret: "secret", Queue: queue, QueueLimit: 20, Store: &deliveryStore{seen: map[string]bool{}},
		OnTag: func(_ context.Context, repositoryURL, tag string, deleted bool) error {
			told = append(told, fmt.Sprint(repositoryURL, " ", tag, " ", deleted))
			return nil
		}}
	for _, push := range []string{
		`"ref":"refs/tags/v1.0","after":"` + strings.Repeat("a", 40) + `"`,
		`"ref":"refs/tags/v1.0","deleted":true,"after":"` + strings.Repeat("0", 40) + `"`,
	} {
		body := `{` + push + `,"repository":{"clone_url":"https://github.com/acme/tool.git"}}`
		request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
		request.Header.Set("X-GitHub-Event", "push")
		request.Header.Set("X-GitHub-Delivery", "delivery")
		request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != http.StatusAccepted {
			t.Fatalf("status = %d: %s", response.Code, response.Body)
		}
	}
	if want := []string{"https://github.com/acme/tool.git v1.0 false", "https://github.com/acme/tool.git v1.0 true"}; !slices.Equal(told, want) || len(queue.requests) != 0 {
		t.Errorf("told %q and queued %d builds, want %q and none", told, len(queue.requests), want)
	}
}

type queueFunc func(context.Context, build.TriggerRequest) error

func (f queueFunc) EnqueueBuild(ctx context.Context, request build.TriggerRequest, _ int) (bool, error) {
	err := f(ctx, request)
	return err == nil, err
}

func TestAPushOutlivesTheRequest(t *testing.T) {
	body := `{"ref":"refs/heads/main","after":"` + strings.Repeat("a", 40) + `","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
	for _, want := range []struct {
		err    error
		status int
	}{{nil, http.StatusAccepted}, {build.ErrNotRegistered, http.StatusUnprocessableEntity}} {
		handler := WebhookHandler{Secret: "secret", QueueLimit: 20, Store: &deliveryStore{seen: map[string]bool{}},
			Queue: queueFunc(func(ctx context.Context, _ build.TriggerRequest) error { return errors.Join(ctx.Err(), want.err) })}
		ctx, cancel := context.WithCancel(context.Background())
		cancel() // GitHub hung up
		request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body)).WithContext(ctx)
		request.Header.Set("X-GitHub-Event", "push")
		request.Header.Set("X-GitHub-Delivery", "delivery")
		request.Header.Set("X-Hub-Signature-256", sign("secret", []byte(body)))
		response := httptest.NewRecorder()
		handler.ServeHTTP(response, request)
		if response.Code != want.status {
			t.Errorf("status = %d: %s; want %d", response.Code, response.Body, want.status)
		}
	}
}
