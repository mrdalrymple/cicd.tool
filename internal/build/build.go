package build

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"app/internal/credentials"
	"app/internal/imageargs"
	"app/internal/imagename"
	"app/internal/packagestore"
	"app/internal/pipeline"
	"app/internal/signing"
	"app/internal/version"
)

var ErrQueueFull = errors.New("build queue is full")

// ErrNotRegistered means that the control repo does not list a repository, so
// nothing may build it.
var ErrNotRegistered = errors.New("the repository is not registered in the control repo")

// ErrInfrastructureUnavailable means a build could not start because the
// infrastructure it needs is not reachable. Nothing ran and no run is recorded.
var ErrInfrastructureUnavailable = errors.New("build infrastructure is unavailable")

// ErrDependencyUnavailable means a build could not start because a package it
// depends on has not been published. Nothing ran and no run is recorded.
var ErrDependencyUnavailable = errors.New("package dependency is not available")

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
	// DefaultBranch is the remote's HEAD branch as of the last refresh, or ""
	// when it has none. It is not cached in the store.
	DefaultBranch string
	// headsUnknown says that this came from the store because the remote could
	// not be asked, so DefaultBranch is missing rather than empty.
	headsUnknown bool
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
	// RebuildReason, when set, builds the commit even if the same inputs have
	// already built, and is recorded on the run. Check it with
	// CheckRebuildReason first.
	RebuildReason string
	// Promotion, when set, promotes PromotedRun, a finished build of the commit,
	// instead of building. CheckPromotion makes such a request.
	Promotion   string
	PromotedRun string
	// Returns says that the job comes back if this process stops: a worker
	// claims it again. Only then may a stage be left running for the next
	// server. Nothing comes back for a build in someone's terminal.
	Returns bool
}

// maxRebuildReason bounds a rebuild reason, which is shown on build pages.
const maxRebuildReason = 500

// CheckRebuildReason returns a rebuild reason ready to record, or an error
// saying why it cannot be used. A rebuild always needs a reason.
func CheckRebuildReason(reason string) (string, error) {
	reason = strings.TrimSpace(reason)
	if reason == "" {
		return "", fmt.Errorf("a rebuild needs a reason, such as the input that changed outside the build's identity")
	}
	if len(reason) > maxRebuildReason {
		return "", fmt.Errorf("the rebuild reason is longer than %d characters", maxRebuildReason)
	}
	if strings.ContainsFunc(reason, func(r rune) bool { return r < ' ' || r == 0x7f }) {
		return "", fmt.Errorf("the rebuild reason must be a single line of text")
	}
	return reason, nil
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
	Components              []ComponentHealth  `json:"components"`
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
	ID         int64  `json:"id"`
	Kind       string `json:"kind"`
	Message    string `json:"message"`
	CurrentSHA string `json:"current_sha,omitempty"`
	UpdatedSHA string `json:"updated_sha,omitempty"`
	// DiffURL shows the changes. It is found when events are shown.
	DiffURL    string    `json:"diff_url,omitempty"`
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
	// Version is the build's numeric version, such as "1.4.12.7", or "" when
	// the commit has no version file.
	Version string
	// ReusedRun names the earlier run whose outputs this run reused instead of
	// building, because both have the same effective identity. A reuse runs no
	// stages; it is empty for a run that built.
	ReusedRun string
	// BaseIdentity is the effective identity without a rebuild marker, which
	// is what deduplication matches. It equals EffectiveIdentity except on a
	// rebuild.
	BaseIdentity string
	// Inputs is what EffectiveIdentity is the fingerprint of. It is nil when
	// the run has no identity, or comes from a version that did not keep it.
	Inputs *Manifest `json:",omitempty"`
	// RebuildReason says why someone asked for this build although the same
	// inputs had built; empty for an ordinary build.
	RebuildReason string
	// Promotion names the control repo's promotion that this run carried out,
	// and PromotedRun the build it released. Both are empty for a build.
	Promotion   string `json:",omitempty"`
	PromotedRun string `json:",omitempty"`
	// Tag is the Git tag that started a promotion, or "" when none did.
	Tag string `json:",omitempty"`
	// Failure says why a failed or interrupted run ended; nil otherwise. A run that records
	// an earlier failure of the same inputs instead of building (ReusedRun set,
	// status failed) carries that failure.
	Failure *Failure `json:",omitempty"`
	// PassedOnRetry names a later run that built the same inputs successfully
	// after this one failed in its own steps: proof that the failure did not
	// come from the inputs, such as a flaky test or a download.
	PassedOnRetry string `json:",omitempty"`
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
	// Needs names the stages whose outputs this stage takes. It is recorded with
	// the planned stage and not changed after that; nil means it is unknown, as
	// for stages that an earlier version recorded.
	Needs []string
	// Host says where the stage ran; nil when that is unknown, as for a stage that
	// has not started. A kept stage has that of the run it ran in.
	Host *StageHost `json:",omitempty"`
	// KeptFrom names the run this stage ran in, when this run kept the stage's
	// outputs instead of running it again: because it continued an interrupted
	// build of the same inputs, or promotes a build. Empty for a stage that ran.
	KeptFrom string `json:",omitempty"`
	// Logs holds collected output by phase name. It is kept out of run
	// listings and read on demand, one stage at a time.
	Logs map[string]string `json:"-"`
	// detached says that a DetachedStage records this stage's container, and
	// leavable that the stage may go on when this process stops.
	detached, leavable bool
}

// Roles a package plays in a run.
const (
	PackageConsumed  = "consumed"
	PackagePublished = "published"
	// PackageDeclared is a package that the run's pipeline publishes, recorded
	// when the run starts. It stays when the package is published.
	PackageDeclared = "declared"
)

// PackageConsumer is a build that took a published package as input.
type PackageConsumer struct {
	RunID     string    `json:"run_id"`
	Status    string    `json:"status"`
	Selector  string    `json:"selector"`
	StartedAt time.Time `json:"started_at"`
}

// RunPackage records one package a run consumed, published or is to publish. A
// declared package has only its name and profile.
type RunPackage struct {
	RunID string
	Role  string
	// Alias is the pipeline's dependency name; empty for published packages.
	Alias   string
	Package string
	// Selector is what was asked for, or the version label that was moved.
	Selector string
	Digest   string
	// Commit, Repository and ProducerRunID say what produced the package.
	Commit        string
	Repository    string
	ProducerRunID string
	// Profile is the signing profile the package was made with.
	Profile string
}

// UnpublishedPackages returns the packages that a run declared and has not
// published: those still to come, or, once it has ended, that it ended without.
func UnpublishedPackages(records []RunPackage) []RunPackage {
	published := map[string]bool{}
	for _, record := range records {
		if record.Role == PackagePublished {
			published[record.Package] = true
		}
	}
	var unpublished []RunPackage
	for _, record := range records {
		if record.Role == PackageDeclared && !published[record.Package] {
			unpublished = append(unpublished, record)
		}
	}
	return unpublished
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
	// CloseInterrupted records every run of a commit that is still marked as
	// running, and the stage it was in, as interrupted, and returns
	// those runs. Only the holder of the commit's build slot may call it,
	// before recording its own run: any other running run is then dead.
	CloseInterrupted(ctx context.Context, repositoryID, commit string, at time.Time) ([]Run, error)
	// StageLogs returns a stage's output by phase, which Stages leaves out.
	StageLogs(ctx context.Context, runID, stage string) (map[string]string, bool, error)
	SaveDetachedStage(context.Context, DetachedStage) error
	// DetachedStage returns the newest stage recorded for a queue job.
	DetachedStage(ctx context.Context, eventID string) (DetachedStage, bool, error)
	DeleteDetachedStage(ctx context.Context, runID, stage string) error
	// AbandonedStages returns the recorded stages whose job has ended.
	AbandonedStages(context.Context) ([]AbandonedStage, error)
	// CloseRun ends a run that is still marked as running, and the stage it was
	// in: as failed when it was cancelled, otherwise as interrupted. It returns
	// false when the run was not running.
	CloseRun(ctx context.Context, runID string, cancelled bool, at time.Time) (Run, bool, error)
	SaveRunPackage(context.Context, RunPackage) error
	IndexPackage(context.Context, packagestore.Package) error
	// Outcomes returns the finished runs with a base identity that built (or
	// failed to build) themselves, rebuilds included and reuses left out, newest
	// first.
	Outcomes(ctx context.Context, identity string) ([]Run, error)
	// MarkPassedOnRetry records a successful run against the earlier build
	// failures of the same base identity that have no such run yet. With
	// countSummary, each of those failures that was added to the reliability
	// summary has the pass added to its row too.
	MarkPassedOnRetry(ctx context.Context, identity, runID string, countSummary bool) error
	// RunPackages returns what a run consumed, declared and published.
	RunPackages(ctx context.Context, runID string) ([]RunPackage, error)
}

