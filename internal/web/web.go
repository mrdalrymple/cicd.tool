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
	RunsForCommit(context.Context, string, string) ([]build.Run, error)
	Stages(context.Context, string) ([]build.StageRun, error)
}

type RepositoryGit interface {
	Commits(context.Context, string, string) ([]build.Commit, error)
}

type Queue interface {
	EnqueueBuild(context.Context, build.TriggerRequest, int) (bool, error)
	BuildQueueStats(context.Context) (build.QueueStats, error)
	CancelBuilds(context.Context) (int, error)
}

type Handler struct {
	Store      Store
	Git        RepositoryGit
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
	case strings.HasPrefix(request.URL.Path, "/repositories/") && request.Method == http.MethodGet:
		h.serveRepository(writer, request)
	case request.URL.Path == "/api/repositories" && request.Method == http.MethodGet:
		h.repositories(writer, request)
	case strings.HasPrefix(request.URL.Path, "/api/repositories/") && request.Method == http.MethodGet:
		h.repositoryAPI(writer, request)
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
      const name = document.createElement('a');
      name.textContent = repository.FullName || repository.URL;
      name.href = '/repositories/' + encodeURIComponent(repository.ID);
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

func (h Handler) serveRepository(writer http.ResponseWriter, request *http.Request) {
	repositoryID := strings.TrimPrefix(request.URL.Path, "/repositories/")
	if repositoryID == "" || strings.Contains(repositoryID, "/") {
		http.NotFound(writer, request)
		return
	}
	writer.Header().Set("Content-Type", "text/html; charset=utf-8")
	writer.WriteHeader(http.StatusOK)
	_, _ = writer.Write([]byte(`<!doctype html>
<html><head><meta charset="utf-8"><meta name="viewport" content="width=device-width">
<title>Repository - CI/CD</title>
<style>
body{font:16px system-ui,sans-serif;max-width:900px;margin:2rem auto;padding:0 1rem;color:#222}
a{color:#2463a6}.branch-list,.commit-list,.build-list{padding-left:1.25rem}
button.branch,button.commit{font:inherit;color:#2463a6;text-decoration:underline;border:0;background:none;padding:.2rem;cursor:pointer}
button[aria-pressed=true]{font-weight:700}section{margin:1.5rem 0}article{border:1px solid #ddd;border-radius:.35rem;padding:.75rem;margin:.75rem 0}
.metadata{color:#555;font-size:.9rem}#error{color:#a00}
</style></head><body>`))
	if h.ShowInfo {
		writeNavigation(writer, "builds")
	}
	_, _ = writer.Write([]byte(`<main><a href="/">All repositories</a><h1 id="repository-name">Loading repository...</h1>
<p id="repository-meta" class="metadata"></p><p id="error" role="status"></p>
<section><h2>Branches</h2><p id="branches-status">Loading branches...</p><ul id="branches" class="branch-list"></ul></section>
<section id="commits-section" hidden><h2>Commits on <span id="selected-branch"></span></h2>
<p id="commits-status"></p><ul id="commits" class="commit-list"></ul></section>
<section id="builds-section" hidden><h2>Builds for <code id="selected-commit"></code></h2>
<p id="builds-status"></p><div id="builds" class="build-list"></div></section>
<script>
const pathParts = location.pathname.split('/').filter(Boolean);
const repositoryId = decodeURIComponent(pathParts[1] || '');
const repositoryName = document.getElementById('repository-name');
const repositoryMeta = document.getElementById('repository-meta');
const error = document.getElementById('error');
const branches = document.getElementById('branches');
const branchStatus = document.getElementById('branches-status');
const commitsSection = document.getElementById('commits-section');
const commits = document.getElementById('commits');
const commitsStatus = document.getElementById('commits-status');
const buildsSection = document.getElementById('builds-section');
const builds = document.getElementById('builds');
const buildsStatus = document.getElementById('builds-status');
function shortSHA(sha) { return sha.slice(0, 12); }
function showError(message) { error.textContent = message; }
async function getJSON(url) {
  const response = await fetch(url);
  if (!response.ok) throw new Error('Request failed (' + response.status + ')');
  return response.json();
}
async function loadBranch(branch) {
  error.textContent = '';
  commitsSection.hidden = false;
  document.getElementById('selected-branch').textContent = branch;
  document.getElementById('selected-commit').textContent = '';
  buildsSection.hidden = true;
  commits.replaceChildren();
  commitsStatus.textContent = 'Loading commits...';
  for (const button of branches.querySelectorAll('button.branch')) {
    button.setAttribute('aria-pressed', String(button.dataset.branch === branch));
  }
  try {
    const data = await getJSON('/api/repositories/' + encodeURIComponent(repositoryId) +
      '/commits?branch=' + encodeURIComponent(branch));
    if (!data.commits.length) {
      commitsStatus.textContent = 'No commits found on this branch.';
      return;
    }
    commitsStatus.textContent = 'Showing the latest 100 commits. Select a commit to view its builds.';
    for (const commit of data.commits) {
      const item = document.createElement('li');
      const button = document.createElement('button');
      button.type = 'button';
      button.className = 'commit';
      button.textContent = shortSHA(commit.sha) + ' - ' + commit.message;
      button.addEventListener('click', () => loadBuilds(commit.sha));
      const detail = document.createElement('span');
      detail.className = 'metadata';
      detail.textContent = ' (' + commit.author + ', ' + new Date(commit.authored_at).toLocaleString() + ')';
      item.append(button, detail);
      commits.append(item);
    }
  } catch (cause) {
    commitsStatus.textContent = '';
    showError('Could not load commits: ' + cause.message);
  }
}
async function loadBuilds(sha) {
  error.textContent = '';
  buildsSection.hidden = false;
  document.getElementById('selected-commit').textContent = sha;
  builds.replaceChildren();
  buildsStatus.textContent = 'Loading builds...';
  try {
    const data = await getJSON('/api/repositories/' + encodeURIComponent(repositoryId) +
      '/commits/' + encodeURIComponent(sha) + '/builds');
    if (!data.builds.length) {
      buildsStatus.textContent = 'No builds recorded for this commit.';
      return;
    }
    buildsStatus.textContent = '';
    for (const build of data.builds) {
      const card = document.createElement('article');
      const heading = document.createElement('h3');
      heading.textContent = build.run.Status + ' build - ' + build.run.ID;
      const metadata = document.createElement('p');
      metadata.className = 'metadata';
      metadata.textContent = 'Trigger: ' + build.run.Trigger + ' | Attempts: ' + build.run.Attempts +
        ' | Started: ' + new Date(build.run.StartedAt).toLocaleString() +
        (build.run.FinishedAt ? ' | Finished: ' + new Date(build.run.FinishedAt).toLocaleString() : '');
      card.append(heading, metadata);
      if (build.run.Error) {
        const runError = document.createElement('p');
        runError.textContent = 'Build error: ' + build.run.Error;
        card.append(runError);
      }
      if (build.run.EffectiveIdentity) {
        const identity = document.createElement('p');
        identity.textContent = 'Effective identity: ' + build.run.EffectiveIdentity;
        card.append(identity);
      }
      if (build.stages.length) {
        const stageTitle = document.createElement('h4');
        stageTitle.textContent = 'Stages';
        const stageList = document.createElement('ul');
        for (const stage of build.stages) {
          const item = document.createElement('li');
          item.textContent = stage.Name + ': ' + stage.Status +
            (stage.StartedAt ? ' (started ' + new Date(stage.StartedAt).toLocaleString() +
              (stage.FinishedAt ? ', finished ' + new Date(stage.FinishedAt).toLocaleString() : '') + ')' : '') +
            (stage.OutputHash ? ' (output ' + stage.OutputHash + ')' : '') +
            (stage.Error ? ' - ' + stage.Error : '');
          stageList.append(item);
        }
        card.append(stageTitle, stageList);
      }
      builds.append(card);
    }
  } catch (cause) {
    buildsStatus.textContent = '';
    showError('Could not load builds: ' + cause.message);
  }
}
async function loadRepository() {
  error.textContent = '';
  try {
    const repository = await getJSON('/api/repositories/' + encodeURIComponent(repositoryId));
    repositoryName.textContent = repository.FullName || repository.URL;
    document.title = repositoryName.textContent + ' - CI/CD';
    repositoryMeta.textContent = repository.URL;
    branches.replaceChildren();
    const branchList = repository.Branches || [];
    if (!branchList.length) branchStatus.textContent = 'No branches found.';
    else {
      branchStatus.textContent = branchList.length + ' branches';
      for (const branch of branchList) {
        const item = document.createElement('li');
        const button = document.createElement('button');
        button.type = 'button';
        button.className = 'branch';
        button.dataset.branch = branch.Name;
        button.textContent = branch.Name + ' (' + shortSHA(branch.Head) + ')';
        button.addEventListener('click', () => loadBranch(branch.Name));
        item.append(button);
        branches.append(item);
      }
    }
  } catch (cause) {
    repositoryName.textContent = 'Repository unavailable';
    branchStatus.textContent = '';
    showError('Could not load repository: ' + cause.message);
  }
}
loadRepository();
</script></main></body></html>`))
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

func (h Handler) repositoryAPI(writer http.ResponseWriter, request *http.Request) {
	path := strings.TrimPrefix(request.URL.Path, "/api/repositories/")
	parts := strings.Split(path, "/")
	if len(parts) == 0 || parts[0] == "" {
		http.NotFound(writer, request)
		return
	}
	repositories, err := h.Store.Repositories(request.Context())
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	var repository build.Repository
	for _, candidate := range repositories {
		if candidate.ID == parts[0] {
			repository = candidate
			break
		}
	}
	if repository.ID == "" {
		http.NotFound(writer, request)
		return
	}

	switch {
	case len(parts) == 1:
		writeJSON(writer, http.StatusOK, repository)
	case len(parts) == 2 && parts[1] == "commits":
		h.repositoryCommits(writer, request, repository)
	case len(parts) == 4 && parts[1] == "commits" && parts[3] == "builds":
		h.commitBuilds(writer, request, repository, parts[2])
	default:
		http.NotFound(writer, request)
	}
}

func (h Handler) repositoryCommits(writer http.ResponseWriter, request *http.Request, repository build.Repository) {
	branchName := request.URL.Query().Get("branch")
	if branchName == "" {
		http.Error(writer, "branch is required", http.StatusBadRequest)
		return
	}
	found := false
	for _, branch := range repository.Branches {
		if branch.Name == branchName {
			found = true
			break
		}
	}
	if !found {
		http.NotFound(writer, request)
		return
	}
	if h.Git == nil {
		http.Error(writer, "repository history is not configured", http.StatusNotImplemented)
		return
	}
	commits, err := h.Git.Commits(request.Context(), repository.URL, branchName)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if commits == nil {
		commits = []build.Commit{}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"commits": commits})
}

func (h Handler) commitBuilds(writer http.ResponseWriter, request *http.Request, repository build.Repository, commit string) {
	if !validCommitSHA(commit) {
		http.Error(writer, "invalid commit SHA", http.StatusBadRequest)
		return
	}
	runs, err := h.Store.RunsForCommit(request.Context(), repository.ID, commit)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	type buildDetail struct {
		Run    build.Run        `json:"run"`
		Stages []build.StageRun `json:"stages"`
	}
	details := make([]buildDetail, 0, len(runs))
	for _, run := range runs {
		stages, err := h.Store.Stages(request.Context(), run.ID)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		details = append(details, buildDetail{Run: run, Stages: stages})
	}
	writeJSON(writer, http.StatusOK, map[string]any{"builds": details})
}

func validCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, char := range value {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') ||
			(char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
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
