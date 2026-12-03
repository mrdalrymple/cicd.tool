package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"time"

	"cicd/internal/pipeline"
)

var ErrQueueFull = errors.New("build queue is full")

type Repository struct {
	ID        string
	URL       string
	FullName  string
	Branches  []Branch
	UpdatedAt time.Time
}

type Branch struct {
	Name string
	Head string
}

type Commit struct {
	SHA        string    `json:"sha"`
	Message    string    `json:"message"`
	Author     string    `json:"author"`
	AuthoredAt time.Time `json:"authored_at"`
}

type TriggerRequest struct {
	RepositoryURL string
	Ref           string
	Commit        string
	EventID       string
	EventType     string
	Trigger       string
	Retry         bool
}

type QueueStats struct {
	Queued    int `json:"queued"`
	Running   int `json:"running"`
	Succeeded int `json:"succeeded"`
	Failed    int `json:"failed"`
	Cancelled int `json:"cancelled"`
}

type BuildStartBucket struct {
	Weekday string `json:"weekday"`
	Hour    int    `json:"hour"`
	Count   int    `json:"count"`
}

type OperationalStats struct {
	WindowStart             time.Time          `json:"window_start"`
	Queue                   QueueStats         `json:"queue"`
	QueueLimit              int                `json:"queue_limit"`
	BuildStartsByHour       []BuildStartBucket `json:"build_starts_by_hour"`
	AverageQueueTimeSeconds float64            `json:"average_queue_time_seconds"`
	QueueWaitSamples        int                `json:"queue_wait_samples"`
	Events                  []Event            `json:"events"`
}

type Event struct {
	ID         int64     `json:"id"`
	Kind       string    `json:"kind"`
	Message    string    `json:"message"`
	CurrentSHA string    `json:"current_sha,omitempty"`
	UpdatedSHA string    `json:"updated_sha,omitempty"`
	OccurredAt time.Time `json:"occurred_at"`
}

type Run struct {
	ID                string
	Repository        string
	Commit            string
	Status            string
	Trigger           string
	StartedAt         time.Time
	FinishedAt        time.Time
	Error             string
	Attempts          int
	EffectiveIdentity string
}

type StageRun struct {
	RunID      string
	Name       string
	Status     string
	StartedAt  time.Time
	FinishedAt time.Time
	Error      string
	OutputHash string
}

type Store interface {
	SaveRepository(context.Context, Repository) error
	Repositories(context.Context) ([]Repository, error)
	RepositoryByURL(context.Context, string) (Repository, error)
	SaveRun(context.Context, Run) error
	SaveStage(context.Context, StageRun) error
	Runs(context.Context, string) ([]Run, error)
	Stages(context.Context, string) ([]StageRun, error)
	ClaimDelivery(context.Context, string) (bool, error)
}

type RepositoryGit interface {
	Refresh(context.Context, string) (Repository, error)
	EnsureCommit(context.Context, string, string) error
	Checkout(context.Context, string, string, string) error
}

type Docker interface {
	CheckBuildReadiness(context.Context) error
	Build(context.Context, string, string, string) error
	Run(context.Context, string, string, string, []string) error
}

type ArtifactStore interface {
	Store(context.Context, string, string) (string, string, error)
}

type Service struct {
	Workspace string
	Store     Store
	Git       RepositoryGit
	Docker    Docker
	Artifacts ArtifactStore
	Now       func() time.Time
}

func (s *Service) CheckBuildReadiness(ctx context.Context) error {
	if s.Docker == nil {
		return fmt.Errorf("build service dependencies are not configured")
	}
	return s.Docker.CheckBuildReadiness(ctx)
}

func (s *Service) RefreshRepository(ctx context.Context, repositoryURL string) (Repository, error) {
	if s.Store == nil || s.Git == nil {
		return Repository{}, fmt.Errorf("repository refresh dependencies are not configured")
	}
	repo, err := s.Git.Refresh(ctx, repositoryURL)
	if err != nil {
		return Repository{}, fmt.Errorf("refresh Git repository: %w", err)
	}
	if repo.ID == "" || repo.URL == "" || repo.FullName == "" {
		return Repository{}, fmt.Errorf("Git repository adapter returned incomplete repository metadata")
	}
	if repo.UpdatedAt.IsZero() {
		repo.UpdatedAt = s.now()
	}
	if err := s.Store.SaveRepository(ctx, repo); err != nil {
		return Repository{}, fmt.Errorf("cache refreshed repository: %w", err)
	}
	return repo, nil
}