// PackageStore publishes and finds packages shared between repositories.
type PackageStore interface {
	Claim(ctx context.Context, name, repositoryURL string) error
	Publish(context.Context, packagestore.Publication) (packagestore.Entry, error)
	SetLabel(ctx context.Context, name, label, entry string) error
	Resolve(ctx context.Context, name, selector string) (packagestore.Entry, error)
	Load(ctx context.Context, name string) (packagestore.Package, error)
	// Entry returns one stored entry by name, failing with
	// packagestore.ErrNotFound when it is no longer there.
	Entry(ctx context.Context, name, entry string) (packagestore.Entry, error)
	// Promoted returns the package of a promotion's label set that was promoted
	// from an entry, failing with packagestore.ErrNotFound when none was.
	Promoted(ctx context.Context, set, name, entry string) (packagestore.Entry, error)
	// CheckRelease fails with packagestore.ErrReleased when a version was
	// released from another commit, and ReleaseLabel releases it.
	CheckRelease(ctx context.Context, set, name, version, commit string) error
	ReleaseLabel(ctx context.Context, name, version, entry string) error
}

type RepositoryGit interface {
	Refresh(context.Context, string) (Repository, error)
	EnsureCommit(context.Context, string, string) error
	Checkout(context.Context, string, string, string) error
	// BuildVersion works out the version of a commit that has a version file,
	// counting the height from the repository's history.
	BuildVersion(ctx context.Context, repositoryURL, commit string) (version.Build, error)
	// BranchesContaining returns the branches a commit is on, as of the last
	// refresh.
	BranchesContaining(ctx context.Context, repositoryURL, commit string) ([]string, error)
}

// ImageBuilder makes the images that stages run in (the agent builder).
type ImageBuilder interface {
	// ImageExists reports whether the engine's image store has this reference.
	ImageExists(ctx context.Context, image string) (bool, error)
	// Build returns the combined command output, also when it fails. The build
	// arguments are not secret: the image's history may show them. The same
	// output is written to live as it comes, which never blocks or fails.
	Build(ctx context.Context, contextDir, dockerfile, image string, labels, args map[string]string, live io.Writer) (string, error)
	// Tag adds another reference to an image, moving it if it already exists.
	Tag(ctx context.Context, image, reference string) error
	// Push sends an image to the registry its reference names, logging in with
	// the given credential when there is one, and returns the command output.
	// It is only called when the control repo asks for pushing: a local engine
	// already holds what it built, so without that nothing is pushed.
	Push(ctx context.Context, image string, login *RegistryLogin) (string, error)
}

// ImageUseRecorder notes when a build used an image reference, which is how
// cleanup knows that an image is no longer used.
type ImageUseRecorder interface {
	RecordImageUse(ctx context.Context, reference, platform string, at time.Time) error
}

// RegistryLogin is a username and password for one registry host. It exists
// only for the duration of a push.
type RegistryLogin struct {
	Server, Username, Password string
}

// ImagePublishing says whether, and where, built images are pushed. An ImageNamer
// that does not implement it never pushes.
type ImagePublishing interface {
	ImagePush(ctx context.Context) (imagename.Push, bool, error)
}

// RegistryLogins resolves the credential a push logs in with. The controller
// resolves it; the engine only receives the result.
type RegistryLogins interface {
	RegistryLogin(ctx context.Context, store, credential string) (username, password string, err error)
}

// StageRunner runs a stage in a container or pod (the agent).
type StageRunner interface {
	CheckBuildReadiness(context.Context) error
	// Start runs a stage container from an image. The host source directory is
	// its workspace, and the host inbox directory is its inbox, read-only where
	// the backend can enforce it. The inbox is empty at Start and is filled
	// before the first Exec. A backend that cannot mount host directories copies
	// the source in at Start and the inbox before the first Exec. Only the files
	// a stage declares as outputs come back, through CollectOutbox.
	Start(ctx context.Context, image, source, inbox string) (string, error)
	// Exec returns the combined command output, also when it fails. It also
	// writes it to live, unless that is nil, as it comes.
	Exec(ctx context.Context, id, command string, live io.Writer) (string, error)
	// ReleaseWorkspace makes files the container wrote to the host source
	// directory removable by this process. It copies nothing. Backends that do
	// not write to the host have nothing to do.
	ReleaseWorkspace(context.Context, string) error
	// CollectOutbox makes the files matching the outbox patterns (relative to
	// the workspace, `*` not crossing a separator) available on the host and
	// returns the directory to read them from. An empty directory means the
	// source directory given to Start, which a bind mount already holds. It
	// does not fail when nothing matches; the caller reports a pattern that
	// matched nothing.
	CollectOutbox(ctx context.Context, id string, patterns []string) (root string, err error)
	Remove(context.Context, string) error
}

// StageCredentials resolves the credentials a stage asks for into environment
// variables. It fails as a whole: if one credential is undefined, denied or
// unresolved, none are returned and the stage does not run.
type StageCredentials interface {
	StageEnv(consumer credentials.Consumer, names []string) (map[string]string, error)
}

// EnvExecer is implemented by a stage runner that can set environment
// variables for a stage's steps. A runner without it cannot run a stage that
// requests credentials; the stage fails instead of running without them.
type EnvExecer interface {
	ExecEnv(ctx context.Context, id, command string, env map[string]string, live io.Writer) (string, error)
}

// Docker is both halves, which a local Docker engine provides.
type Docker interface {
	ImageBuilder
	StageRunner
}

type PlatformDocker interface {
	ForPlatform(string) Docker
}

// ImageNamer says where a repository's stage images are named.
type ImageNamer interface {
	ImageLocation(ctx context.Context, repositoryURL string) (imagename.Location, error)
}

// ImageArguments says which build arguments images are offered. An ImageNamer
// that does not implement it offers none.
type ImageArguments interface {
	ImageArguments(ctx context.Context) (imageargs.Settings, error)
}

// PackagePolicies says how a package is to be stored.
type PackagePolicies interface {
	PackagePolicy(name string) (packagestore.Policy, error)
}

type ArtifactStore interface {
	Store(context.Context, string, string) (string, string, error)
	// CopyStored copies what one key holds to another if it still has the
	// given digest, and returns where it is; false when it is missing or changed.
	CopyStored(ctx context.Context, from, to, digest string) (string, bool, error)
	// Stored returns where a key's content is if it still has the given
	// digest; false when it is missing or changed.
	Stored(ctx context.Context, key, digest string) (string, bool, error)
}

