package github

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"app/internal/activity"
	"app/internal/build"
)

func TestWebhookActivity(t *testing.T) {
	var out bytes.Buffer
	var queued error
	handler := WebhookHandler{Secret: "secret", QueueLimit: 20, Store: &deliveryStore{seen: map[string]bool{}},
		Queue:    queueFunc(func(context.Context, build.TriggerRequest) error { return queued }),
		OnTag:    func(context.Context, string, string, bool) error { return errors.New("no such commit") },
		Activity: activity.New(nil, &out, "web")}
	send := func(event, secret, ref string) {
		t.Helper()
		body := `{"ref":"` + ref + `","after":"` + strings.Repeat("a", 40) + `","repository":{"clone_url":"https://github.com/acme/tool.git"}}`
		request := httptest.NewRequest(http.MethodPost, "/github/webhook", strings.NewReader(body))
		request.Header.Set("X-GitHub-Event", event)
		request.Header.Set("X-GitHub-Delivery", "delivery")
		request.Header.Set("X-Hub-Signature-256", sign(secret, []byte(body)))
		handler.ServeHTTP(httptest.NewRecorder(), request)
	}
	expect := func(want ...string) {
		t.Helper()
		if got := strings.TrimSpace(out.String()); got != strings.Join(want, "\n") {
			t.Errorf("recorded:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
		}
		out.Reset()
	}
	const tool = "[webhook] https://github.com/acme/tool.git: "
	send("push", "secret", "refs/heads/feature/x")
	expect(tool + "Push to feature/x.")
	queued = build.ErrNotRegistered
	send("push", "secret", "refs/heads/main")
	expect(tool+"Push to main.", tool+"Push to main was not handled: "+build.ErrNotRegistered.Error())
	send("push", "secret", "refs/tags/v1")
	expect(tool+"Push of tag v1.", tool+"Push of tag v1 was not handled: no such commit")
	send("ping", "secret", "refs/heads/main")
	expect(`[webhook] Ignored a "ping" event: only pushes are used.`)
	handler.ControlRepo = &recordingControlRepo{}
	send("push", "secret", "refs/heads/main")
	expect(tool+"Push to main.", tool+"Control repo updated: head-0 -> head-1.")
	// Anyone can send these, so they are not recorded one by one, and nothing
	// they contain is.
	for range 50 {
		send("push", "wrong", "refs/heads/evil")
	}
	if got := out.String(); strings.Count(got, "\n") != 1 || !strings.Contains(got, "wrong signature") || strings.Contains(got, "evil") {
		t.Errorf("recorded %q", got)
	}
}
