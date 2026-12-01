package web

import (
	"context"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"cicd/internal/build"
)

type Store interface {
	Repositories(context.Context) ([]build.Repository, error)
	Runs(context.Context, string) ([]build.Run, error)
	Stages(context.Context, string) ([]build.StageRun, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
	BuildQueueStats(context.Context) (build.QueueStats, error)
	CancelBuilds(context.Context) (int, error)
}

type Handler struct {
	Store      Store
	Queue      Queue
	QueueLimit int
	AuthToken  string
	ShowInfo   bool
}

func (h Handler) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if h.Store == nil {
		http.Error(writer, "web handler is not configured", http.StatusInternalServerError)
		return
	}
	if !authorized(request, h.AuthToken) {
		writer.Header().Set("WWW-Authenticate", `Bearer`)
		http.Error(writer, "authentication required", http.StatusUnauthorized)
		return
	}
	switch {
	case request.URL.Path == "/healthz" && request.Method == http.MethodGet:
		writeJSON(writer, http.StatusOK, map[string]string{"status": "ok"})
	case request.URL.Path == "/api/status" && request.Method == http.MethodGet:
		h.status(writer, request)
	case request.URL.Path == "/api/scheduler/cancel" && request.Method == http.MethodPost:
		h.cancel(writer, request)
	case request.URL.Path == "/" && request.Method == http.MethodGet:
		h.serveIndex(writer)
	case request.URL.Path == "/api/repositories" && request.Method == http.MethodGet:
		h.repositories(writer, request)
	case request.URL.Path == "/api/runs" && request.Method == http.MethodGet:
		h.runs(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/runs/") && request.Method == http.MethodGet:
		h.runDetail(writer, request)
	case request.URL.Path == "/api/builds" && request.Method == http.MethodPost:
		h.build(writer, request)
	default:
		http.NotFound(writer, request)
	}
}

func (h Handler) serveIndex(writer http.ResponseWriter) {
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>CI/CD</title>
<style>
body{font:16px system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;color:#222}
.repository-actions{display:inline-flex;gap:.35rem;margin-left:.35rem;vertical-align:middle}
.repository-actions button,.repository-actions a{display:inline-flex;align-items:center;justify-content:center;padding:.2rem;border:0;background:none;color:inherit;cursor:pointer}
.repository-actions button:hover,.repository-actions a:hover{color:#2463a6}
.repository-actions svg{width:1rem;height:1rem}
</style></head><body>`))
	if h.ShowInfo {
		writeNavigation(writer, "builds")
	}
	_, _ = writer.Write([]byte(`<main><h1>CI/CD</h1>
<h2>Repositories</h2>
<p id="repository-status">Loading repositories...</p>
<ul id="repositories"></ul>
<script>
const status = document.getElementById('repository-status');
const list = document.getElementById('repositories');
fetch('/api/repositories')
  .then(response => {
    if (!response.ok) throw new Error('Request failed (' + response.status + ')');
    return response.json();
  })
  .then(repositories => {
    if (repositories.length === 0) {
      status.textContent = 'No repositories registered. Add one with cicd repo add.';
      return;
    }
    status.textContent = repositories.length + ' repositories';
    for (const repository of repositories) {
      const item = document.createElement('li');
      const name = document.createElement('strong');
      name.textContent = repository.FullName || repository.URL;
      const branches = repository.Branches || [];
      const details = document.createElement('span');
      details.textContent = ' - ' + repository.URL;
      const actions = document.createElement('span');
      actions.className = 'repository-actions';

      const copy = document.createElement('button');
      copy.type = 'button';
      copy.title = 'Copy repository URL';
      copy.setAttribute('aria-label', 'Copy repository URL');
      copy.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="8" y="8" width="13" height="13" rx="2"></rect><path d="M16 8V5a2 2 0 0 0-2-2H5a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2h3"></path></svg>';
      const copyStatus = document.createElement('span');
      copyStatus.setAttribute('role', 'status');
      copy.addEventListener('click', async () => {
        try {
          await navigator.clipboard.writeText(repository.URL);
          copyStatus.textContent = '';
        } catch (error) {
          copyStatus.textContent = 'Could not copy repository URL: ' + error;
        }
      });

      const open = document.createElement('a');
      open.href = repository.URL;
      open.target = '_blank';
      open.rel = 'noopener noreferrer';
      open.title = 'Open repository in new tab';
      open.setAttribute('aria-label', 'Open repository in new tab');
      open.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14 3h7v7"></path><path d="M10 14 21 3"></path><path d="M21 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h6"></path></svg>';
      actions.append(copy, open, copyStatus);

      const branchCount = document.createElement('span');
      branchCount.textContent = ' (' + branches.length + ' branches)';
      item.append(name, details, actions, branchCount);
      list.append(item);
    }
  })
  .catch(error => {
    status.textContent = 'Could not load repositories: ' + error.message;
  });
</script>
</main></body></html>`))
}

func writeNavigation(writer http.ResponseWriter, active string) {
	_, _ = writer.Write([]byte(`<nav class="serve-tabs" aria-label="Primary navigation">
<a href="/"`))
	if active == "builds" {
		_, _ = writer.Write([]byte(` aria-current="page"`))
	}
	_, _ = writer.Write([]byte(`>Builds</a>
<a href="/info/"`))
	if active == "info" {
		_, _ = writer.Write([]byte(` aria-current="page"`))
	}
	_, _ = writer.Write([]byte(`>Instance info</a>
<style>
.serve-tabs{display:flex;gap:1rem;border-bottom:1px solid #bbb;margin-bottom:1.5rem}
.serve-tabs a{padding:.5rem .25rem;color:inherit;text-decoration:none}
.serve-tabs a[aria-current=page]{border-bottom:3px solid #2463a6;font-weight:600}
</style></nav>`))
}

func authorized(request *http.Request, authToken string) bool {
	if authToken == "" {
		return true
	}
	const prefix = "Bearer "
	header := strings.TrimSpace(request.Header.Get("Authorization"))
	if !strings.HasPrefix(header, prefix) {
		return false
	}
	token := strings.TrimSpace(strings.TrimPrefix(header, prefix))
	if len(token) != len(authToken) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(token), []byte(authToken)) == 1
}

func (h Handler) status(writer http.ResponseWriter, request *http.Request) {
	status := map[string]any{"status": "ok"}
	if h.Queue != nil {
		stats, err := h.Queue.BuildQueueStats(request.Context())
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		status["build_queue"] = stats
	}
	writeJSON(writer, http.StatusOK, status)
}

func (h Handler) cancel(writer http.ResponseWriter, request *http.Request) {
	if h.Queue == nil {
		http.Error(writer, "build queue is not configured", http.StatusNotImplemented)
		return
	}
	count, err := h.Queue.CancelBuilds(request.Context())
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusAccepted, map[string]any{"status": "cancellation_requested", "jobs": count})
}

func (h Handler) repositories(writer http.ResponseWriter, request *http.Request) {
	repositories, err := h.Store.Repositories(request.Context())
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if repositories == nil {
		repositories = []build.Repository{}
	}
	writeJSON(writer, http.StatusOK, repositories)
}

func (h Handler) runs(writer http.ResponseWriter, request *http.Request) {
	runs, err := h.Store.Runs(request.Context(), "")
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK, runs)
}

func (h Handler) runDetail(writer http.ResponseWriter, request *http.Request) {
	id := strings.TrimPrefix(request.URL.Path, "/api/runs/")
	if id == "" {
		http.NotFound(writer, request)
		return
	}
	runs, err := h.Store.Runs(request.Context(), id)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if len(runs) == 0 {
		http.NotFound(writer, request)
		return
	}
	stages, err := h.Store.Stages(request.Context(), id)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK, struct {
		Run    build.Run        `json:"run"`
		Stages []build.StageRun `json:"stages"`
	}{Run: runs[0], Stages: stages})
}

func (h Handler) build(writer http.ResponseWriter, request *http.Request) {
	if h.Queue == nil {
		http.Error(writer, "build trigger is not configured", http.StatusInternalServerError)
		return
	}
	var input struct {
		RepositoryURL string `json:"repository_url"`
		Commit        string `json:"commit"`
	}
	if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
		http.Error(writer, "invalid JSON request", http.StatusBadRequest)
		return
	}
	input.RepositoryURL = strings.TrimSpace(input.RepositoryURL)
	input.Commit = strings.TrimSpace(input.Commit)
	if input.RepositoryURL == "" || input.Commit == "" {
		http.Error(writer, "repository_url and commit are required", http.StatusBadRequest)
		return
	}
	triggerRequest := build.TriggerRequest{
		RepositoryURL: input.RepositoryURL,
		Commit:        input.Commit,
		Trigger:       "web",
	}
	if _, err := h.Queue.EnqueueBuild(request.Context(), triggerRequest, h.QueueLimit); err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, build.ErrQueueFull) {
			status = http.StatusServiceUnavailable
		}
		http.Error(writer, err.Error(), status)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
