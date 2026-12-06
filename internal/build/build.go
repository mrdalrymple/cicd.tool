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
	"sort"
	"strings"
	"time"

	"cicd/internal/pipeline"
)

var ErrQueueFull = errors.New("build queue is full")

// ErrInfrastructureUnavailable means a build could not start because the
// infrastructure it needs is not reachable. Nothing ran and no run is recorded.
var ErrInfrastructureUnavailable = errors.New("build infrastructure is unavailable")

// BlockedBuild is a queued build held until someone retries or dismisses it.
type BlockedBuild struct {
	RepositoryURL string    `json:"repository_url"`
	Commit        string    `json:"commit"`
	Reason        string    `json:"reason"`
	BlockedAt     time.Time `json:"blocked_at"`
}

const (
	WorkerStateStarting    = "starting"
	WorkerStateReady       = "ready"
	WorkerStateUnavailable = "unavailable"
	WorkerStateStopped     = "stopped"

	WorkerHealthHeartbeatInterval = 15 * time.Second
	WorkerHealthStaleAfter        = 45 * time.Second
	WorkerHealthHistory           = 24 * time.Hour
)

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
	Blocked   int `json:"blocked"`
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
	Workers                 []WorkerHealth     `json:"workers"`
	BuildStartsByHour       []BuildStartBucket `json:"build_starts_by_hour"`
	AverageQueueTimeSeconds float64            `json:"average_queue_time_seconds"`
	QueueWaitSamples        int                `json:"queue_wait_samples"`
	Events                  []Event            `json:"events"`
}

type WorkerHealth struct {
	WorkerID   string    `json:"worker_id"`
	Status     string    `json:"status"`
	Detail     string    `json:"detail,omitempty"`
	LastSeenAt time.Time `json:"last_seen_at"`
	Reporting  bool      `json:"reporting"`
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
	Phases     []StagePhaseRun
	// Position is the stage's 1-based place in the run's execution order.
	Position int
	// Logs holds collected output by phase name. It is kept out of run
	// listings and read on demand, one stage at a time.
	Logs map[string]string `json:"-"`
}

type StagePhaseRun struct {
	Name       string    `json:"name"`
	Status     string    `json:"status"`
	StartedAt  time.Time `json:"started_at,omitempty"`
	FinishedAt time.Time `json:"finished_at,omitempty"`
	Detail     string    `json:"detail,omitempty"`
	Error      string    `json:"error,omitempty"`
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
	ImageExists(context.Context, string) (bool, error)
	// Build and Exec return the combined command output, also when they fail.
	Build(context.Context, string, string, string) (string, error)
	Start(context.Context, string, string) (string, error)
	CopyTo(context.Context, string, string, string) error
	Exec(context.Context, string, string) (string, error)
	Remove(context.Context, string) error
}

type PlatformDocker interface {
	ForPlatform(string) Docker
}

type DockerWorkspaceTransfer interface {
	CopyWorkspaceTo(context.Context, string, string) error
	CopyWorkspaceFrom(context.Context, string, string) error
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
	prepared, prepareErr := s.prepare(ctx, repo, run)
	if prepareErr == nil {
		// Check every engine before recording the run, so an outage never
		// leaves a failed build or half-run pipeline behind.
		if err := s.checkStageEngines(ctx, prepared); err != nil {
			return Run{}, errors.Join(err, prepared.remove())
		}
	}
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, errors.Join(fmt.Errorf("record run: %w", err), prepared.remove())
	}
	err = prepareErr
	if err == nil {
		err = s.execute(ctx, repo, prepared, &run)
	}
	err = errors.Join(err, prepared.remove())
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

type preparedRun struct {
	root     string
	checkout string
	spec     *pipeline.Pipeline
	order    []string
}

func (p preparedRun) remove() error {
	if p.root == "" {
		return nil
	}
	if err := os.RemoveAll(p.root); err != nil {
		return fmt.Errorf("remove run workspace: %w", err)
	}
	return nil
}

// prepare checks out the commit and loads its pipeline. The returned value must
// be removed even when prepare fails.
func (s *Service) prepare(ctx context.Context, repo Repository, run Run) (preparedRun, error) {
	var prepared preparedRun
	if strings.TrimSpace(s.Workspace) == "" {
		return prepared, fmt.Errorf("build workspace is not configured")
	}
	root, err := os.MkdirTemp(s.Workspace, "run-"+safeName(run.ID)+"-")
	if err != nil {
		return prepared, fmt.Errorf("create run workspace: %w", err)
	}
	prepared.root = root
	prepared.checkout = filepath.Join(root, "checkout")
	if err := s.Git.Checkout(ctx, repo.URL, run.Commit, prepared.checkout); err != nil {
		return prepared, fmt.Errorf("checkout source: %w", err)
	}
	prepared.spec, prepared.order, err = LoadPipeline(prepared.checkout)
	return prepared, err
}

