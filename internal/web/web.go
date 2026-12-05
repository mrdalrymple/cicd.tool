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
	HasActiveBuild(context.Context, string, string) (bool, error)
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
	case (request.URL.Path == "/builds" || strings.HasPrefix(request.URL.Path, "/builds/")) &&
		request.Method == http.MethodGet:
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
body{font:16px system-ui,sans-serif;max-width:1250px;margin:2rem auto;padding:0 1rem;color:#222}
button,input{font:inherit}
.repository-explorer{display:grid;grid-template-columns:repeat(3,minmax(0,1fr));gap:1rem}
.explorer-panel{min-width:0;border:1px solid #ddd;border-radius:.4rem;padding:.75rem}
.explorer-panel h2{font-size:1.1rem;margin:.1rem 0 .75rem}
.explorer-panel[hidden],#builds-section[hidden]{display:none}
.repository-filter{box-sizing:border-box;width:100%;margin-bottom:.5rem;padding:.4rem}
.scroll-list{max-height:60vh;overflow:auto}
.repository-list,.branch-list,.commit-list{display:flex;flex-direction:column;gap:.35rem;margin:0;padding:0;list-style:none}
.repository-row{display:flex;align-items:center;gap:.2rem}
.repository-select,.branch,.commit{min-width:0;padding:.5rem;text-align:left;color:#2463a6;border:1px solid transparent;border-radius:.25rem;background:none;cursor:pointer}
.repository-select,.branch{width:100%;overflow-wrap:anywhere}
.repository-select{flex:1}
.commit-list li{display:flex;flex-direction:column}
.commit{width:100%;overflow-wrap:anywhere}
.repository-select:hover,.branch:hover,.commit:hover{background:#f2f6fb}
button[aria-pressed=true]{font-weight:700;background:#e8f0fa;border-color:#9bb9dc}
.repository-actions{display:inline-flex;gap:.15rem;flex:none}
.repository-actions button,.repository-actions a{display:inline-flex;align-items:center;justify-content:center;width:2rem;height:2rem;padding:.2rem;border:0;border-radius:.25rem;background:none;color:inherit;cursor:pointer}
.repository-actions button:hover,.repository-actions a:hover{color:#2463a6;background:#f2f6fb}
.repository-actions svg{width:1rem;height:1rem}
.metadata{color:#555;font-size:.85rem}
#error{color:#a00}
#builds-section{margin-top:1.25rem}
article{border:1px solid #ddd;border-radius:.35rem;padding:.75rem;margin:.75rem 0}
.stage-phases{margin:.5rem 0 0;padding-left:1.5rem}
.stage-phase{margin:.4rem 0}
.stage-phase-error,.build-error{color:#a00}
#start-build{margin:.5rem 0}
@media(max-width:850px){.repository-explorer{grid-template-columns:1fr}.scroll-list{max-height:18rem}}
</style></head><body>`))
	if h.ShowInfo {
		writeNavigation(writer, "builds")
	}
	_, _ = writer.Write([]byte(`<main><h1>CI/CD</h1>
<p id="error" role="status"></p>
<div class="repository-explorer">
<section class="explorer-panel" aria-labelledby="repositories-heading">
<h2 id="repositories-heading">Repositories</h2>
<label for="repository-filter">Filter repositories</label>
<input id="repository-filter" class="repository-filter" type="search" autocomplete="off">
<p id="repository-status" role="status">Loading repositories...</p>
<div class="scroll-list"><ul id="repositories" class="repository-list"></ul></div>
</section>
<section id="branches-panel" class="explorer-panel" aria-labelledby="branches-heading" hidden>
<h2 id="branches-heading">Branches</h2><p id="branches-status" role="status"></p>
<div class="scroll-list"><ul id="branches" class="branch-list"></ul></div>
</section>
<section id="commits-panel" class="explorer-panel" aria-labelledby="commits-heading" hidden>
<h2 id="commits-heading">Commits</h2><p id="commits-status" role="status"></p>
<div class="scroll-list"><ul id="commits" class="commit-list"></ul></div>
</section>
</div>
<section id="builds-section" hidden><h2>Builds for <code id="selected-commit"></code></h2>
<button id="start-build" type="button" hidden>Build this commit</button>
<p id="builds-status" role="status"></p><div id="builds"></div></section>
<script>
const status = document.getElementById('repository-status');
const list = document.getElementById('repositories');
const error = document.getElementById('error');
const filter = document.getElementById('repository-filter');
const branchesPanel = document.getElementById('branches-panel');
const branches = document.getElementById('branches');
const branchesStatus = document.getElementById('branches-status');
const commitsPanel = document.getElementById('commits-panel');
const commits = document.getElementById('commits');
const commitsStatus = document.getElementById('commits-status');
const buildsSection = document.getElementById('builds-section');
const buildsStatus = document.getElementById('builds-status');
const builds = document.getElementById('builds');
const startBuildButton = document.getElementById('start-build');
let repositories = [];
let selectedRepository;
let selectedBranch = '';
let selectedCommitSHA = '';
let branchRequest = 0;
let buildRequest = 0;
const commitsPerPage = 20;
let visibleCommitCount = commitsPerPage;
function shortSHA(sha) { return sha ? sha.slice(0, 12) : ''; }
function phaseLabel(name) {
  return ({
    container_setup: 'Container setup (image/Dockerfile)',
    inbox_transfer: 'Inbox artifact transfer',
    stage_run: 'Build steps',
    output_stashing: 'Stage output stashing',
    artifact_stashing: 'Artifact stashing'
  })[name] || name.replaceAll('_', ' ');
}
function updateSelectionURL(repositoryID, branch, commit) {
  const url = new URL(location.href);
  let path = '/';
  if (repositoryID) {
    path = '/builds/' + encodeURIComponent(repositoryID);
    if (branch) path += '/branches/' + encodeURIComponent(branch);
    if (commit) path += '/commits/' + encodeURIComponent(commit);
  }
  url.pathname = path;
  url.search = '';
  url.hash = '';
  if (url.href !== location.href) history.pushState({}, '', url);
}
function clearBuilds() {
  buildRequest++;
  buildsSection.hidden = true;
  document.getElementById('selected-commit').textContent = '';
  selectedCommitSHA = '';
  startBuildButton.hidden = true;
  startBuildButton.disabled = false;
  buildsStatus.textContent = '';
  builds.replaceChildren();
}
function clearSelection() {
  selectedRepository = undefined;
  selectedBranch = '';
  branchRequest++;
  clearBuilds();
  branchesPanel.hidden = true;
  branches.replaceChildren();
  branchesStatus.textContent = '';
  commitsPanel.hidden = true;
  commits.replaceChildren();
  commitsStatus.textContent = '';
  error.textContent = '';
  renderRepositories();
}
function renderRepositories() {
  list.replaceChildren();
  const query = filter.value.trim().toLocaleLowerCase();
  const visible = repositories.filter(repository =>
    (repository.FullName || repository.URL).toLocaleLowerCase().includes(query));
  for (const repository of visible) {
    const item = document.createElement('li');
    item.className = 'repository-row';
    const select = document.createElement('button');
    select.type = 'button';
    select.className = 'repository-select';
    select.textContent = repository.FullName || repository.URL;
    select.setAttribute('aria-pressed', String(repository.ID === (selectedRepository && selectedRepository.ID)));
    select.addEventListener('click', () => selectRepository(repository));

    const actions = document.createElement('span');
    actions.className = 'repository-actions';
    const copy = document.createElement('button');
    copy.type = 'button';
    copy.title = 'Copy repository URL';
    copy.setAttribute('aria-label', 'Copy repository URL');
    copy.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><rect x="8" y="8" width="13" height="13" rx="2"></rect><path d="M16 8V5a2 2 0 0 0-2-2H5a2 2 0 0 0-2 2v9a2 2 0 0 0 2 2h3"></path></svg>';
    copy.addEventListener('click', async () => {
      try {
        await navigator.clipboard.writeText(repository.URL);
        error.textContent = '';
      } catch (cause) {
        error.textContent = 'Could not copy repository URL: ' + cause.message;
      }
    });

    const open = document.createElement('a');
    open.href = repository.URL;
    open.target = '_blank';
    open.rel = 'noopener noreferrer';
    open.title = 'Open repository in new tab';
    open.setAttribute('aria-label', 'Open repository in new tab');
    open.innerHTML = '<svg viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true"><path d="M14 3h7v7"></path><path d="M10 14 21 3"></path><path d="M21 13v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2h6"></path></svg>';
    actions.append(copy, open);
    item.append(select, actions);
    list.append(item);
  }
  if (!visible.length && repositories.length) status.textContent = 'No repositories match that filter.';
  else status.textContent = repositories.length + ' repositories';
}
function selectRepository(repository, updateHistory = true) {
  selectedRepository = repository;
  selectedBranch = '';
  if (updateHistory) updateSelectionURL(repository.ID, '', '');
  branchRequest++;
  clearBuilds();
  commitsPanel.hidden = true;
  commits.replaceChildren();
  commitsStatus.textContent = '';
  branchesPanel.hidden = false;
  branches.replaceChildren();
  const branchList = repository.Branches || [];
  branchesStatus.textContent = branchList.length ? branchList.length + ' branches' : 'No branches found.';
  for (const branch of branchList) {
    const item = document.createElement('li');
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'branch';
    button.textContent = branch.Name;
    button.setAttribute('aria-pressed', 'false');
    button.addEventListener('click', () => loadBranch(branch.Name));
    item.append(button);
    branches.append(item);
  }
  renderRepositories();
}
async function getJSON(url) {
  const response = await fetch(url);
  if (!response.ok) throw new Error('Request failed (' + response.status + ')');
  return response.json();
}
async function loadBranch(branch, updateHistory = true) {
  const request = ++branchRequest;
  selectedBranch = branch;
  if (updateHistory) updateSelectionURL(selectedRepository.ID, branch, '');
  clearBuilds();
  commitsPanel.hidden = false;
  commits.replaceChildren();
  commitsStatus.textContent = 'Loading commits...';
  for (const button of branches.querySelectorAll('button.branch')) {
    button.setAttribute('aria-pressed', String(button.textContent === branch));
  }
  try {
    const data = await getJSON('/api/repositories/' + encodeURIComponent(selectedRepository.ID) +
      '/commits?branch=' + encodeURIComponent(branch));
    if (request !== branchRequest) return null;
    if (!data.commits.length) {
      commitsStatus.textContent = 'No commits found on this branch.';
      return data.commits;
    }
    visibleCommitCount = commitsPerPage;
    renderCommits(data.commits);
    return data.commits;
  } catch (cause) {
    if (request !== branchRequest) return null;
    commitsStatus.textContent = 'Could not load commits: ' + cause.message;
    return null;
  }
}
function renderCommits(commitList) {
  commits.replaceChildren();
  commitsStatus.textContent = 'Showing the latest ' +
    Math.min(visibleCommitCount, commitList.length) + ' of ' + commitList.length +
    ' commits (up to 100 loaded).';
  for (const commit of commitList.slice(0, visibleCommitCount)) {
    const item = document.createElement('li');
    const button = document.createElement('button');
    button.type = 'button';
    button.className = 'commit';
    button.dataset.sha = commit.sha;
    button.textContent = shortSHA(commit.sha) + ' - ' + commit.message;
    button.title = commit.message;
    button.setAttribute('aria-pressed', 'false');
    button.addEventListener('click', () => loadBuilds(commit.sha));
    const detail = document.createElement('span');
    detail.className = 'metadata';
    detail.textContent = (commit.author || 'Unknown author') + ' · ' +
      new Date(commit.authored_at).toLocaleString();
    item.append(button, detail);
    commits.append(item);
  }
  if (visibleCommitCount < commitList.length) {
    const item = document.createElement('li');
    const more = document.createElement('button');
    more.type = 'button';
    more.textContent = 'Show 20 more commits';
    more.addEventListener('click', () => {
      visibleCommitCount += commitsPerPage;
      renderCommits(commitList);
    });
    item.append(more);
    commits.append(item);
  }
}
async function loadBuilds(sha, updateHistory = true) {
  const request = ++buildRequest;
  selectedCommitSHA = sha;
  if (updateHistory) updateSelectionURL(selectedRepository.ID, selectedBranch, sha);
  startBuildButton.hidden = true;
  startBuildButton.disabled = false;
  document.getElementById('selected-commit').textContent = shortSHA(sha);
  buildsSection.hidden = false;
  builds.replaceChildren();
  buildsStatus.textContent = 'Loading builds...';
  for (const button of commits.querySelectorAll('button.commit')) {
    button.setAttribute('aria-pressed', String(button.dataset.sha === sha));
  }
  try {
    const data = await getJSON('/api/repositories/' + encodeURIComponent(selectedRepository.ID) +
      '/commits/' + encodeURIComponent(sha) + '/builds');
    if (request !== buildRequest) return;
    if (!data.builds.length) {
      if (data.active) {
        buildsStatus.textContent = 'A build for this commit is already queued or running.';
      } else {
        buildsStatus.textContent = 'No builds recorded for this commit.';
        startBuildButton.hidden = false;
      }
      return;
    }
    buildsStatus.textContent = data.active
      ? 'A build for this commit is already queued or running.'
      : '';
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
        runError.className = 'build-error';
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
        const stageList = document.createElement('div');
        for (const stage of build.stages) {
          const item = document.createElement('details');
          item.open = stage.Status === 'failed';
          const summary = document.createElement('summary');
          summary.textContent = stage.Name + ': ' + stage.Status +
            (stage.StartedAt ? ' (started ' + new Date(stage.StartedAt).toLocaleString() +
              (stage.FinishedAt ? ', finished ' + new Date(stage.FinishedAt).toLocaleString() : '') + ')' : '') +
            (stage.OutputHash ? ' (output ' + stage.OutputHash + ')' : '');
          item.append(summary);
          const phaseList = document.createElement('ul');
          phaseList.className = 'stage-phases';
          for (const phase of stage.Phases || []) {
            const phaseItem = document.createElement('li');
            phaseItem.className = 'stage-phase stage-phase-' + phase.status;
            const phaseTitle = document.createElement('strong');
            phaseTitle.textContent = phaseLabel(phase.name) + ': ' + phase.status;
            phaseItem.append(phaseTitle);
            if (phase.detail) {
              const detail = document.createElement('div');
              detail.textContent = phase.detail;
              phaseItem.append(detail);
            }
            if (phase.error) {
              const phaseError = document.createElement('div');
              phaseError.className = 'stage-phase-error';
              phaseError.textContent = 'Error: ' + phase.error;
              phaseItem.append(phaseError);
            }
            phaseList.append(phaseItem);
          }
          if (stage.Phases && stage.Phases.length) item.append(phaseList);
          if (stage.Error) {
            const stageError = document.createElement('p');
            stageError.className = 'stage-phase-error';
            stageError.textContent = 'Stage error: ' + stage.Error;
            item.append(stageError);
          }
          stageList.append(item);
        }
        card.append(stageTitle, stageList);
      }
      builds.append(card);
    }
  } catch (cause) {
    if (request !== buildRequest) return;
    buildsStatus.textContent = 'Could not load builds: ' + cause.message;
  }
}
async function enqueueBuild(sha, request) {
  startBuildButton.disabled = true;
  buildsStatus.textContent = 'Queueing build...';
  try {
    const response = await fetch('/api/builds', {
      method: 'POST',
      headers: {'Content-Type': 'application/json'},
      body: JSON.stringify({repository_url: selectedRepository.URL, commit: sha})
    });
    if (!response.ok) {
      if (response.status === 409) {
        if (request !== buildRequest) return;
        buildsStatus.textContent = 'A build for this commit is already queued or running.';
        startBuildButton.hidden = true;
        return;
      }
      const message = (await response.text()).trim();
      throw new Error(message || 'Request failed (' + response.status + ')');
    }
    if (request !== buildRequest) return;
    buildsStatus.textContent = 'Build queued.';
    startBuildButton.hidden = true;
  } catch (cause) {
    if (request !== buildRequest) return;
    buildsStatus.textContent = 'Could not start build: ' + cause.message;
    startBuildButton.disabled = false;
  }
}
startBuildButton.addEventListener('click', () => {
  if (selectedRepository && selectedCommitSHA) {
    enqueueBuild(selectedCommitSHA, buildRequest);
  }
});
async function restoreSelectionFromURL() {
  error.textContent = '';
  let pathSegments;
  try {
    pathSegments = location.pathname.split('/').filter(Boolean).map(decodeURIComponent);
  } catch {
    clearSelection();
    error.textContent = 'The URL contains an invalid path.';
    return;
  }
  if (!pathSegments.length) {
    clearSelection();
    return;
  }
  const [route, repositoryID, branchesRoute, branch, commitsRoute, commit] = pathSegments;
  if (route !== 'builds' || !repositoryID ||
      (pathSegments.length !== 2 &&
       !(pathSegments.length === 4 && branchesRoute === 'branches' && branch) &&
       !(pathSegments.length === 6 && branchesRoute === 'branches' && branch &&
         commitsRoute === 'commits' && commit))) {
    clearSelection();
    error.textContent = 'The URL selection is invalid.';
    return;
  }
  const repository = repositories.find(candidate => candidate.ID === repositoryID);
  if (!repository) {
    clearSelection();
    error.textContent = 'The repository in this URL is not available.';
    return;
  }
  selectRepository(repository, false);
  if (!branch) return;
  if (!(repository.Branches || []).some(candidate => candidate.Name === branch)) {
    commitsPanel.hidden = false;
    commitsStatus.textContent = 'The branch in this URL is not available.';
    return;
  }
  const branchCommits = await loadBranch(branch, false);
  if (!branchCommits || !commit) return;
  if (!/^(?:[0-9a-f]{40}|[0-9a-f]{64})$/i.test(commit)) {
    buildsSection.hidden = false;
    buildsStatus.textContent = 'The URL contains an invalid commit SHA.';
    return;
  }
  loadBuilds(commit, false);
}
window.addEventListener('popstate', restoreSelectionFromURL);
filter.addEventListener('input', renderRepositories);
fetch('/api/repositories')
  .then(response => {
    if (!response.ok) throw new Error('Request failed (' + response.status + ')');
    return response.json();
  }).then(data => {
    repositories = data;
    if (repositories.length === 0) {
      status.textContent = 'No repositories registered. Add one with cicd repo add.';
      return;
    }
    renderRepositories();
    restoreSelectionFromURL();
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
.stage-phases{margin:.5rem 0 0;padding-left:1.5rem}
.stage-phase{margin:.4rem 0}
.stage-phase-error,.build-error{color:#a00}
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
function phaseLabel(name) {
  return ({
    container_setup: 'Container setup (image/Dockerfile)',
    inbox_transfer: 'Inbox artifact transfer',
    stage_run: 'Build steps',
    output_stashing: 'Stage output stashing',
    artifact_stashing: 'Artifact stashing'
  })[name] || name.replaceAll('_', ' ');
}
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
        runError.className = 'build-error';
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
        const stageList = document.createElement('div');
        for (const stage of build.stages) {
          const item = document.createElement('details');
          item.open = stage.Status === 'failed';
          const summary = document.createElement('summary');
          summary.textContent = stage.Name + ': ' + stage.Status +
            (stage.StartedAt ? ' (started ' + new Date(stage.StartedAt).toLocaleString() +
              (stage.FinishedAt ? ', finished ' + new Date(stage.FinishedAt).toLocaleString() : '') + ')' : '') +
            (stage.OutputHash ? ' (output ' + stage.OutputHash + ')' : '');
          item.append(summary);
          const phaseList = document.createElement('ul');
          phaseList.className = 'stage-phases';
          for (const phase of stage.Phases || []) {
            const phaseItem = document.createElement('li');
            phaseItem.className = 'stage-phase stage-phase-' + phase.status;
            const phaseTitle = document.createElement('strong');
            phaseTitle.textContent = phaseLabel(phase.name) + ': ' + phase.status;
            phaseItem.append(phaseTitle);
            if (phase.detail) {
              const detail = document.createElement('div');
              detail.textContent = phase.detail;
              phaseItem.append(detail);
            }
            if (phase.error) {
              const phaseError = document.createElement('div');
              phaseError.className = 'stage-phase-error';
              phaseError.textContent = 'Error: ' + phase.error;
              phaseItem.append(phaseError);
            }
            phaseList.append(phaseItem);
          }
          if (stage.Phases && stage.Phases.length) item.append(phaseList);
          if (stage.Error) {
            const stageError = document.createElement('p');
            stageError.className = 'stage-phase-error';
            stageError.textContent = 'Stage error: ' + stage.Error;
            item.append(stageError);
          }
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
	active := false
	if h.Queue != nil {
		active, err = h.Queue.HasActiveBuild(request.Context(), repository.URL, commit)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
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
	writeJSON(writer, http.StatusOK, map[string]any{"builds": details, "active": active})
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
	added, err := h.Queue.EnqueueBuild(request.Context(), triggerRequest, h.QueueLimit)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, build.ErrQueueFull) {
			status = http.StatusServiceUnavailable
		} else {
			var validationErr *build.PipelineValidationError
			if errors.As(err, &validationErr) {
				status = http.StatusUnprocessableEntity
			}
		}
		http.Error(writer, err.Error(), status)
		return
	}
	if !added {
		http.Error(writer, "build for this commit is already queued or running", http.StatusConflict)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
