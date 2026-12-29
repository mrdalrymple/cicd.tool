package github

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"app/internal/build"
)

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
}

type DeliveryStore interface {
	ClaimDelivery(ctx context.Context, id string) (bool, error)
}

type ControlRepository interface {
	MatchesRemote(context.Context, string) (bool, error)
	Sync(context.Context) error
}

type WebhookHandler struct {
	Secret            string
	Queue             Queue
	QueueLimit        int
	Store             DeliveryStore
	ControlRepo       ControlRepository
	OnControlRepoSync func(context.Context) error
	// OnTag is told of tags pushed to and deleted from target repositories. A
	// tag builds nothing by itself, but may release a build.
	OnTag func(ctx context.Context, repositoryURL, tag string, deleted bool) error
}

// handlingTimeout is long, because the first push to a repository may have to
// clone it.
const handlingTimeout = time.Hour

func (h WebhookHandler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if request.Method != http.MethodPost {
		http.Error(writer, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if h.Store == nil || (h.Queue == nil && h.ControlRepo == nil) {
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
		Ref     string `json:"ref"`
		Deleted bool   `json:"deleted"`
		Repo    struct {
			CloneURL string `json:"clone_url"`
		} `json:"repository"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		http.Error(writer, "invalid GitHub payload", http.StatusBadRequest)
		return
	}
	tag, isTag := strings.CutPrefix(payload.Ref, "refs/tags/")
	deliveryID := strings.TrimSpace(request.Header.Get("X-GitHub-Delivery"))
	if deliveryID == "" || payload.Repo.CloneURL == "" || payload.Ref == "" ||
		!validCommit(payload.After) || payload.Deleted && !isTag {
		http.Error(writer, "incomplete or unsupported push payload", http.StatusBadRequest)
		return
	}
	if h.ControlRepo != nil {
		isControlRepo, err := h.ControlRepo.MatchesRemote(request.Context(), payload.Repo.CloneURL)
		if err != nil {
			http.Error(writer, "identify control-repo webhook", http.StatusInternalServerError)
			return
		}
		if isControlRepo {
			if err := h.ControlRepo.Sync(request.Context()); err != nil {
				http.Error(writer, "sync control repo", http.StatusInternalServerError)
				return
			}
			if h.OnControlRepoSync != nil {
				if err := h.OnControlRepoSync(request.Context()); err != nil {
					http.Error(writer, "refresh repositories from control repo", http.StatusInternalServerError)
					return
				}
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
			writer.WriteHeader(http.StatusAccepted)
			return
		}
	}
	// GitHub stops waiting after ten seconds, which must not lose the push.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(request.Context()), handlingTimeout)
	defer cancel()
	if isTag {
		// Handling a tag again changes nothing, so deliveries need no record.
		if h.OnTag != nil {
			if err := h.OnTag(ctx, payload.Repo.CloneURL, tag, payload.Deleted); err != nil {
				status := http.StatusInternalServerError
				if errors.Is(err, build.ErrNotRegistered) {
					status = http.StatusUnprocessableEntity
				}
				http.Error(writer, fmt.Sprintf("handle tag %s: %v", tag, err), status)
				return
			}
		}
		writer.WriteHeader(http.StatusAccepted)
		return
	}
	if h.Queue == nil {
		http.Error(writer, "target repository trigger is not configured", http.StatusInternalServerError)
		return
	}
	_, err = h.Queue.EnqueueBuild(ctx, build.TriggerRequest{
		RepositoryURL: payload.Repo.CloneURL,
		Ref:           payload.Ref,
		Commit:        payload.After,
		EventID:       deliveryID,
		EventType:     "push",
		Trigger:       "webhook",
	}, h.QueueLimit)
	if err != nil {
		if errors.Is(err, build.ErrQueueFull) {
			http.Error(writer, err.Error(), http.StatusServiceUnavailable)
		} else {
			status := http.StatusInternalServerError
			var validationErr *build.PipelineValidationError
			if errors.As(err, &validationErr) || errors.Is(err, build.ErrNotRegistered) {
				status = http.StatusUnprocessableEntity
			}
			http.Error(writer, fmt.Sprintf("enqueue webhook build: %v", err), status)
		}
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func validCommit(commit string) bool {
	if len(commit) != 40 && len(commit) != 64 {
		return false
	}
	for _, char := range commit {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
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
