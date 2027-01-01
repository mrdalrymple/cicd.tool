package web

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"app/internal/activity"
	"app/internal/build"
	"app/internal/release"
)

func (h Handler) cancel(writer http.ResponseWriter, request *http.Request) {
	if h.Queue == nil {
		http.Error(writer, "build queue is not configured", http.StatusNotImplemented)
		return
	}
	count, err := h.Queue.CancelBuilds(request.Context())
	h.Cache.forget()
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
	// The polled routes find the repository inside the shared response.
	switch {
	case len(parts) == 2 && parts[1] == "commits":
		branch := request.URL.Query().Get("branch")
		if branch == "" {
			http.Error(writer, "branch is required", http.StatusBadRequest)
			return
		}
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.repositoryCommits(ctx, parts[0], branch)
		})
		return
	case len(parts) == 2 && parts[1] == "build-statuses":
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.buildStatuses(ctx, parts[0])
		})
		return
	case len(parts) == 4 && parts[1] == "commits" && parts[3] == "builds":
		if !validCommitSHA(parts[2]) {
			http.Error(writer, "invalid commit SHA", http.StatusBadRequest)
			return
		}
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			return h.commitBuilds(ctx, parts[0], parts[2])
		})
		return
	}
	repository, err := h.repository(request.Context(), parts[0])
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if repository.ID == "" {
		http.NotFound(writer, request)
		return
	}

	switch {
	case len(parts) == 1:
		writeJSON(writer, http.StatusOK, repository)
	default:
		http.NotFound(writer, request)
	}
}

// refreshRepository fetches a registered repository. The page asks for it when a
// repository has no branches yet, because nothing fetched it since it was added.
func (h Handler) refreshRepository(writer http.ResponseWriter, request *http.Request) {
	id := strings.TrimSuffix(strings.TrimPrefix(request.URL.Path, "/api/repositories/"), "/refresh")
	repository, err := h.repository(request.Context(), id)
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if repository.ID == "" {
		http.NotFound(writer, request)
		return
	}
	if h.Git == nil {
		http.Error(writer, "repository history is not configured", http.StatusNotImplemented)
		return
	}
	if repository, err = h.Git.Refresh(activity.NeededBy(request.Context(), "the web UI", 0), repository.URL); err == nil {
		err = h.Store.SaveRepository(request.Context(), repository)
	}
	h.Cache.forget()
	if err != nil {
		http.Error(writer, err.Error(), http.StatusBadGateway)
		return
	}
	writeJSON(writer, http.StatusOK, repository)
}

func (h Handler) repositoryCommits(ctx context.Context, repositoryID, branchName string) (any, error) {
	repository, err := h.repository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	found := false
	for _, branch := range repository.Branches {
		if branch.Name == branchName {
			found = true
			break
		}
	}
	if !found {
		return nil, httpError{http.StatusNotFound, "no such repository branch"}
	}
	if h.Git == nil {
		return nil, httpError{http.StatusNotImplemented, "repository history is not configured"}
	}
	commits, err := h.Git.Commits(ctx, repository.URL, branchName)
	if err != nil {
		return nil, err
	}
	if commits == nil {
		commits = []build.Commit{}
	}
	statuses, err := h.Store.LatestRunStatuses(ctx, repository.ID)
	if err != nil {
		return nil, err
	}
	states, err := h.jobStates(ctx, repository.URL)
	if err != nil {
		return nil, err
	}
	buildStatus := map[string]string{}
	for _, commit := range commits {
		if state := states[commit.SHA]; state == "queued" || state == "running" {
			buildStatus[commit.SHA] = state
		} else if status, ok := statuses[commit.SHA]; ok {
			buildStatus[commit.SHA] = status
		}
	}
	return map[string]any{"commits": commits, "build_status": buildStatus}, nil
}

// repository returns the registered repository with an ID, or a zero value.
func (h Handler) repository(ctx context.Context, id string) (build.Repository, error) {
	repositories, err := h.Store.Repositories(ctx)
	if err != nil {
		return build.Repository{}, err
	}
	for _, candidate := range repositories {
		if candidate.ID == id {
			return candidate, nil
		}
	}
	return build.Repository{}, nil
}

func (h Handler) jobStates(ctx context.Context, repositoryURL string) (map[string]string, error) {
	if h.Queue == nil {
		return map[string]string{}, nil
	}
	return h.Queue.BuildJobStates(ctx, repositoryURL)
}