type Service struct {
	Workspace string
	Store     Store
	Git       RepositoryGit
	Docker    Docker
	Images    ImageNamer
	// Registry is needed only to push to a registry that requires a login.
	Registry  RegistryLogins
	Artifacts ArtifactStore
	Packages  PackageStore
	// Policies is optional; without it packages are stored as loose files.
	Policies PackagePolicies
	// Credentials is optional; without it a stage that requests credentials fails.
	Credentials StageCredentials
	// Signing and SignerCredentials are needed only for signing stages.
	Signing           Signing
	SignerCredentials SignerCredentials
	// Summary is optional; without it nothing is added to the reliability
	// summary.
	Summary SummaryRecorder
	// ImageUses is optional; without it stage images are never cleaned up.
	ImageUses ImageUseRecorder
	// LiveLogs is optional; without it output appears when its phase ends.
	LiveLogs *LiveLogs
	// Progress is optional. With it, a stage's steps are announced, and the log
	// has each step's command before its output.
	Progress Progress
	Now      func() time.Time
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
	if s.Store == nil || s.Git == nil || s.Docker == nil || s.Artifacts == nil || s.Packages == nil {
		return Run{}, fmt.Errorf("build service dependencies are not configured")
	}
	repo, err := s.findRepository(ctx, request.RepositoryURL)
	if err != nil {
		return Run{}, err
	}
	if !validCommit(request.Commit) {
		return Run{}, fmt.Errorf("commit must be a full 40- or 64-character hexadecimal SHA")
	}
	var note string
	if request.Returns && request.EventID != "" {
		run, continued, why, err := s.continueRun(ctx, repo, request)
		if err != nil || continued {
			return run, err
		}
		note = why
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
	id, err := NewRunID()
	if err != nil {
		return Run{}, err
	}
	run := Run{
		ID:         id,
		Repository: repo.ID,
		Commit:     request.Commit,
		Status:     "running",
		Trigger:    trigger,
		StartedAt:  started,
		Attempts:   1,
	}
	if request.Promotion != "" {
		if request.RebuildReason != "" {
			return Run{}, refusePromotion("a promotion takes no rebuild reason")
		}
		run.Promotion, run.PromotedRun = request.Promotion, request.PromotedRun
		if tag, isTag := strings.CutPrefix(request.Ref, "refs/tags/"); isTag {
			run.Tag = tag
		}
	}
	if request.RebuildReason != "" {
		if run.RebuildReason, err = CheckRebuildReason(request.RebuildReason); err != nil {
			return Run{}, err
		}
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
	interrupted, err := s.Store.CloseInterrupted(ctx, repo.ID, run.Commit, started)
	if err != nil {
		return Run{}, err
	}
	var prepared preparedRun
	var prepareErr error
	if run.Promotion != "" {
		prepared, prepareErr = s.preparePromotion(ctx, repo, &run)
	} else {
		prepared, prepareErr = s.prepare(ctx, repo, run)
	}
	// A promotion that is interrupted keeps its finished stages and runs the
	// others again; none of them is left running.
	prepared.eventID, prepared.returns = request.EventID, request.Returns && run.Promotion == ""
	if s.Summary != nil && s.Summary.Enabled() {
		for _, dead := range interrupted {
			s.summarize(ctx, repo, dead, prepared.spec)
		}
	}
	if prepared.version != nil {
		run.Version = prepared.version.String()
	}
	if run.Promotion != "" {
		// A promotion that cannot start is not a failed build of the commit.
		if prepareErr != nil {
			return Run{}, errors.Join(prepareErr, prepared.remove())
		}
		prepareErr = identify(repo, &run, prepared)
	} else if prepareErr == nil {
		// Resolve once, so every stage of the run sees the same packages.
		prepared.dependencies, prepareErr = s.resolveDependencies(ctx, prepared.spec)
		if errors.Is(prepareErr, ErrDependencyUnavailable) {
			return Run{}, errors.Join(prepareErr, prepared.remove())
		}
		if prepareErr == nil {
			if err := s.resolveSigning(ctx, repo, &prepared); err != nil {
				return Run{}, errors.Join(err, prepared.remove())
			}
			prepareErr = identify(repo, &run, prepared)
		}
	}
	if prepareErr == nil && run.RebuildReason == "" {
		outcome, err := s.findOutcome(ctx, run, prepared.spec)
		if err != nil {
			return Run{}, errors.Join(err, prepared.remove())
		}
		if outcome.failed != nil {
			return s.repeatFailure(ctx, prepared, run, *outcome.failed)
		}
		if outcome.built != nil {
			return s.reuse(ctx, repo, prepared, run, *outcome.built, outcome.published)
		}
	}
	if prepareErr == nil {
		// Check every engine before recording the run, so an outage never
		// leaves a failed build or half-run pipeline behind. A reuse needs none.
		if err := s.checkStageEngines(ctx, prepared); err != nil {
			return Run{}, errors.Join(err, prepared.remove())
		}
	}
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, errors.Join(fmt.Errorf("record run: %w", err), prepared.remove())
	}
	err = prepareErr
	if err == nil {
		err = s.recordPackages(ctx, run.ID, prepared)
	}
	if err == nil {
		err = s.execute(ctx, repo, prepared, &run, note, nil)
	}
	return s.finish(ctx, repo, prepared, run, err)
}

// finish records how a run ended. A run whose stage was left running has not
// ended, and nothing is recorded: another process may already be continuing it.
func (s *Service) finish(ctx context.Context, repo Repository, prepared preparedRun, run Run, err error) (Run, error) {
	err = errors.Join(err, prepared.remove())
	if errors.Is(err, ErrLeftRunning) {
		return run, err
	}
	run.FinishedAt = s.now()
	if err != nil {
		run.Status, run.Error = unsuccessful(ctx, err)
		failure := classifyFailure(ctx, err)
		run.Failure = &failure
	} else {
		run.Status = "succeeded"
	}
	// A cancelled build (Ctrl+C, a lost lease) still records how it ended,
	// so what follows must not use the cancelled context.
	ctx = context.WithoutCancel(ctx)
	if saveErr := s.Store.SaveRun(ctx, run); saveErr != nil {
		if err != nil {
			return run, fmt.Errorf("%v; record final run state: %w", err, saveErr)
		}
		return run, fmt.Errorf("record final run state: %w", saveErr)
	}
	summarize := s.Summary != nil && s.Summary.Enabled()
	if summarize {
		s.summarize(ctx, repo, run, prepared.spec)
	}
	if err == nil && run.BaseIdentity != "" {
		// Best effort: the build itself succeeded, and the link only feeds
		// the analysis of failures a retry overturned. The database is a
		// rebuildable cache, so a lost link is not worth failing the build.
		_ = s.Store.MarkPassedOnRetry(ctx, run.BaseIdentity, run.ID, summarize)
	}
	return run, err
}

// summarize adds a run that ran to the reliability summary. Reuses and
// repeated failures ran nothing, and are not added.
func (s *Service) summarize(ctx context.Context, repo Repository, run Run, spec *pipeline.Pipeline) {
	stages, err := s.Store.Stages(ctx, run.ID)
	if err != nil {
		// Counting the run without its stages would skew every rate.
		s.Summary.NotRecorded(run.ID, fmt.Errorf("read its stages: %w", err))
		return
	}
	s.Summary.RecordRunSummary(ctx, summarizeRun(repo.URL, run, spec, stages))
}

// ErrSameInputsFailed is returned by a trigger that found the same inputs had
// already failed in the pipeline's own steps, and so ran nothing.
var ErrSameInputsFailed = errors.New("the same inputs already failed")

// repeatFailure records a run that, instead of building, points at an earlier
// build failure of the same inputs: nothing changed, so it would fail again.
func (s *Service) repeatFailure(ctx context.Context, prepared preparedRun, run Run, failed Run) (Run, error) {
	run.ReusedRun = failed.ID
	run.Status = "failed"
	if failed.Failure != nil {
		failure := *failed.Failure
		run.Failure = &failure
	}
	err := fmt.Errorf("%w in run %s (%s); nothing was run. If the failure did not come from the inputs, "+
		"such as a flaky test or a failed download, rebuild with a reason", ErrSameInputsFailed, failed.ID, run.Failure.Summary())
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, errors.Join(fmt.Errorf("record run: %w", err), prepared.remove())
	}
	recordErr := s.recordPackages(ctx, run.ID, prepared)
	run.Error = err.Error()
	run.FinishedAt = s.now()
	saveErr := s.Store.SaveRun(ctx, run)
	return run, errors.Join(err, recordErr, saveErr, prepared.remove())
}

// identify sets a run's inputs and their fingerprints: the base identity, and
// the effective identity, which a rebuild marks with its own run ID.
func identify(repo Repository, run *Run, prepared preparedRun) (err error) {
	manifest := NewManifest(repo.ID, run.Commit, run.Version, prepared.dependencies)
	manifest.Signing = manifestSigning(prepared.signing)
	if from := prepared.promotion; from != nil {
		// Builds recorded before identities existed have only their ID.
		manifest.Promotion = &ManifestPromotion{Build: cmp.Or(from.original.EffectiveIdentity, "run:"+from.original.ID), Profile: from.profile}
	}
	if run.BaseIdentity, err = manifest.Fingerprint(); err != nil {
		return err
	}
	if run.RebuildReason != "" {
		manifest.Rebuild = run.ID
	}
	run.Inputs = &manifest
	run.EffectiveIdentity, err = manifest.Fingerprint()
	return err
}

// RegisteredURL returns the URL a repository is registered under, which may
// differ from the one given in ways that name the same repository (a trailing
// ".git", for example). Queue entries use it, so one commit has one slot.
func (s *Service) RegisteredURL(ctx context.Context, repositoryURL string) (string, error) {
	repo, err := s.findRepository(ctx, repositoryURL)
	return repo.URL, err
}

