package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"

	"cicd/internal/build"
)

type Trigger interface {
	Trigger(ctx context.Context, repoURL, commit, trigger string) (build.Run, error)
}

type DeliveryStore interface {
	ClaimDelivery(ctx context.Context, id string) (bool, error)
}

type WebhookHandler struct {
	Secret  string
	Trigger Trigger
	Store   DeliveryStore
}

func (h WebhookHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.Trigger == nil || h.Store == nil {
		http.Error(writer, "webhook handler is not configured", http.StatusInternalServerError)
		return
	}
	if h.Secret == "" {
		http.Error(writer, "webhook secret is not configured", http.StatusServiceUnavailable)
		return
	}
	body, err := io.ReadAll(io.LimitReader(request.Body, 2<<20))
	if err != nil {
		http.Error(writer, "read webhook request", http.StatusBadRequest)
		return
	}
	if len(body) == 2<<20 {
		http.Error(writer, "webhook request is too large", http.StatusRequestEntityTooLarge)
		return
	}
	if !validSignature(h.Secret, request.Header.Get("X-Hub-Signature-256"), body) {
		http.Error(writer, "invalid webhook signature", http.StatusUnauthorized)
		return
	}
	if request.Header.Get("X-GitHub-Event") != "push" {
		http.Error(writer, "unsupported GitHub event", http.StatusBadRequest)
		return
	}
	var payload struct {
		After   string `json:"after"`
		Deleted bool   `json:"deleted"`
		Repo    struct {
			CloneURL string `json:"clone_url"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(writer, "invalid GitHub payload", http.StatusBadRequest)
		return
	}
	deliveryID := strings.TrimSpace(request.Header.Get("X-GitHub-Delivery"))
	if deliveryID == "" || payload.Repo.CloneURL == "" || payload.After == "" || payload.Deleted {
		http.Error(writer, "incomplete or unsupported push payload", http.StatusBadRequest)
		return
	}
	claimed, err := h.Store.ClaimDelivery(request.Context(), deliveryID)
	if err != nil {
		http.Error(writer, "record webhook delivery", http.StatusInternalServerError)
		return
	}
	if !claimed {
		writer.WriteHeader(http.StatusAccepted)
		return
	}
	run, err := h.Trigger.Trigger(request.Context(), payload.Repo.CloneURL, payload.After, "webhook")
	if err != nil {
		message := "trigger build failed"
		if run.ID != "" {
			message = fmt.Sprintf("run %s failed; inspect run details locally", run.ID)
		}
		http.Error(writer, message, http.StatusInternalServerError)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func validSignature(secret, header string, body []byte) bool {
	const prefix = "sha256="
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	provided, err := hex.DecodeString(strings.TrimPrefix(header, prefix))
	if err != nil {
		return false
	}
	mac := hmac.New(sha256.New, []byte(secret))
	_, _ = mac.Write(body)
	return hmac.Equal(provided, mac.Sum(nil))
}