func (s *Service) Trigger(ctx context.Context, repoURL, commit, trigger string) (Run, error) {
	return s.TriggerRequest(ctx, TriggerRequest{
		RepositoryURL: repoURL,
		Commit:        commit,
		Trigger:       trigger,
	})
}

func (s *Service) TriggerRequest(ctx context.Context, request TriggerRequest) (Run, error) {
	if s.Store == nil || s.Git == nil || s.Docker == nil || s.Artifacts == nil {
		return Run{}, fmt.Errorf("build service dependencies are not configured")
	}
	repo, err := s.Store.RepositoryByURL(ctx, request.RepositoryURL)
	if err != nil {
		repositories, listErr := s.Store.Repositories(ctx)
		if listErr != nil {
			return Run{}, fmt.Errorf("find repository: %v; list repositories: %w", err, listErr)
		}
		for _, candidate := range repositories {
			if normalizeRepositoryURL(candidate.URL) == normalizeRepositoryURL(request.RepositoryURL) {
				repo = candidate
				err = nil
				break
			}
		}
		if err != nil {
			return Run{}, fmt.Errorf("find repository: %w", err)
		}
	}
	if !validCommit(request.Commit) {
		return Run{}, fmt.Errorf("commit must be a full 40- or 64-character hexadecimal SHA")
	}
	repo, err = s.RefreshRepository(ctx, repo.URL)
	if err != nil {
		return Run{}, err
	}
	if err := s.Git.EnsureCommit(ctx, repo.URL, request.Commit); err != nil {
		return Run{}, fmt.Errorf("ensure requested commit is available: %w", err)
	}
	trigger := request.Trigger
	if trigger == "" {
		trigger = "manual"
	}
	started := s.now()
	idBytes := make([]byte, 16)
	if _, err := rand.Read(idBytes); err != nil {
		return Run{}, fmt.Errorf("generate run ID: %w", err)
	}
	run := Run{
		ID:         hex.EncodeToString(idBytes),
		Repository: repo.ID,
		Commit:     request.Commit,
		Status:     "running",
		Trigger:    trigger,
		StartedAt:  started,
		Attempts:   1,
	}
	if request.Retry {
		if runs, runErr := s.Store.Runs(ctx, ""); runErr == nil {
			for _, previous := range runs {
				if previous.Repository == repo.ID && previous.Commit == request.Commit && previous.Attempts >= run.Attempts {
					run.Attempts = previous.Attempts + 1
				}
			}
		}
	}
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, fmt.Errorf("record run: %w", err)
	}
	err = s.execute(ctx, repo, &run)
	run.FinishedAt = s.now()
	if err != nil {
		run.Status = "failed"
		run.Error = err.Error()
	} else {
		run.Status = "succeeded"
	}
	if saveErr := s.Store.SaveRun(ctx, run); saveErr != nil {
		if err != nil {
			return run, fmt.Errorf("%v; record final run state: %w", err, saveErr)
		}
		return run, fmt.Errorf("record final run state: %w", saveErr)
	}
	return run, err
}