func (s *Service) dockerForPlatform(platform string) Docker {
	if selector, ok := s.Docker.(PlatformDocker); ok {
		return selector.ForPlatform(platform)
	}
	return s.Docker
}

func (s *Service) checkStageEngines(ctx context.Context, prepared preparedRun) error {
	checked := make(map[string]bool)
	for _, name := range prepared.order {
		platform := prepared.spec.Stages[name].Platform
		if checked[platform] {
			continue
		}
		checked[platform] = true
		if err := s.dockerForPlatform(platform).CheckBuildReadiness(ctx); err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			return fmt.Errorf("%w: Docker engine for platform %q: %w", ErrInfrastructureUnavailable, platform, err)
		}
	}
	return nil
}

func (s *Service) execute(ctx context.Context, repo Repository, prepared preparedRun, run *Run) error {
	root, checkout, spec, order := prepared.root, prepared.checkout, prepared.spec, prepared.order
	outputs := make(map[string]string, len(spec.Stages))
	for position, name := range order {
		stage := spec.Stages[name]
		stageRun := StageRun{
			RunID: run.ID, Name: name, Status: "running", StartedAt: s.now(),
			Phases: newStagePhases("pending"), Position: position + 1,
		}
		if err := s.Store.SaveStage(ctx, stageRun); err != nil {
			return fmt.Errorf("record stage %q start: %w", name, err)
		}
		outputHash, stagePath, stageErr := s.executeStage(ctx, root, checkout, run.ID, name, stage, outputs, &stageRun)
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
			for offset, skippedName := range order[position+1:] {
				skipped := StageRun{
					RunID:      run.ID,
					Name:       skippedName,
					Status:     "skipped",
					StartedAt:  s.now(),
					FinishedAt: s.now(),
					Error:      "run stopped after an earlier stage failed",
					Phases:     newStagePhases("skipped"),
					Position:   position + offset + 2,
				}
				if err := s.Store.SaveStage(ctx, skipped); err != nil {
					return fmt.Errorf("stage %q failed: %v; record skipped stage %q: %w", name, stageErr, skippedName, err)
				}
			}
			return fmt.Errorf("stage %q: %w", name, stageErr)
		}
	}
	if err := s.stashArtifacts(ctx, root, run.ID, spec.Artifacts, outputs); err != nil {
		return fmt.Errorf("artifact stashing: %w", err)
	}
	return nil
}

func (s *Service) stashArtifacts(ctx context.Context, root, runID string, artifacts map[string]pipeline.Artifact, outputs map[string]string) error {
	for name, artifact := range artifacts {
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
		if _, _, err := s.Artifacts.Store(ctx, filepath.Join(runID, "artifacts", name), artifactRoot); err != nil {
			return fmt.Errorf("store artifact %q: %w", name, err)
		}
	}
	return nil
}