// polledRuns bounds the runs read for the commit list's status icons.
const polledRuns = 500

// buildStatuses says how the commits of a repository are building. A queued
// or running job outranks the recorded result of an earlier build.
func (h Handler) buildStatuses(ctx context.Context, repositoryID string) (any, error) {
	repository, err := h.repository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if repository.ID == "" {
		return nil, httpError{http.StatusNotFound, "no such repository"}
	}
	statuses, err := h.Store.RecentRunStatuses(ctx, repository.ID, polledRuns)
	if err != nil {
		return nil, err
	}
	if statuses == nil {
		statuses = map[string]string{}
	}
	states, err := h.jobStates(ctx, repository.URL)
	if err != nil {
		return nil, err
	}
	for commit, state := range states {
		if state == "queued" || state == "running" {
			statuses[commit] = state
		}
	}
	return map[string]any{"build_status": statuses}, nil
}

func (h Handler) commitBuilds(ctx context.Context, repositoryID, commit string) (any, error) {
	repository, err := h.repository(ctx, repositoryID)
	if err != nil {
		return nil, err
	}
	if repository.ID == "" {
		return nil, httpError{http.StatusNotFound, "no such repository"}
	}
	runs, err := h.Store.RunsForCommit(ctx, repository.ID, commit)
	if err != nil {
		return nil, err
	}
	states, err := h.jobStates(ctx, repository.URL)
	if err != nil {
		return nil, err
	}
	state := states[commit]
	var blocked *build.BlockedBuild
	if state == "blocked" {
		all, err := h.Queue.BlockedBuilds(ctx)
		if err != nil {
			return nil, err
		}
		for _, item := range all {
			if item.RepositoryURL == repository.URL && item.Commit == commit {
				blocked = &item
				break
			}
		}
	}
	details := make([]buildDetail, 0, len(runs))
	message, problem := h.commitMessage(ctx, repository.URL, commit)
	for _, run := range runs {
		detail, err := h.buildDetail(ctx, run, repository.URL)
		if err != nil {
			return nil, err
		}
		detail.CommitMessage, detail.CommitMessageError = message, problem
		details = append(details, detail)
	}
	// The commit is described even without builds, for one about to be built.
	return map[string]any{"builds": details, "active": state != "", "state": state,
		"blocked": blocked, "commit_url": h.commitURL(repository.URL, commit),
		"commit_message": message, "commit_message_error": problem}, nil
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
	h.writeShared(writer, request, func(ctx context.Context) (any, error) {
		return h.run(ctx, id)
	})
}

func (h Handler) run(ctx context.Context, id string) (any, error) {
	runs, err := h.Store.Runs(ctx, id)
	if err != nil {
		return nil, err
	}
	if len(runs) == 0 {
		return nil, httpError{http.StatusNotFound, "no such build"}
	}
	// The repository may have been unregistered since the build ran.
	registered, err := h.repository(ctx, runs[0].Repository)
	if err != nil {
		return nil, err
	}
	var repository *runRepository
	if registered.ID != "" {
		repository = &runRepository{ID: registered.ID, FullName: registered.FullName, URL: registered.URL}
	}
	detail, err := h.buildDetail(ctx, runs[0], registered.URL)
	if err != nil {
		return nil, err
	}
	detail.CommitMessage, detail.CommitMessageError = h.commitMessage(ctx, registered.URL, runs[0].Commit)
	return struct {
		buildDetail
		Repository *runRepository `json:"repository"`
	}{buildDetail: detail, Repository: repository}, nil
}

type runRepository struct {
	ID       string `json:"id"`
	FullName string `json:"full_name"`
	URL      string `json:"url"`
}

// stageLogs answers with a stage's whole output, or, given a phase and the
// number of a chunk, with what the running phase has written since.
func (h Handler) stageLogs(writer http.ResponseWriter, request *http.Request, runID, stage string) {
	if query := request.URL.Query(); query.Has("phase") {
		after, err := strconv.Atoi(query.Get("after"))
		if err != nil || after < 0 {
			http.Error(writer, "after must be the number of a chunk, or 0", http.StatusBadRequest)
			return
		}
		h.writeShared(writer, request, func(ctx context.Context) (any, error) {
			text, next, err := h.Store.LiveLogAfter(ctx, runID, stage, query.Get("phase"), after)
			if err != nil {
				return nil, err
			}
			return map[string]any{"text": text, "next": next}, nil
		})
		return
	}
	h.writeShared(writer, request, func(ctx context.Context) (any, error) {
		logs, next, found, err := h.Store.StageLogsNow(ctx, runID, stage)
		if err != nil {
			return nil, err
		}
		if !found {
			return nil, httpError{http.StatusNotFound, "no such stage"}
		}
		return map[string]any{"logs": logs, "next": next}, nil
	})
}