func (s *Service) execute(ctx context.Context, repo Repository, run *Run) (returnErr error) {
	if strings.TrimSpace(s.Workspace) == "" {
		return fmt.Errorf("build workspace is not configured")
	}
	root, err := os.MkdirTemp(s.Workspace, "run-"+safeName(run.ID)+"-")
	if err != nil {
		return fmt.Errorf("create run workspace: %w", err)
	}
	defer func() {
		if err := os.RemoveAll(root); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove run workspace: %w", err))
		}
	}()
	checkout := filepath.Join(root, "checkout")
	if err := s.Git.Checkout(ctx, repo.URL, run.Commit, checkout); err != nil {
		return fmt.Errorf("checkout source: %w", err)
	}
	pipelineFile, err := os.Open(filepath.Join(checkout, ".cicd", "pipeline.yaml"))
	if err != nil {
		return fmt.Errorf("open .cicd/pipeline.yaml: %w", err)
	}
	spec, order, loadErr := pipeline.Load(pipelineFile)
	closeErr := pipelineFile.Close()
	if loadErr != nil {
		return fmt.Errorf("load pipeline: %w", loadErr)
	}
	if closeErr != nil {
		return fmt.Errorf("close pipeline file: %w", closeErr)
	}
	outputs := make(map[string]string, len(spec.Stages))
	for position, name := range order {
		stage := spec.Stages[name]
		stageRun := StageRun{RunID: run.ID, Name: name, Status: "running", StartedAt: s.now()}
		if err := s.Store.SaveStage(ctx, stageRun); err != nil {
			return fmt.Errorf("record stage %q start: %w", name, err)
		}
		outputHash, stagePath, stageErr := s.executeStage(ctx, root, checkout, run.ID, name, stage, outputs)
		stageRun.FinishedAt = s.now()
		if stageErr != nil {
			stageRun.Status = "failed"
			stageRun.Error = stageErr.Error()
		} else {
			stageRun.Status = "succeeded"
			stageRun.OutputHash = outputHash
			outputs[name] = stagePath
		}
		if err := s.Store.SaveStage(ctx, stageRun); err != nil {
			return fmt.Errorf("record stage %q result: %w", name, err)
		}
		if stageErr != nil {
			for _, skippedName := range order[position+1:] {
				skipped := StageRun{
					RunID:      run.ID,
					Name:       skippedName,
					Status:     "skipped",
					StartedAt:  s.now(),
					FinishedAt: s.now(),
					Error:      "run stopped after an earlier stage failed",
				}
				if err := s.Store.SaveStage(ctx, skipped); err != nil {
					return fmt.Errorf("stage %q failed: %v; record skipped stage %q: %w", name, stageErr, skippedName, err)
				}
			}
			return fmt.Errorf("stage %q: %w", name, stageErr)
		}
	}
	for name, artifact := range spec.Artifacts {
		artifactRoot := filepath.Join(root, "artifact-"+safeName(name))
		if err := os.MkdirAll(artifactRoot, 0o700); err != nil {
			return fmt.Errorf("create artifact %q: %w", name, err)
		}
		for _, file := range artifact.Files {
			stageName, sourcePattern, ok := strings.Cut(file.From, "/")
			if !ok {
				stageName = file.From
				sourcePattern = "."
			}
			stageOutput, exists := outputs[stageName]
			if !exists {
				return fmt.Errorf("artifact %q references unknown stage output %q", name, stageName)
			}
			if err := ensureRelative(sourcePattern); err != nil {
				return fmt.Errorf("artifact %q source path: %w", name, err)
			}
			destinationName := strings.TrimPrefix(filepath.ToSlash(file.To), "/")
			if err := ensureRelative(destinationName); err != nil {
				return fmt.Errorf("artifact %q destination path: %w", name, err)
			}
			matches, err := filepath.Glob(filepath.Join(stageOutput, filepath.FromSlash(sourcePattern)))
			if err != nil {
				return fmt.Errorf("artifact %q source pattern %q: %w", name, sourcePattern, err)
			}
			if len(matches) == 0 {
				return fmt.Errorf("artifact %q source pattern %q matched no files", name, sourcePattern)
			}
			for _, match := range matches {
				destination := filepath.Join(artifactRoot, filepath.FromSlash(destinationName))
				if info, err := os.Stat(match); err != nil {
					return fmt.Errorf("inspect artifact source: %w", err)
				} else if info.IsDir() || strings.HasSuffix(file.To, "/") || strings.HasSuffix(file.To, "\\") ||
					destinationName == "" || strings.ContainsAny(sourcePattern, "*?[") {
					destination = filepath.Join(destination, filepath.Base(match))
				}
				if err := copyPath(match, destination); err != nil {
					return fmt.Errorf("collect artifact %q: %w", name, err)
				}
			}
		}
		if _, _, err := s.Artifacts.Store(ctx, filepath.Join(run.ID, "artifacts", name), artifactRoot); err != nil {
			return fmt.Errorf("store artifact %q: %w", name, err)
		}
	}
	return nil
}