func (s *Service) findRepository(ctx context.Context, repositoryURL string) (Repository, error) {
	repo, err := s.Store.RepositoryByURL(ctx, repositoryURL)
	if err == nil {
		return repo, nil
	}
	repositories, listErr := s.Store.Repositories(ctx)
	if listErr != nil {
		return Repository{}, fmt.Errorf("find repository: %v; list repositories: %w", err, listErr)
	}
	for _, candidate := range repositories {
		if NormalizeRepositoryURL(candidate.URL) == NormalizeRepositoryURL(repositoryURL) {
			return candidate, nil
		}
	}
	return Repository{}, fmt.Errorf("find repository: %w", err)
}

// outcome is what earlier runs of the same inputs mean for a trigger: a build
// to reuse with its packages, a build failure to repeat, or neither.
type outcome struct {
	built     *Run
	published []RunPackage
	failed    *Run
}

// findOutcome looks through the earlier runs of these inputs, newest first. A
// succeeded build whose packages are all still stored is reused. A build
// failure (the pipeline's own) is repeated, unless a build succeeded after
// it or it is marked passed on retry: those inputs passed, so they are not
// known to fail. Infrastructure and
// killed failures never count. With neither, the commit is built.
//
// A promotion never repeats a failure: there is no rebuild reason to get past
// it, and asking for the release again is reason enough. It reuses only a
// promotion of the same run, whose packages may differ from those of another
// build of the same inputs.
func (s *Service) findOutcome(ctx context.Context, run Run, spec *pipeline.Pipeline) (outcome, error) {
	if run.BaseIdentity == "" {
		return outcome{}, nil
	}
	candidates, err := s.Store.Outcomes(ctx, run.BaseIdentity)
	if err != nil {
		return outcome{}, fmt.Errorf("look for an earlier build of the same inputs: %w", err)
	}
	succeeded := false
	for index := range candidates {
		candidate := &candidates[index]
		switch {
		case candidate.PromotedRun != run.PromotedRun:
		case candidate.Status == "succeeded":
			succeeded = true
			published, usable, err := s.storedOutputs(ctx, candidate.ID, spec)
			if err != nil {
				return outcome{}, err
			}
			if usable {
				return outcome{built: candidate, published: published}, nil
			}
		// A failure that passed on retry is known not to come from the inputs,
		// even if the run that passed has since been deleted.
		case !succeeded && run.Promotion == "" && candidate.Failure != nil && candidate.Failure.Kind == FailureBuild && candidate.PassedOnRetry == "":
			return outcome{failed: candidate}, nil
		}
	}
	return outcome{}, nil
}

// storedOutputs returns what a run published and whether all of it, covering
// every package the pipeline declares, is still in the package store.
func (s *Service) storedOutputs(ctx context.Context, runID string, spec *pipeline.Pipeline) ([]RunPackage, bool, error) {
	records, err := s.Store.RunPackages(ctx, runID)
	if err != nil {
		return nil, false, fmt.Errorf("read the packages of run %s: %w", runID, err)
	}
	var published []RunPackage
	seen := map[string]bool{}
	for _, record := range records {
		if record.Role != PackagePublished {
			continue
		}
		_, err := s.Packages.Entry(ctx, record.Package, packagestore.EntryName(record.Commit, record.Digest, record.Profile))
		if errors.Is(err, packagestore.ErrNotFound) {
			return nil, false, nil
		}
		if err != nil {
			return nil, false, fmt.Errorf("check package %q of run %s: %w", record.Package, runID, err)
		}
		published = append(published, record)
		seen[record.Package] = true
	}
	for name := range spec.Packages {
		if !seen[name] {
			return nil, false, nil
		}
	}
	return published, true, nil
}

// reuse records a run that takes an earlier run's outputs instead of building:
// it runs no stages, records the same consumed and published packages, and
// moves version labels to the earlier run's entries when this commit is the
// default branch's head.
func (s *Service) reuse(ctx context.Context, repo Repository, prepared preparedRun, run Run, original Run, published []RunPackage) (Run, error) {
	run.ReusedRun = original.ID
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, errors.Join(fmt.Errorf("record run: %w", err), prepared.remove())
	}
	err := s.recordPackages(ctx, run.ID, prepared)
	if err == nil {
		err = s.relabel(ctx, repo, run, packageVersions(prepared.spec.Packages, run.Version), published)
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
		return run, errors.Join(err, fmt.Errorf("record final run state: %w", saveErr))
	}
	return run, err
}

// relabel records a reuse's published packages, pointing version labels at the
// earlier entries when the commit is still the default branch's head.
func (s *Service) relabel(ctx context.Context, repo Repository, run Run, packages map[string]pipeline.Package, published []RunPackage) error {
	setLabel, err := s.versionLabels(ctx, repo, run, packages)
	if err != nil {
		return err
	}
	for _, record := range published {
		label := ""
		if version := packages[record.Package].Version; version != "" && setLabel != nil {
			entry := packagestore.EntryName(record.Commit, record.Digest, record.Profile)
			if err := setLabel(ctx, record.Package, version, entry); err != nil {
				return err
			}
			label = version
		}
		if err := s.Store.SaveRunPackage(ctx, RunPackage{
			RunID: run.ID, Role: PackagePublished, Package: record.Package, Selector: label,
			Digest: record.Digest, Commit: record.Commit, Repository: record.Repository,
			ProducerRunID: record.ProducerRunID, Profile: record.Profile,
		}); err != nil {
			return fmt.Errorf("record package %q: %w", record.Package, err)
		}
		if label == "" {
			continue
		}
		stored, err := s.Packages.Load(ctx, record.Package)
		if err != nil {
			return fmt.Errorf("read package %q: %w", record.Package, err)
		}
		if err := s.Store.IndexPackage(ctx, stored); err != nil {
			return fmt.Errorf("index package %q: %w", record.Package, err)
		}
	}
	return nil
}

type preparedRun struct {
	root     string
	checkout string
	spec     *pipeline.Pipeline
	order    []string
	// dependencies holds the resolved package of each declared dependency.
	dependencies map[string]packagestore.Entry
	// version is the build's version, or nil when the commit has no version file.
	version *version.Build
	// signing holds what each certificate ID the pipeline signs with means.
	signing map[string]signing.Resolved
	// promotion is set when the run promotes a build.
	promotion *promotion
	// eventID and returns are those of the request: which job this is, and
	// whether it comes back when this process stops.
	eventID string
	returns bool
	// skipped says why a stage does not run. Only a local build leaves any out.
	skipped map[string]string
	// local is set for a build of a folder.
	local *localSource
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
	root, err := os.MkdirTemp(s.Workspace, runDirectory(run.ID))
	if err != nil {
		return prepared, fmt.Errorf("create run workspace: %w", err)
	}
	prepared.root = root
	prepared.checkout = filepath.Join(root, "checkout")
	if err := s.Git.Checkout(ctx, repo.URL, run.Commit, prepared.checkout); err != nil {
		return prepared, fmt.Errorf("checkout source: %w", err)
	}
	prepared.spec, prepared.order, err = LoadPipeline(prepared.checkout)
	if err != nil {
		return prepared, err
	}
	_, found, err := versionFile(prepared.checkout, prepared.spec, committed)
	if err != nil || !found {
		return prepared, err
	}
	resolved, err := s.Git.BuildVersion(ctx, repo.URL, run.Commit)
	if err != nil {
		return prepared, fmt.Errorf("work out the build version: %w", err)
	}
	prepared.version = &resolved
	return prepared, nil
}

func (s *Service) dockerForPlatform(platform string) Docker {
	if selector, ok := s.Docker.(PlatformDocker); ok {
		return selector.ForPlatform(platform)
	}
	return s.Docker
}