func (s *Service) executeStage(ctx context.Context, root, checkout, runID, name string, stage pipeline.Stage, outputs map[string]string, stageRun *StageRun) (outputHash, outputPath string, returnErr error) {
	stageRoot := filepath.Join(root, "stage-"+safeName(name))
	var source, image, containerID string
	stageDocker := s.dockerForPlatform(stage.Platform)
	workspaceTransfer, transfersWorkspace := stageDocker.(DockerWorkspaceTransfer)
	defer func() {
		if containerID == "" {
			return
		}
		cleanupContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := stageDocker.Remove(cleanupContext, containerID); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove stage container: %w", err))
		}
	}()
	if err := s.runStagePhase(ctx, stageRun, "container_setup", func() (string, error) {
		source = filepath.Join(stageRoot, "source")
		if err := copySourceTree(checkout, source); err != nil {
			return "", fmt.Errorf("prepare isolated source: %w", err)
		}
		if err := ensureRelative(stage.Dockerfile); err != nil {
			return "", fmt.Errorf("dockerfile path: %w", err)
		}
		if err := ensureRelative(stage.Context); err != nil {
			return "", fmt.Errorf("container context path: %w", err)
		}
		dockerfile := filepath.Join(source, filepath.FromSlash(stage.Dockerfile))
		contextDir := filepath.Join(source, filepath.FromSlash(stage.Context))
		if err := ensureWithin(source, dockerfile); err != nil {
			return "", fmt.Errorf("dockerfile path: %w", err)
		}
		if err := ensureWithin(source, contextDir); err != nil {
			return "", fmt.Errorf("container context path: %w", err)
		}
		if err := stageDocker.CheckBuildReadiness(ctx); err != nil {
			return "", fmt.Errorf("Docker engine for platform %q is unavailable: %w", stage.Platform, err)
		}
		hash, err := hashImageInput(contextDir, dockerfile, stage.Dockerfile, stage.Platform)
		if err != nil {
			return "", fmt.Errorf("hash container context: %w", err)
		}
		image = "cicd-" + hash[:24]
		exists, err := stageDocker.ImageExists(ctx, image)
		if err != nil {
			return "Could not check image " + image + ".", fmt.Errorf("check for existing container image: %w", err)
		}
		detail := ""
		if exists {
			detail = "Image already exists; reusing " + image + "."
		} else {
			output, err := stageDocker.Build(ctx, contextDir, dockerfile, image)
			stageRun.appendLog("container_setup", output)
			if err != nil {
				return "Image not found; building " + image + ".", fmt.Errorf("build container image: %w", err)
			}
			detail = "Image not found; built " + image + "."
		}
		containerID, err = stageDocker.Start(ctx, image, source)
		if err != nil {
			return detail, fmt.Errorf("start stage container: %w", err)
		}
		if containerID == "" {
			return detail, fmt.Errorf("start stage container: Docker returned an empty container ID")
		}
		if transfersWorkspace {
			if err := workspaceTransfer.CopyWorkspaceTo(ctx, containerID, source); err != nil {
				return detail, fmt.Errorf("copy stage source into container: %w", err)
			}
		}
		if stage.Platform != "" {
			detail += " Platform " + stage.Platform + "."
		}
		return detail + " Container is running.", nil
	}); err != nil {
		return "", "", err
	}
	if err := s.runStagePhase(ctx, stageRun, "inbox_transfer", func() (string, error) {
		if len(stage.Inbox) == 0 {
			return "No inbox artifacts declared.", nil
		}
		output, err := stageDocker.Exec(ctx, containerID, makeInboxDirectoryCommand(stage.Platform))
		stageRun.appendLog("inbox_transfer", output)
		if err != nil {
			return "", fmt.Errorf("prepare container inbox: %w", err)
		}
		aliases := make([]string, 0, len(stage.Inbox))
		for alias := range stage.Inbox {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			dependency := stage.Inbox[alias]
			upstream, exists := outputs[dependency]
			if !exists {
				return "", fmt.Errorf("inbox %q references unavailable stage %q", alias, dependency)
			}
			if !safeAlias(alias) {
				return "", fmt.Errorf("inbox alias %q is not a valid path name", alias)
			}
			if err := stageDocker.CopyTo(ctx, containerID, upstream, stageInboxPath(stage.Platform, alias)); err != nil {
				return "", fmt.Errorf("copy inbox %q into stage container: %w", alias, err)
			}
			listing, err := listFiles(upstream)
			if err != nil {
				return "", fmt.Errorf("list inbox %q: %w", alias, err)
			}
			stageRun.appendLog("inbox_transfer", fmt.Sprintf("%s (from stage %s):\n%s", alias, dependency, listing))
		}
		output, err = stageDocker.Exec(ctx, containerID, lockInboxCommand(stage.Platform))
		stageRun.appendLog("inbox_transfer", output)
		if err != nil {
			return "", fmt.Errorf("make stage inbox read-only: %w", err)
		}
		return "Transferred declared inbox artifacts into the running container.", nil
	}); err != nil {
		return "", "", err
	}
	if err := s.runStagePhase(ctx, stageRun, "stage_run", func() (string, error) {
		commands := make([]string, len(stage.Steps))
		for i, command := range stage.Steps {
			commands[i] = command
			for alias := range stage.Inbox {
				commands[i] = strings.ReplaceAll(commands[i], "${{ inbox."+alias+" }}", stageInboxPath(stage.Platform, alias))
			}
		}
		for _, command := range commands {
			stageRun.appendLog("stage_run", "$ "+command)
		}
		output, err := stageDocker.Exec(ctx, containerID, strings.Join(commands, "\n"))
		stageRun.appendLog("stage_run", output)
		if err != nil {
			return "", fmt.Errorf("execute container: %w", err)
		}
		return "Executed configured build steps.", nil
	}); err != nil {
		return "", "", err
	}
	if err := s.runStagePhase(ctx, stageRun, "output_stashing", func() (string, error) {
		if transfersWorkspace {
			if err := workspaceTransfer.CopyWorkspaceFrom(ctx, containerID, source); err != nil {
				return "", fmt.Errorf("copy stage workspace from container: %w", err)
			}
		}
		outputRoot := filepath.Join(stageRoot, "outbox")
		if err := os.MkdirAll(outputRoot, 0o700); err != nil {
			return "", err
		}
		for _, pattern := range stage.Outbox {
			if err := ensureRelative(pattern); err != nil {
				return "", fmt.Errorf("outbox path %q: %w", pattern, err)
			}
			matches, err := filepath.Glob(filepath.Join(source, filepath.FromSlash(pattern)))
			if err != nil {
				return "", fmt.Errorf("outbox pattern %q: %w", pattern, err)
			}
			if len(matches) == 0 {
				return "", fmt.Errorf("outbox pattern %q matched no files", pattern)
			}
			for _, match := range matches {
				if err := ensureWithin(source, match); err != nil {
					return "", err
				}
				rel, err := filepath.Rel(source, match)
				if err != nil {
					return "", err
				}
				if err := copyPath(match, filepath.Join(outputRoot, rel)); err != nil {
					return "", fmt.Errorf("collect outbox path %q: %w", pattern, err)
				}
			}
		}
		var err error
		outputHash, outputPath, err = s.Artifacts.Store(ctx, filepath.Join(runID, "stages", name), outputRoot)
		if err != nil {
			return "", fmt.Errorf("store stage outputs: %w", err)
		}
		listing, err := listFiles(outputRoot)
		if err != nil {
			return "", fmt.Errorf("list stage outputs: %w", err)
		}
		stageRun.appendLog("output_stashing", listing)
		if err := stageDocker.Remove(ctx, containerID); err != nil {
			return "", fmt.Errorf("remove stage container: %w", err)
		}
		containerID = ""
		return "Stored declared stage outputs.", nil
	}); err != nil {
		return "", "", err
	}
	return outputHash, outputPath, nil
}