func (h Handler) build(writer http.ResponseWriter, request *http.Request) {
	if h.Queue == nil {
		http.Error(writer, "build trigger is not configured", http.StatusInternalServerError)
		return
	}
	var input struct {
		RepositoryURL string `json:"repository_url"`
		Commit        string `json:"commit"`
		// RebuildReason, when present, builds the commit again even if the
		// same inputs already built. It must not be blank.
		RebuildReason *string `json:"rebuild_reason"`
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
	if input.RebuildReason != nil {
		reason, err := build.CheckRebuildReason(*input.RebuildReason)
		if err != nil {
			http.Error(writer, err.Error(), http.StatusBadRequest)
			return
		}
		triggerRequest.RebuildReason = reason
	}
	h.enqueue(writer, request, triggerRequest)
}

// releaseTags lists the release tags that did not become a release yet. The
// ones that did are found on the packages they released.
func (h Handler) releaseTags(writer http.ResponseWriter, request *http.Request) {
	h.writeShared(writer, request, func(ctx context.Context) (any, error) {
		tags, err := h.Store.ReleaseTags(ctx, "")
		if err != nil {
			return nil, err
		}
		return slices.DeleteFunc(tags, func(tag release.Tag) bool {
			return tag.Status == release.StatusExisting || tag.Status == release.StatusReleased || tag.Status == release.StatusDeleted
		}), nil
	})
}

// retryReleaseTag tries a tag again. It needs no permission of its own: whoever
// pushed the tag asked for the release.
func (h Handler) retryReleaseTag(writer http.ResponseWriter, request *http.Request) {
	var input struct {
		RepositoryURL string `json:"repository_url"`
		Promotion     string `json:"promotion"`
		Tag           string `json:"tag"`
	}
	if err := json.NewDecoder(request.Body).Decode(&input); err != nil {
		http.Error(writer, "invalid JSON request", http.StatusBadRequest)
		return
	}
	if input.RepositoryURL == "" || input.Promotion == "" || input.Tag == "" {
		http.Error(writer, "repository_url, promotion and tag are required", http.StatusBadRequest)
		return
	}
	found, err := h.Store.RetryReleaseTag(request.Context(), input.RepositoryURL, input.Promotion, input.Tag)
	h.Cache.forget()
	if err != nil {
		http.Error(writer, err.Error(), http.StatusInternalServerError)
		return
	}
	if !found {
		http.Error(writer, "no refused or failed release tag of this name", http.StatusNotFound)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func (h Handler) enqueue(writer http.ResponseWriter, request *http.Request, triggerRequest build.TriggerRequest) {
	added, err := h.Queue.EnqueueBuild(request.Context(), triggerRequest, h.QueueLimit)
	if err != nil {
		status := http.StatusInternalServerError
		if errors.Is(err, build.ErrQueueFull) {
			status = http.StatusServiceUnavailable
		} else if errors.Is(err, build.ErrNotRegistered) {
			status = http.StatusUnprocessableEntity
		} else {
			var validationErr *build.PipelineValidationError
			if errors.As(err, &validationErr) {
				status = http.StatusUnprocessableEntity
			}
		}
		http.Error(writer, err.Error(), status)
		return
	}
	// Also after a conflict, so the page sees the build that caused it.
	h.Cache.forget()
	if !added {
		http.Error(writer, "build for this commit is already queued, running, or blocked", http.StatusConflict)
		return
	}
	writer.WriteHeader(http.StatusAccepted)
}

func (h Handler) blockedBuilds(writer http.ResponseWriter, request *http.Request) {
	h.writeShared(writer, request, func(ctx context.Context) (any, error) {
		blocked := []build.BlockedBuild{}
		if h.Queue == nil {
			return blocked, nil
		}
		return h.Queue.BlockedBuilds(ctx)
	})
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
	h.Cache.forget()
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
