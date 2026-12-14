package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"app/internal/build"
)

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
	statuses, err := h.Store.LatestRunStatuses(request.Context(), repository.ID)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	buildStatus := map[string]string{}
	for _, commit := range commits {
		if status, ok := statuses[commit.SHA]; ok {
			buildStatus[commit.SHA] = status
		}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"commits": commits, "build_status": buildStatus})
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
	var blocked *build.BlockedBuild
	if h.Queue != nil {
		active, err = h.Queue.HasActiveBuild(request.Context(), repository.URL, commit)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		all, err := h.Queue.BlockedBuilds(request.Context())
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		for _, item := range all {
			if item.RepositoryURL == repository.URL && item.Commit == commit {
				blocked = &item
				break
			}
		}
	}
	details := make([]buildDetail, 0, len(runs))
	for _, run := range runs {
		detail, err := h.buildDetail(request.Context(), run, repository.URL)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
		details = append(details, detail)
	}
	// Offered even without builds, for the commit about to be built.
	commitURL, err := h.commitURL(repository.URL, commit)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK, map[string]any{"builds": details, "active": active, "blocked": blocked, "commit_url": commitURL})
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
	if parts := strings.Split(id, "/"); len(parts) == 4 && parts[1] == "stages" && parts[3] == "logs" {
		h.stageLogs(writer, request, parts[0], parts[2])
		return
	}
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
	repositories, err := h.Store.Repositories(request.Context())
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	// The repository may have been unregistered since the build ran.
	var repository *runRepository
	repositoryURL := ""
	for _, candidate := range repositories {
		if candidate.ID == runs[0].Repository {
			repository = &runRepository{ID: candidate.ID, FullName: candidate.FullName, URL: candidate.URL}
			repositoryURL = candidate.URL
			break
		}
	}
	detail, err := h.buildDetail(request.Context(), runs[0], repositoryURL)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	writeJSON(writer, http.StatusOK, struct {
		buildDetail
		Repository *runRepository `json:"repository"`
	}{buildDetail: detail, Repository: repository})
}

type runRepository struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
	URL      string `json:"url"`
}

func (h Handler) stageLogs(writer http.ResponseWriter, request *http.Request, runID, stage string) {
	logs, found, err := h.Store.StageLogs(request.Context(), runID, stage)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		http.NotFound(writer, request)
		return
	}
	if logs == nil {
		logs = map[string]string{}
	}
	writeJSON(writer, http.StatusOK, map[string]any{"logs": logs})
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
		http.Error(writer, "build for this commit is already queued, running, or blocked", http.StatusConflict)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func (h Handler) blockedBuilds(writer http.ResponseWriter, request *http.Request) {
	blocked := []build.BlockedBuild{}
	if h.Queue != nil {
		var err error
		if blocked, err = h.Queue.BlockedBuilds(request.Context()); err != nil {
			http.Error(writer, err.Error(), http.StatusInternalServerError)
			return
		}
	}
	writeJSON(writer, http.StatusOK, blocked)
}

func (h Handler) resolveBlocked(
	writer http.ResponseWriter,
	request *http.Request,
	resolve func(context.Context, string, string) (bool, error),
) {
	var input struct {
		RepositoryURL string `json:"repository_url"`
		Commit        string `json:"commit"`
	}
	if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
		http.Error(writer, "invalid JSON request", http.StatusBadRequest)
		return
	}
	if input.RepositoryURL == "" || input.Commit == "" {
		http.Error(writer, "repository_url and commit are required", http.StatusBadRequest)
		return
	}
	found, err := resolve(request.Context(), input.RepositoryURL, input.Commit)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(writer, "no blocked build for this commit", http.StatusNotFound)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func writeJSON(writer http.ResponseWriter, status int, value any) {
	writer.Header().Set("Content-Type", "application/json")
	writer.WriteHeader(status)
	_ = json.NewEncoder(writer).Encode(value)
}