// maxPhaseLog bounds the stored output of one phase. The end is kept because
// that is where failures are reported.
const maxPhaseLog = 1 << 20

func (stage *StageRun) appendLog(phase, text string) {
	text = strings.TrimRight(text, "\r\n")
	if text == "" {
		return
	}
	if stage.Logs == nil {
		stage.Logs = make(map[string]string)
	}
	log := stage.Logs[phase] + text + "\n"
	if len(log) > maxPhaseLog {
		const notice = "[earlier output truncated]\n"
		tail := log[len(log)-maxPhaseLog+len(notice):]
		log = notice + strings.ToValidUTF8(tail, "")
	}
	stage.Logs[phase] = log
}

func newStagePhases(status string) []StagePhaseRun {
	return []StagePhaseRun{
		{Name: "container_setup", Status: status},
		{Name: "inbox_transfer", Status: status},
		{Name: "stage_run", Status: status},
		{Name: "output_stashing", Status: status},
	}
}

func stageInboxPath(platform, alias string) string {
	if strings.HasPrefix(platform, "windows/") {
		return `C:\cicd\inbox\` + alias
	}
	return "/cicd/inbox/" + alias
}

func makeInboxDirectoryCommand(platform string) string {
	if strings.HasPrefix(platform, "windows/") {
		return `New-Item -ItemType Directory -Force -Path 'C:\cicd\inbox' | Out-Null`
	}
	return "mkdir -p /cicd/inbox"
}

func lockInboxCommand(platform string) string {
	if strings.HasPrefix(platform, "windows/") {
		return `Get-ChildItem -LiteralPath 'C:\cicd\inbox' -Recurse -File | ForEach-Object { $_.IsReadOnly = $true }`
	}
	return "chmod -R a-w /cicd/inbox"
}

func (s *Service) runStagePhase(ctx context.Context, stage *StageRun, name string, execute func() (string, error)) error {
	var phase *StagePhaseRun
	for index := range stage.Phases {
		if stage.Phases[index].Name == name {
			phase = &stage.Phases[index]
			break
		}
	}
	if phase == nil {
		return fmt.Errorf("stage phase %q is not configured", name)
	}
	phase.Status = "running"
	phase.StartedAt = s.now()
	if err := s.Store.SaveStage(ctx, *stage); err != nil {
		return fmt.Errorf("record %s phase start: %w", name, err)
	}
	detail, phaseErr := execute()
	phase.Detail = detail
	phase.FinishedAt = s.now()
	if phaseErr != nil {
		phase.Status = "failed"
		phase.Error = phaseErr.Error()
	} else {
		phase.Status = "succeeded"
	}
	if err := s.Store.SaveStage(ctx, *stage); err != nil {
		return errors.Join(phaseErr, fmt.Errorf("record %s phase result: %w", name, err))
	}
	if phaseErr != nil {
		return fmt.Errorf("%s: %w", strings.ReplaceAll(name, "_", " "), phaseErr)
	}
	return nil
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