func (s *Service) executeStage(ctx context.Context, root, checkout, runID, name string, stage pipeline.Stage, outputs map[string]string) (string, string, error) {
	stageRoot := filepath.Join(root, "stage-"+safeName(name))
	source := filepath.Join(stageRoot, "source")
	if err := copySourceTree(checkout, source); err != nil {
		return "", "", fmt.Errorf("prepare isolated source: %w", err)
	}
	inboxRoot := filepath.Join(stageRoot, "inbox")
	if err := os.MkdirAll(inboxRoot, 0o700); err != nil {
		return "", "", err
	}
	for alias, dependency := range stage.Inbox {
		upstream, exists := outputs[dependency]
		if !exists {
			return "", "", fmt.Errorf("inbox %q references unavailable stage %q", alias, dependency)
		}
		if !safeAlias(alias) {
			return "", "", fmt.Errorf("inbox alias %q is not a valid path name", alias)
		}
		if err := copyPath(upstream, filepath.Join(inboxRoot, alias)); err != nil {
			return "", "", fmt.Errorf("transfer inbox %q: %w", alias, err)
		}
	}
	if err := ensureRelative(stage.Dockerfile); err != nil {
		return "", "", fmt.Errorf("dockerfile path: %w", err)
	}
	if err := ensureRelative(stage.Context); err != nil {
		return "", "", fmt.Errorf("container context path: %w", err)
	}
	dockerfile := filepath.Join(source, filepath.FromSlash(stage.Dockerfile))
	contextDir := filepath.Join(source, filepath.FromSlash(stage.Context))
	if err := ensureWithin(source, dockerfile); err != nil {
		return "", "", fmt.Errorf("dockerfile path: %w", err)
	}
	if err := ensureWithin(source, contextDir); err != nil {
		return "", "", fmt.Errorf("container context path: %w", err)
	}
	hash, err := hashImageInput(contextDir, dockerfile, stage.Dockerfile)
	if err != nil {
		return "", "", fmt.Errorf("hash container context: %w", err)
	}
	image := "cicd-" + hash[:24]
	if err := s.Docker.Build(ctx, contextDir, dockerfile, image); err != nil {
		return "", "", fmt.Errorf("build container image: %w", err)
	}
	commands := make([]string, len(stage.Steps))
	for i, command := range stage.Steps {
		commands[i] = command
		for alias := range stage.Inbox {
			commands[i] = strings.ReplaceAll(commands[i], "${{ inbox."+alias+" }}", "/cicd/inbox/"+alias)
		}
	}
	if err := s.Docker.Run(ctx, image, source, inboxRoot, commands); err != nil {
		return "", "", fmt.Errorf("execute container: %w", err)
	}
	outputRoot := filepath.Join(stageRoot, "outbox")
	if err := os.MkdirAll(outputRoot, 0o700); err != nil {
		return "", "", err
	}
	for _, pattern := range stage.Outbox {
		if err := ensureRelative(pattern); err != nil {
			return "", "", fmt.Errorf("outbox path %q: %w", pattern, err)
		}
		matches, err := filepath.Glob(filepath.Join(source, filepath.FromSlash(pattern)))
		if err != nil {
			return "", "", fmt.Errorf("outbox pattern %q: %w", pattern, err)
		}
		if len(matches) == 0 {
			return "", "", fmt.Errorf("outbox pattern %q matched no files", pattern)
		}
		for _, match := range matches {
			if err := ensureWithin(source, match); err != nil {
				return "", "", err
			}
			rel, err := filepath.Rel(source, match)
			if err != nil {
				return "", "", err
			}
			if err := copyPath(match, filepath.Join(outputRoot, rel)); err != nil {
				return "", "", fmt.Errorf("collect outbox path %q: %w", pattern, err)
			}
		}
	}
	outputHash, outputPath, err := s.Artifacts.Store(ctx, filepath.Join(runID, "stages", name), outputRoot)
	if err != nil {
		return "", "", fmt.Errorf("store stage outputs: %w", err)
	}
	return outputHash, outputPath, nil
}

func copySourceTree(source, destination string) error {
	entries, err := os.ReadDir(source)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(destination, 0o700); err != nil {
		return err
	}
	for _, entry := range entries {
		if err := copyPath(filepath.Join(source, entry.Name()), filepath.Join(destination, entry.Name())); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

func safeName(value string) string {
	var result strings.Builder
	for _, char := range value {
		if (char >= 'a' && char <= 'z') || (char >= 'A' && char <= 'Z') || (char >= '0' && char <= '9') || char == '-' || char == '_' {
			result.WriteRune(char)
		} else {
			result.WriteByte('-')
		}
	}
	if result.Len() == 0 {
		return "item"
	}
	return result.String()
}

func safeAlias(alias string) bool {
	return alias != "" && filepath.Base(alias) == alias && alias != "." && alias != ".." && !strings.ContainsAny(alias, `/\`)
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

func normalizeRepositoryURL(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(value), "/"), ".git")
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	parsed.Path = strings.TrimSuffix(strings.TrimRight(parsed.Path, "/"), ".git")
	parsed.RawQuery = ""
	parsed.Fragment = ""
	return parsed.String()
}