func (s *Service) checkStageEngines(ctx context.Context, prepared preparedRun) error {
	checked := make(map[string]bool)
	order := prepared.order
	if prepared.promotion != nil {
		order = order[len(prepared.promotion.kept):]
	}
	for _, name := range order {
		stage := prepared.spec.Stages[name]
		platform := stage.Platform
		if stage.Sign != nil {
			if _, err := s.signerRunner(platform, prepared.signing[stage.Sign.Certificate].Signer.Directory); err != nil {
				return fmt.Errorf("%w: stage %q: %w", ErrInfrastructureUnavailable, name, err)
			}
		}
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

func (s *Service) resolveDependencies(ctx context.Context, spec *pipeline.Pipeline) (map[string]packagestore.Entry, error) {
	resolved := make(map[string]packagestore.Entry, len(spec.Dependencies))
	var missing []string
	for _, alias := range sortedKeys(spec.Dependencies) {
		dependency := spec.Dependencies[alias]
		entry, err := s.Packages.Resolve(ctx, dependency.Package, dependency.Version)
		if errors.Is(err, packagestore.ErrNotFound) {
			missing = append(missing, dependency.Package+"@"+dependency.Version)
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve dependency %q: %w", alias, err)
		}
		resolved[alias] = entry
	}
	if len(missing) > 0 {
		return nil, &MissingPackagesError{Packages: missing}
	}
	return resolved, nil
}

// recordPackages records what a run takes, and what its pipeline says it will
// publish, so that both can be seen from its start.
func (s *Service) recordPackages(ctx context.Context, runID string, prepared preparedRun) error {
	for _, alias := range sortedKeys(prepared.dependencies) {
		entry := prepared.dependencies[alias]
		if err := s.Store.SaveRunPackage(ctx, RunPackage{
			RunID: runID, Role: PackageConsumed, Alias: alias,
			Package: entry.Package, Selector: prepared.spec.Dependencies[alias].Version,
			Digest: entry.Digest, Commit: entry.Commit, Repository: entry.Repository, ProducerRunID: entry.RunID,
			Profile: entry.Profile,
		}); err != nil {
			return fmt.Errorf("record dependency %q: %w", alias, err)
		}
	}
	for _, name := range sortedKeys(prepared.spec.Packages) {
		if err := s.Store.SaveRunPackage(ctx, RunPackage{
			RunID: runID, Role: PackageDeclared, Package: name, Profile: prepared.signingProfile(),
		}); err != nil {
			return fmt.Errorf("record declared package %q: %w", name, err)
		}
	}
	return nil
}

func sortedKeys[V any](values map[string]V) []string {
	keys := make([]string, 0, len(values))
	for key := range values {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func stageOutputKey(runID, stage string) string {
	return filepath.Join(runID, "stages", stage)
}

// keepStages finds what a build can take over from an interrupted build of the
// same inputs: its stages, in execution order, up to the first that did not
// succeed or whose stored outputs are gone or changed. All come from one run,
// so that they belong together, and their outputs are copied to this run, so
// that it does not depend on the earlier one. It returns those stages, where
// their outputs are, and why the next stage was not kept if that needs saying.
// A rebuild was asked for so that everything runs, so it keeps nothing.
func (s *Service) keepStages(ctx context.Context, order []string, run Run) (kept []StageRun, outputs map[string]string, note string, err error) {
	outputs = make(map[string]string, len(order))
	if run.RebuildReason != "" {
		return nil, outputs, "", nil
	}
	earlier, err := s.Store.Outcomes(ctx, run.BaseIdentity)
	if err != nil {
		return nil, nil, "", fmt.Errorf("look for an interrupted build of the same inputs: %w", err)
	}
	for _, candidate := range earlier {
		// See findOutcome on why a promotion looks at its own run's only.
		if candidate.PromotedRun != run.PromotedRun {
			continue
		}
		if candidate.Failure == nil || candidate.Failure.Kind != FailureInterrupted && candidate.Failure.Kind != FailureKilled {
			continue
		}
		recorded, err := s.Store.Stages(ctx, candidate.ID)
		if err != nil {
			return nil, nil, "", fmt.Errorf("read the stages of interrupted run %s: %w", candidate.ID, err)
		}
		stages := make(map[string]StageRun, len(recorded))
		for _, stage := range recorded {
			stages[stage.Name] = stage
		}
		for position, name := range order {
			stage, found := stages[name]
			if !found || stage.Status != "succeeded" || stage.OutputHash == "" {
				break
			}
			path, intact, err := s.Artifacts.CopyStored(ctx, stageOutputKey(candidate.ID, name), stageOutputKey(run.ID, name), stage.OutputHash)
			if err != nil {
				return nil, nil, "", fmt.Errorf("keep stage %q of interrupted run %s: %w", name, candidate.ID, err)
			}
			if !intact {
				note = fmt.Sprintf("Running again: this stage succeeded in interrupted run %s, but its stored outputs are missing or changed.", candidate.ID)
				break
			}
			if stage.KeptFrom == "" {
				stage.KeptFrom = candidate.ID
			}
			stage.RunID, stage.Position, stage.Phases = run.ID, position+1, newStagePhases("skipped")
			kept = append(kept, stage)
			outputs[name] = path
		}
		if len(kept) > 0 {
			break
		}
	}
	return kept, outputs, note, nil
}

// execute runs a run's stages and publishes its packages. taken is a stage left
// running that this run continues with, or nil; note says why a stage that was
// left running has to run again.
func (s *Service) execute(ctx context.Context, repo Repository, prepared preparedRun, run *Run, note string, taken *pickedUp) error {
	root, checkout, spec, order := prepared.root, prepared.checkout, prepared.spec, prepared.order
	// How a stage ended is recorded even when the build was cancelled.
	record := context.WithoutCancel(ctx)
	var outputs map[string]string
	first, planned := 0, 0
	if taken != nil {
		first, outputs = taken.earlier, taken.outputs
		planned = first + 1
	}
	// Every stage is recorded before any runs, so that the whole build can be
	// seen from its start. Those that it does not reach stay pending.
	for position := planned; position < len(order); position++ {
		if err := s.Store.SaveStage(record, StageRun{
			RunID: run.ID, Name: order[position], Status: "pending",
			Phases: newStagePhases("pending"), Position: position + 1, Needs: spec.Stages[order[position]].Needs(),
		}); err != nil {
			return fmt.Errorf("record planned stage %q: %w", order[position], err)
		}
	}
	if taken == nil {
		kept, keptOutputs, keptNote, err := s.keepStages(ctx, order, *run)
		if err != nil {
			return err
		}
		if from := prepared.promotion; from != nil && len(kept) < len(from.kept) {
			if kept, keptOutputs, err = s.takeStages(ctx, from, *run); err != nil {
				return err
			}
			keptNote = ""
		}
		for _, stage := range kept {
			if err := s.Store.SaveStage(record, stage); err != nil {
				return fmt.Errorf("record kept stage %q: %w", stage.Name, err)
			}
		}
		first, outputs, note = len(kept), keptOutputs, joinNotes(note, keptNote)
	}
	for position, name := range order {
		continued := taken != nil && position == first
		// A stage taken over goes on whatever happens to this process, so
		// stopping before reaching it must not end the run.
		if err := ctx.Err(); err != nil && (taken == nil || position > first) {
			return fmt.Errorf("stopped before stage %q: %w", name, err)
		}
		if position < first {
			continue
		}
		if reason, skip := prepared.skipped[name]; skip {
			if err := s.skipStage(record, run.ID, name, position, reason); err != nil {
				return err
			}
			continue
		}
		stage := spec.Stages[name]
		var stageRun StageRun
		var from *pickedUp
		if continued {
			from, stageRun = taken, taken.stage
			stageRun.detached, stageRun.leavable = true, true
		} else {
			stageRun = StageRun{
				RunID: run.ID, Name: name, Status: "running", StartedAt: s.now(),
				Phases: newStagePhases("pending"), Position: position + 1,
			}
			if position == first && note != "" {
				stageRun.appendLog("container_setup", note+"\n")
			}
			if err := s.Store.SaveStage(ctx, stageRun); err != nil {
				return fmt.Errorf("record stage %q start: %w", name, err)
			}
		}
		s.progress().StageStarted(name)
		var outputHash, stagePath, containerID string
		var stageErr error
		if stage.Sign != nil {
			outputHash, stagePath, containerID, stageErr = s.executeSignStage(ctx, root, repo, *run, name, stage, prepared, outputs, &stageRun)
		} else {
			outputHash, stagePath, containerID, stageErr = s.executeStage(ctx, root, checkout, repo, *run, name, stage, prepared, outputs, &stageRun, from)
		}
		if stageErr != nil && stageRun.left(ctx) {
			return fmt.Errorf("stage %q: %w", name, ErrLeftRunning)
		}
		stageRun.FinishedAt = s.now()
		if stageErr != nil {
			stageRun.Status, stageRun.Error = unsuccessful(ctx, stageErr)
		} else {
			stageRun.Status = "succeeded"
			stageRun.OutputHash = outputHash
			outputs[name] = stagePath
		}
		if err := s.Store.SaveStage(record, stageRun); err != nil {
			return fmt.Errorf("record stage %q result: %w", name, err)
		}
		s.progress().StageFinished(stageRun)
		s.releaseDetached(&stageRun, stage.Platform, containerID)
		if stageErr != nil {
			for offset, skippedName := range order[position+1:] {
				reason := cmp.Or(prepared.skipped[skippedName], "run stopped after an earlier stage "+stageRun.Status)
				if err := s.skipStage(record, run.ID, skippedName, position+1+offset, reason); err != nil {
					return fmt.Errorf("stage %q failed: %v; %w", name, stageErr, err)
				}
			}
			return fmt.Errorf("stage %q: %w", name, locateFailure(stageErr, &stageRun))
		}
	}
	if err := s.publishPackages(ctx, root, repo, *run, packageVersions(spec.Packages, run.Version), outputs, prepared); err != nil {
		return fmt.Errorf("artifact stashing: %w", err)
	}
	return nil
}

// skipStage records a stage that does not run, by its place in the order.
func (s *Service) skipStage(ctx context.Context, runID, name string, position int, reason string) error {
	if err := s.Store.SaveStage(ctx, StageRun{
		RunID: runID, Name: name, Status: "skipped", StartedAt: s.now(), FinishedAt: s.now(),
		Error: reason, Phases: newStagePhases("skipped"), Position: position + 1,
	}); err != nil {
		return fmt.Errorf("record skipped stage %q: %w", name, err)
	}
	s.progress().StageSkipped(name, reason)
	return nil
}

// packageVersions gives every package the build's version, when there is one.
// Loading the pipeline has already refused a package that sets its own version
// beside a version file.
func packageVersions(packages map[string]pipeline.Package, buildVersion string) map[string]pipeline.Package {
	if buildVersion == "" {
		return packages
	}
	versioned := make(map[string]pipeline.Package, len(packages))
	for name, declared := range packages {
		declared.Version = buildVersion
		versioned[name] = declared
	}
	return versioned
}

// publishPackages collects every declared package before publishing any, then
// moves version labels once all of them are stored.
func (s *Service) publishPackages(ctx context.Context, root string, repo Repository, run Run, packages map[string]pipeline.Package, outputs map[string]string, prepared preparedRun) error {
	names := sortedKeys(packages)
	sources := make(map[string]string, len(names))
	for index, name := range names {
		source := filepath.Join(root, fmt.Sprintf("package-%d", index))
		if err := collectPackage(source, name, packages[name], outputs); err != nil {
			return err
		}
		sources[name] = source
	}
	policies := make(map[string]packagestore.Policy, len(names))
	for _, name := range names {
		if s.Policies == nil {
			break
		}
		policy, err := s.Policies.PackagePolicy(name)
		if err != nil {
			return fmt.Errorf("storage settings of package %q: %w", name, err)
		}
		policies[name] = policy
	}
	// Claim every name first, so a name owned elsewhere publishes nothing.
	for _, name := range names {
		if err := s.Packages.Claim(ctx, name, repo.URL); err != nil {
			return err
		}
	}
	entries := make(map[string]packagestore.Entry, len(names))
	for _, name := range names {
		publication := packagestore.Publication{
			Package: name, Repository: repo.URL, Commit: run.Commit, RunID: run.ID, Source: sources[name],
			Storage: policies[name],
			Profile: prepared.signingProfile(),
		}
		if from := prepared.promotion; from != nil {
			origin := from.origins[name]
			publication.LabelSet, publication.Origin = from.profile, &origin
		}
		if prepared.local != nil {
			publication.Local, publication.Uncommitted = true, prepared.local.uncommitted
		}
		entry, err := s.Packages.Publish(ctx, publication)
		if err != nil {
			return fmt.Errorf("publish package %q: %w", name, err)
		}
		entries[name] = entry
	}
	// A version points to the newest local build, whichever branch it is on.
	setLabel := s.Packages.SetLabel
	if prepared.local == nil {
		var err error
		if setLabel, err = s.versionLabels(ctx, repo, run, packages); err != nil {
			return err
		}
	}
	for _, name := range names {
		entry := entries[name]
		label := ""
		if version := packages[name].Version; version != "" && setLabel != nil {
			if err := setLabel(ctx, name, version, entry.Name); err != nil {
				return err
			}
			label = version
		}
		if err := s.Store.SaveRunPackage(ctx, RunPackage{
			RunID: run.ID, Role: PackagePublished, Package: name, Selector: label,
			Digest: entry.Digest, Commit: entry.Commit, Repository: entry.Repository, ProducerRunID: entry.RunID,
			Profile: entry.Profile,
		}); err != nil {
			return fmt.Errorf("record package %q: %w", name, err)
		}
		stored, err := s.Packages.Load(ctx, name)
		if err != nil {
			return fmt.Errorf("read package %q: %w", name, err)
		}
		if err := s.Store.IndexPackage(ctx, stored); err != nil {
			return fmt.Errorf("index package %q: %w", name, err)
		}
	}
	return nil
}

// versionLabels returns how this run sets version labels, or nil when it may
// not: a promotion releases the version, and a build moves its label while its
// commit is the default branch's head.
func (s *Service) versionLabels(ctx context.Context, repo Repository, run Run, packages map[string]pipeline.Package) (func(ctx context.Context, name, version, entry string) error, error) {
	if run.Promotion != "" {
		return s.Packages.ReleaseLabel, nil
	}
	if move, err := s.stillDefaultBranchHead(ctx, repo, run.Commit, packages); err != nil || !move {
		return nil, err
	}
	return s.Packages.SetLabel, nil
}

// stillDefaultBranchHead reports whether this build may move version labels.
// It reads the branches again, because the head may have moved during the run.
func (s *Service) stillDefaultBranchHead(ctx context.Context, repo Repository, commit string, packages map[string]pipeline.Package) (bool, error) {
	versioned := false
	for _, declared := range packages {
		versioned = versioned || declared.Version != ""
	}
	// When the heads are unknown, the refresh below decides alone.
	if !versioned || !repo.headsUnknown && !isDefaultBranchHead(repo, commit) {
		return false, nil
	}
	current, err := s.RefreshRepository(ctx, repo.URL)
	if err != nil {
		return false, fmt.Errorf("check the default branch before moving version labels: %w", err)
	}
	return isDefaultBranchHead(current, commit), nil
}

func collectPackage(packageRoot, name string, declared pipeline.Package, outputs map[string]string) error {
	if err := os.MkdirAll(packageRoot, 0o700); err != nil {
		return fmt.Errorf("create package %q: %w", name, err)
	}
	for _, file := range declared.Files {
		stageName, sourcePattern, ok := strings.Cut(file.From, "/")
		if !ok {
			stageName = file.From
			sourcePattern = "."
		}
		stageOutput, exists := outputs[stageName]
		if !exists {
			return buildFailure(fmt.Errorf("package %q references unknown stage output %q", name, stageName))
		}
		if err := ensureRelative(sourcePattern); err != nil {
			return buildFailure(fmt.Errorf("package %q source path: %w", name, err))
		}
		destinationName := strings.TrimPrefix(filepath.ToSlash(file.To), "/")
		if err := ensureRelative(destinationName); err != nil {
			return buildFailure(fmt.Errorf("package %q destination path: %w", name, err))
		}
		matches, err := filepath.Glob(filepath.Join(stageOutput, filepath.FromSlash(sourcePattern)))
		if err != nil {
			return fmt.Errorf("package %q source pattern %q: %w", name, sourcePattern, err)
		}
		if len(matches) == 0 {
			return buildFailure(fmt.Errorf("package %q source pattern %q matched no files", name, sourcePattern))
		}
		for _, match := range matches {
			destination := filepath.Join(packageRoot, filepath.FromSlash(destinationName))
			if info, err := os.Stat(match); err != nil {
				return fmt.Errorf("inspect package source: %w", err)
			} else if info.IsDir() || strings.HasSuffix(file.To, "/") || strings.HasSuffix(file.To, "\\") ||
				destinationName == "" || strings.ContainsAny(sourcePattern, "*?[") {
				destination = filepath.Join(destination, filepath.Base(match))
			}
			if err := copyPath(match, destination); err != nil {
				return fmt.Errorf("collect package %q: %w", name, err)
			}
		}
	}
	return nil
}

// stageSource is where a stage's own copy of the source is on this host.
func stageSource(root, stage string) string {
	return filepath.Join(root, "stage-"+safeName(stage), "source")
}

// executeStage runs a stage, or the rest of one that was taken over. The
// container of a detached stage is still there when it returns; the caller
// removes it once the stage's result is recorded.
func (s *Service) executeStage(ctx context.Context, root, checkout string, repo Repository, run Run, name string, stage pipeline.Stage, prepared preparedRun, outputs map[string]string, stageRun *StageRun, taken *pickedUp) (outputHash, outputPath, containerID string, returnErr error) {
	stageDocker := s.dockerForPlatform(stage.Platform)
	source := stageSource(root, name)
	defer func() {
		if containerID == "" || stageRun.detached {
			return
		}
		cleanupContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		// A failed stage may leave files that would block removing the run.
		if err := stageDocker.ReleaseWorkspace(cleanupContext, containerID); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("release stage workspace: %w", err))
		}
		if err := stageDocker.Remove(cleanupContext, containerID); err != nil {
			returnErr = errors.Join(returnErr, fmt.Errorf("remove stage container: %w", err))
		}
	}()
	var stageEnv map[string]string
	if taken != nil {
		containerID, stageEnv = taken.containerID, taken.env
	} else {
		var err error
		if containerID, stageEnv, err = s.setUpStage(ctx, root, checkout, repo, run, name, stage, prepared, outputs, stageRun); err != nil {
			return "", "", containerID, err
		}
	}
	if err := s.runStageSteps(ctx, containerID, stage, stageEnv, prepared, stageRun, taken); err != nil {
		return "", "", containerID, err
	}
	outputHash, outputPath, err := s.stashOutputs(ctx, stageDocker, containerID, source, run.ID, name, stage, stageRun)
	if err != nil {
		return "", "", containerID, err
	}
	if !stageRun.detached {
		containerID = ""
	}
	return outputHash, outputPath, containerID, nil
}

// setUpStage starts a stage's container and fills its inbox. The container ID is
// set whenever there is a container to remove, also when it fails.
func (s *Service) setUpStage(ctx context.Context, root, checkout string, repo Repository, run Run, name string, stage pipeline.Stage, prepared preparedRun, outputs map[string]string, stageRun *StageRun) (containerID string, stageEnv map[string]string, returnErr error) {
	stageDocker := s.dockerForPlatform(stage.Platform)
	source := stageSource(root, name)
	inbox := filepath.Join(filepath.Dir(source), "inbox")
	var image string
	if err := s.runStagePhase(ctx, stageRun, "container_setup", func() (string, error) {
		// Credentials are resolved before anything else so a stage that cannot
		// get one fails before an image is built or a container started.
		resolved, credentialErr := s.resolveStageCredentials(repo, run, name, stage)
		if credentialErr != nil {
			return "", credentialErr
		}
		stageEnv = resolved
		if err := copySourceTree(checkout, source); err != nil {
			return "", fmt.Errorf("prepare isolated source: %w", err)
		}
		if err := os.MkdirAll(inbox, 0o700); err != nil {
			return "", fmt.Errorf("prepare stage inbox: %w", err)
		}
		if err := ensureRelative(stage.Dockerfile); err != nil {
			return "", buildFailure(fmt.Errorf("dockerfile path: %w", err))
		}
		if err := ensureRelative(stage.Context); err != nil {
			return "", buildFailure(fmt.Errorf("container context path: %w", err))
		}
		dockerfile := filepath.Join(source, filepath.FromSlash(stage.Dockerfile))
		contextDir := filepath.Join(source, filepath.FromSlash(stage.Context))
		if err := ensureWithin(source, dockerfile); err != nil {
			return "", buildFailure(fmt.Errorf("dockerfile path: %w", err))
		}
		if err := ensureWithin(source, contextDir); err != nil {
			return "", buildFailure(fmt.Errorf("container context path: %w", err))
		}
		if err := stageDocker.CheckBuildReadiness(ctx); err != nil {
			return "", fmt.Errorf("Docker engine for platform %q is unavailable: %w", stage.Platform, err)
		}
		if err := s.locateBeforeStart(ctx, stageDocker, stageRun); err != nil {
			return "", err
		}
		var detail string
		var err error
		image, detail, err = s.ensureImage(ctx, stageDocker, repo, run.Commit, stage, contextDir, dockerfile, stageRun)
		if err != nil {
			return detail, err
		}
		containerID, err = s.startStage(ctx, stageDocker, stageRun, image, source, inbox)
		if err != nil {
			return detail, fmt.Errorf("start stage container: %w", err)
		}
		if containerID == "" {
			return detail, fmt.Errorf("start stage container: Docker returned an empty container ID")
		}
		if stage.Platform != "" {
			detail += " Platform " + stage.Platform + "."
		}
		return detail, nil
	}); err != nil {
		return containerID, nil, err
	}
	if err := s.runStagePhase(ctx, stageRun, "inbox_transfer", func() (string, error) {
		if len(stage.Inbox) == 0 {
			return "No inbox artifacts declared.", nil
		}
		aliases := make([]string, 0, len(stage.Inbox))
		for alias := range stage.Inbox {
			aliases = append(aliases, alias)
		}
		sort.Strings(aliases)
		for _, alias := range aliases {
			dependency := stage.Inbox[alias]
			if name, isPackage := strings.CutPrefix(dependency, "dependency."); isPackage {
				if err := transferPackage(ctx, prepared, name, alias, inbox, stageRun); err != nil {
					return "", err
				}
				entry := prepared.dependencies[name]
				s.progress().InboxFilled(InboxItem{Alias: alias, Package: entry.Package,
					Version: prepared.spec.Dependencies[name].Version, Digest: entry.Digest})
				continue
			}
			upstream, exists := outputs[dependency]
			if !exists {
				return "", buildFailure(fmt.Errorf("inbox %q references unavailable stage %q", alias, dependency))
			}
			if !safeAlias(alias) {
				return "", buildFailure(fmt.Errorf("inbox alias %q is not a valid path name", alias))
			}
			if err := copyPath(upstream, filepath.Join(inbox, alias)); err != nil {
				return "", fmt.Errorf("copy inbox %q: %w", alias, err)
			}
			listing, err := listFiles(upstream)
			if err != nil {
				return "", fmt.Errorf("list inbox %q: %w", alias, err)
			}
			stageRun.appendLog("inbox_transfer", fmt.Sprintf("%s (from stage %s):\n%s", alias, dependency, listing))
			s.progress().InboxFilled(InboxItem{Alias: alias, Stage: dependency})
		}
		return "Placed declared inbox artifacts in the read-only inbox.", nil
	}); err != nil {
		return containerID, nil, err
	}
	return containerID, stageEnv, nil
}

// runStageSteps runs a stage's steps, or follows those of a stage taken over.
func (s *Service) runStageSteps(ctx context.Context, containerID string, stage pipeline.Stage, stageEnv map[string]string, prepared preparedRun, stageRun *StageRun, taken *pickedUp) error {
	if taken != nil {
		// The output is read again from its start, so what the last server saved
		// of it goes. The detail tells open pages to start again too.
		delete(stageRun.Logs, "stage_run")
		stageRun.setPhaseDetail("stage_run", "The server restarted while the stage ran, and picked it up again at "+s.now().UTC().Format("15:04:05")+" UTC.")
	}
	return s.runStagePhase(ctx, stageRun, "stage_run", func() (string, error) {
		commands := make([]string, len(stage.Steps))
		for i, command := range stage.Steps {
			commands[i] = command
			for alias := range stage.Inbox {
				commands[i] = strings.ReplaceAll(commands[i], "${{ inbox."+alias+" }}", stageInboxPath(stage.Platform, alias))
			}
			if prepared.version != nil {
				commands[i] = strings.ReplaceAll(commands[i], "${{ build.version }}", prepared.version.String())
				commands[i] = strings.ReplaceAll(commands[i], "${{ build.version_full }}", prepared.version.Full())
			}
		}
		live := s.LiveLogs.open(stageRun.RunID, stageRun.Name, "stage_run")
		defer func() { live.end(stageRun.left(ctx)) }()
		announce := s.Progress != nil
		var shown io.Writer = live
		follower := &stepFollower{commands: commands, started: s.progress().StepStarted, output: s.progress().Output}
		if announce {
			shown = io.MultiWriter(live, follower)
		} else {
			for _, command := range commands {
				stageRun.appendLog("stage_run", "$ "+command)
				_, _ = io.WriteString(live, "$ "+command+"\n")
			}
		}
		steps := maskTo(shown, stageEnv)
		var output string
		var err error
		if taken != nil {
			output, err = s.followTaken(ctx, stage.Platform, containerID, steps)
		} else {
			output, err = s.runSteps(ctx, s.dockerForPlatform(stage.Platform), prepared, stageRun, stage.Platform, containerID, stageScript(stage.Platform, commands, announce), stageEnv, steps)
		}
		follower.close()
		// Best effort: hide the injected values wherever the step output or an
		// error could carry them. Transformed values are not caught.
		output, step, status, stepFailed := stepResult(maskValues(output, stageEnv))
		if announce {
			output = logBySteps(output, commands)
			if !stepFailed {
				// Windows scripts do not say which step failed, but the last one
				// that was announced is the one that ended the script.
				step, status, stepFailed = follower.failed(err)
			}
		}
		stageRun.appendLog("stage_run", output)
		if err != nil {
			masked := maskedError{message: "execute container: " + maskValues(err.Error(), stageEnv), err: err}
			if stepFailed {
				// The steps ran and one of them failed; without the marker the
				// engine itself failed, which is infrastructure.
				return "", stepFailure(masked, commands, step, status)
			}
			return "", masked
		}
		if taken != nil {
			return "Executed configured build steps. The server restarted while the stage ran, and picked it up again.", nil
		}
		return "Executed configured build steps.", nil
	})
}

// stashOutputs collects and stores a stage's declared outputs, and removes its
// container unless the stage is detached.
func (s *Service) stashOutputs(ctx context.Context, stageDocker Docker, containerID, source, runID, name string, stage pipeline.Stage, stageRun *StageRun) (outputHash, outputPath string, returnErr error) {
	err := s.runStagePhase(ctx, stageRun, "output_stashing", func() (string, error) {
		delete(stageRun.Logs, "output_stashing")
		if err := stageDocker.ReleaseWorkspace(ctx, containerID); err != nil {
			return "", fmt.Errorf("release stage workspace: %w", err)
		}
		outputRoot := filepath.Join(filepath.Dir(source), "outbox")
		if err := os.MkdirAll(outputRoot, 0o700); err != nil {
			return "", err
		}
		for _, pattern := range stage.Outbox {
			if err := ensureRelative(pattern); err != nil {
				return "", buildFailure(fmt.Errorf("outbox path %q: %w", pattern, err))
			}
		}
		collectFrom, err := stageDocker.CollectOutbox(ctx, containerID, stage.Outbox)
		if err != nil {
			return "", fmt.Errorf("collect stage outbox: %w", err)
		}
		if collectFrom == "" {
			collectFrom = source
		}
		for _, pattern := range stage.Outbox {
			matches, err := filepath.Glob(filepath.Join(collectFrom, filepath.FromSlash(pattern)))
			if err != nil {
				return "", fmt.Errorf("outbox pattern %q: %w", pattern, err)
			}
			if len(matches) == 0 {
				return "", buildFailure(fmt.Errorf("outbox pattern %q matched no files", pattern))
			}
			for _, match := range matches {
				if err := ensureWithin(collectFrom, match); err != nil {
					return "", err
				}
				rel, err := filepath.Rel(collectFrom, match)
				if err != nil {
					return "", err
				}
				if err := copyPath(match, filepath.Join(outputRoot, rel)); err != nil {
					return "", fmt.Errorf("collect outbox path %q: %w", pattern, err)
				}
			}
		}
		outputHash, outputPath, err = s.Artifacts.Store(ctx, stageOutputKey(runID, name), outputRoot)
		if err != nil {
			return "", fmt.Errorf("store stage outputs: %w", err)
		}
		files, err := filesUnder(outputRoot)
		if err != nil {
			return "", fmt.Errorf("list stage outputs: %w", err)
		}
		stageRun.appendLog("output_stashing", describeFiles(files))
		s.progress().OutboxKept(files)
		if !stageRun.detached {
			if err := stageDocker.Remove(ctx, containerID); err != nil {
				return "", fmt.Errorf("remove stage container: %w", err)
			}
		}
		return "Stored declared stage outputs.", nil
	})
	return outputHash, outputPath, err
}

// transferPackage copies a resolved dependency into the inbox and checks that
// what arrived is what was published.
func transferPackage(ctx context.Context, prepared preparedRun, name, alias, inbox string, stageRun *StageRun) error {
	entry, exists := prepared.dependencies[name]
	if !exists {
		return fmt.Errorf("inbox %q references unresolved dependency %q", alias, name)
	}
	if !safeAlias(alias) {
		return fmt.Errorf("inbox alias %q is not a valid path name", alias)
	}
	destination := filepath.Join(inbox, alias)
	if err := entry.Extract(ctx, destination); err != nil {
		return fmt.Errorf("copy inbox %q: %w", alias, err)
	}
	digest, _, err := packagestore.Digest(destination)
	if err != nil {
		return fmt.Errorf("check inbox %q: %w", alias, err)
	}
	if digest != entry.Digest {
		return fmt.Errorf("package %s in the store does not match its digest %s", entry.Package, entry.Digest)
	}
	listing, err := listFiles(destination)
	if err != nil {
		return fmt.Errorf("list inbox %q: %w", alias, err)
	}
	stageRun.appendLog("inbox_transfer", fmt.Sprintf("%s (package %s@%s, %s, commit %s, signing profile %s):\n%s",
		alias, entry.Package, prepared.spec.Dependencies[name].Version, entry.Digest, entry.Commit, entry.Profile, listing))
	return nil
}

// maxPhaseLog bounds the stored output of one phase. The end is kept because
// that is where failures are reported.
const maxPhaseLog = 1 << 20

func (stage *StageRun) appendLog(phase, text string) {
	log := AppendLog(stage.Logs[phase], text)
	if log == "" {
		return
	}
	if stage.Logs == nil {
		stage.Logs = make(map[string]string)
	}
	stage.Logs[phase] = log
}

func (stage *StageRun) setPhaseDetail(name, detail string) {
	for index := range stage.Phases {
		if stage.Phases[index].Name == name {
			stage.Phases[index].Detail = detail
		}
	}
}

func newStagePhases(status string) []StagePhaseRun {
	return []StagePhaseRun{
		{Name: "container_setup", Status: status},
		{Name: "inbox_transfer", Status: status},
		{Name: "stage_run", Status: status},
		{Name: "output_stashing", Status: status},
	}
}

// InboxRoot is where a stage container on the platform sees its inbox.
func InboxRoot(platform string) string {
	if strings.HasPrefix(platform, "windows/") {
		return `C:\inbox`
	}
	return "/inbox"
}

func stageInboxPath(platform, alias string) string {
	if strings.HasPrefix(platform, "windows/") {
		return InboxRoot(platform) + `\` + alias
	}
	return InboxRoot(platform) + "/" + alias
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
	if stage.left(ctx) {
		return ErrLeftRunning
	}
	phase.Status = "running"
	if phase.StartedAt.IsZero() { // set already in a stage taken over
		phase.StartedAt = s.now()
	}
	if err := s.Store.SaveStage(ctx, *stage); err != nil {
		return fmt.Errorf("record %s phase start: %w", name, err)
	}
	s.progress().PhaseStarted(name)
	detail, phaseErr := execute()
	if stage.left(ctx) {
		return ErrLeftRunning
	}
	phase.Detail = detail
	phase.FinishedAt = s.now()
	if phaseErr != nil {
		phase.Status, phase.Error = unsuccessful(ctx, phaseErr)
	} else {
		phase.Status = "succeeded"
	}
	if err := s.Store.SaveStage(context.WithoutCancel(ctx), *stage); err != nil {
		return errors.Join(phaseErr, fmt.Errorf("record %s phase result: %w", name, err))
	}
	s.progress().PhaseFinished(*phase)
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

// NormalizeRepositoryURL is the form of a repository URL that compares equal
// for every spelling of the same repository: a lower-case scheme and host, and
// no trailing slash, ".git", query or fragment.
func NormalizeRepositoryURL(value string) string {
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

// resolveStageCredentials returns the environment variables for the
// credentials a stage requests, or nil when it requests none.
func (s *Service) resolveStageCredentials(repo Repository, run Run, stageName string, stage pipeline.Stage) (map[string]string, error) {
	if len(stage.Credentials) == 0 {
		return nil, nil
	}
	if s.Credentials == nil {
		return nil, fmt.Errorf("stage requests credentials %s but none are configured", strings.Join(stage.Credentials, ", "))
	}
	return s.Credentials.StageEnv(credentials.Consumer{
		Repo: repo.URL, RepoName: repo.FullName, Stage: stageName, RunID: run.ID,
	}, stage.Credentials)
}

// maskedError reports a message with injected values hidden while keeping the
// original error for errors.Is and errors.As.
type maskedError struct {
	message string
	err     error
}

func (e maskedError) Error() string { return e.message }
func (e maskedError) Unwrap() error { return e.err }
