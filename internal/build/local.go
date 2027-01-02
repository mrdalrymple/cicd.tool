package build

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"app/internal/pipeline"
	"app/internal/version"
)

// What started a build of a folder. The second also says that its files were
// not those of its commit.
const (
	TriggerLocal            = "local"
	TriggerLocalUncommitted = "local-uncommitted"
)

// WorkingTree is a folder that is built as it is.
type WorkingTree interface {
	// Copy puts its files in a directory that does not exist yet, with the
	// history of the commit that they are based on.
	Copy(ctx context.Context, destination string) error
	// BaseVersion returns the version of that commit, or version.ErrNone when it
	// states none.
	BaseVersion(ctx context.Context) (version.Build, error)
}

// LocalRequest is a build of a folder's files as they are, without a control
// repo. Its caller makes sure that there is only one at a time for a repository.
type LocalRequest struct {
	RunID      string
	Repository Repository
	// Commit is what the files are based on, and Uncommitted says that they
	// differ from it.
	Commit      string
	Uncommitted bool
	Files       WorkingTree
	// Pipeline reads the pipeline, and PipelineName is what errors call it.
	Pipeline     io.Reader
	PipelineName string
	// Stages are those to run, with the stages they need; empty means all.
	Stages []string
	// CheckCredentials says why a stage that asks for these cannot have them, or
	// nil. It is asked once for each stage.
	CheckCredentials func(names []string) error
}

// LocalBuild is a build of a folder. It is prepared, then planned, then run.
type LocalBuild struct {
	// Stages are the stages asked for, in the order they run.
	Stages []LocalStage
	// Packages are those the pipeline publishes, by name.
	Packages []LocalPackage
	// Dependencies are the packages that the stages take. They are known once the
	// build is planned.
	Dependencies []RunPackage
	// Version is nil when there is no version file.
	Version *version.Build

	service  *Service
	request  LocalRequest
	prepared preparedRun
}

// LocalStage is a stage of a local build. Skipped says why it will not run.
type LocalStage struct {
	Name, Platform string
	Credentials    []string
	Skipped        string
}

// LocalPackage is a package of a local build. NotMade says why not.
type LocalPackage struct{ Name, Version, NotMade string }

// localSource is what a run keeps of its request.
type localSource struct{ uncommitted bool }

// NewRunID returns an ID for a run.
func NewRunID() (string, error) {
	id := make([]byte, 16)
	if _, err := rand.Read(id); err != nil {
		return "", fmt.Errorf("generate run ID: %w", err)
	}
	return hex.EncodeToString(id), nil
}

// PrepareLocal copies the folder's files and reads their pipeline. It also ends
// what an earlier build of the repository that was killed left behind. Close must
// be called unless it fails.
func (s *Service) PrepareLocal(ctx context.Context, request LocalRequest) (_ *LocalBuild, returnErr error) {
	if !validCommit(request.Commit) {
		return nil, fmt.Errorf("commit must be a full 40- or 64-character hexadecimal SHA")
	}
	if err := s.CloseKilled(ctx, request.Repository.ID); err != nil {
		return nil, err
	}
	// Known from here on, so that a cleanup finds what is left if this is killed.
	repo := request.Repository
	repo.UpdatedAt = s.now()
	if err := s.Store.SaveRepository(ctx, repo); err != nil {
		return nil, err
	}
	local := &LocalBuild{service: s, request: request}
	local.prepared.local = &localSource{uncommitted: request.Uncommitted}
	root, err := os.MkdirTemp(s.Workspace, localDirectory(request.Repository.ID))
	if err != nil {
		return nil, fmt.Errorf("create run workspace: %w", err)
	}
	local.prepared.root = root
	defer func() {
		if returnErr != nil {
			returnErr = errors.Join(returnErr, local.Close())
		}
	}()
	local.prepared.checkout = filepath.Join(root, "checkout")
	if err := request.Files.Copy(ctx, local.prepared.checkout); err != nil {
		return nil, fmt.Errorf("copy the files to build: %w", err)
	}
	const where = "among the files to build (those that Git ignores are left out)"
	spec, order, err := loadPipeline(request.Pipeline, request.PipelineName, local.prepared.checkout, where)
	if err != nil {
		return nil, err
	}
	if local.Version, err = local.version(ctx, spec, where); err != nil {
		return nil, err
	}
	local.prepared.version = local.Version
	local.prepared.spec = spec
	if local.prepared.order, err = selectStages(spec, order, request.Stages); err != nil {
		return nil, err
	}
	for _, name := range local.prepared.order {
		stage := spec.Stages[name]
		local.Stages = append(local.Stages, LocalStage{Name: name, Platform: stage.Platform, Credentials: stage.Credentials})
	}
	return local, nil
}

func runDirectory(runID string) string { return "run-" + safeName(runID) + "-" }

// localDirectory starts the name of the folder that a repository's local build
// works in. There is one such build at a time.
func localDirectory(repositoryID string) string { return "run-" + safeName(repositoryID) + "-" }

// CloseKilled ends the runs of a repository that are still marked as running, and
// removes what its local builds worked in, also those that had no run yet.
// The caller makes sure that no build of it runs, so what ran them is gone.
func (s *Service) CloseKilled(ctx context.Context, repositoryID string) error {
	entries, err := os.ReadDir(s.Workspace)
	if err != nil {
		return fmt.Errorf("find what killed builds left: %w", err)
	}
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), localDirectory(repositoryID)) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.Workspace, entry.Name())); err != nil {
			return fmt.Errorf("remove what a killed build left: %w", err)
		}
	}
	runs, err := s.Store.Runs(ctx, "")
	if err != nil {
		return err
	}
	for _, run := range runs {
		if run.Repository != repositoryID || run.Status != "running" {
			continue
		}
		if _, _, err := s.Store.CloseRun(ctx, run.ID, false, s.now()); err != nil {
			return err
		}
	}
	return nil
}

// version works out the version of the files. They count, not the commit: a
// version that was changed but not committed is one that starts to count.
func (l *LocalBuild) version(ctx context.Context, spec *pipeline.Pipeline, where string) (*version.Build, error) {
	path, found, err := versionFile(l.prepared.checkout, spec, where)
	if err != nil || !found {
		return nil, err
	}
	content, err := os.ReadFile(filepath.Join(l.prepared.checkout, filepath.FromSlash(path)))
	if err != nil {
		return nil, fmt.Errorf("read version file %q: %w", path, err)
	}
	number, err := version.Parse(content)
	if err != nil {
		return nil, fmt.Errorf("version file %q: %w", path, err)
	}
	result := &version.Build{Number: number, Commit: l.request.Commit, Local: true}
	base, err := l.request.Files.BaseVersion(ctx)
	switch {
	case errors.Is(err, version.ErrNone):
	case err != nil:
		return nil, fmt.Errorf("work out the build version: %w", err)
	case base.Number == number:
		result.Height = base.Height
	}
	return result, nil
}

// selectStages returns the named stages and those they need, in order.
func selectStages(spec *pipeline.Pipeline, order, names []string) ([]string, error) {
	if len(names) == 0 {
		return order, nil
	}
	wanted := map[string]bool{}
	for _, name := range names {
		if _, exists := spec.Stages[name]; !exists {
			return nil, fmt.Errorf("the pipeline has no stage %q; its stages are %s", name, strings.Join(order, ", "))
		}
		wanted[name] = true
	}
	// What a stage needs comes before it.
	for _, name := range slices.Backward(order) {
		if wanted[name] {
			for _, need := range spec.Stages[name].Needs() {
				wanted[need] = true
			}
		}
	}
	return slices.DeleteFunc(slices.Clone(order), func(name string) bool { return !wanted[name] }), nil
}

// ErrNothingToRun means that no stage of a local build can run here.
var ErrNothingToRun = errors.New("no stage of this build can run here")

// Plan works out which stages can run, and finds the packages that those take. It
// fails with a MissingPackagesError when one was never built here.
func (l *LocalBuild) Plan(ctx context.Context) error {
	spec := l.prepared.spec
	l.prepared.skipped = map[string]string{}
	engines := map[string]error{}
	runs := 0
	for index := range l.Stages {
		stage := &l.Stages[index]
		reason, err := l.whySkip(ctx, stage.Name, engines)
		if err != nil {
			return err
		}
		if stage.Skipped = reason; reason != "" {
			l.prepared.skipped[stage.Name] = reason
		} else {
			runs++
		}
	}
	l.Packages = l.Packages[:0]
	for _, name := range sortedKeys(spec.Packages) {
		made := LocalPackage{Name: name, Version: spec.Packages[name].Version}
		if l.Version != nil {
			made.Version = l.Version.String()
		}
		made.NotMade = l.whyNotMade(spec.Packages[name])
		l.Packages = append(l.Packages, made)
	}
	if runs == 0 {
		return ErrNothingToRun
	}
	// Only what the stages that run take has to be there.
	taken := *spec
	taken.Dependencies = map[string]pipeline.Dependency{}
	for _, stage := range l.Stages {
		if stage.Skipped != "" {
			continue
		}
		for _, source := range spec.Stages[stage.Name].Inbox {
			if alias, isPackage := strings.CutPrefix(source, "dependency."); isPackage {
				taken.Dependencies[alias] = spec.Dependencies[alias]
			}
		}
	}
	resolved, err := l.service.resolveDependencies(ctx, &taken)
	if err != nil {
		return err
	}
	l.prepared.dependencies = resolved
	l.Dependencies = nil
	for _, alias := range sortedKeys(resolved) {
		entry := resolved[alias]
		l.Dependencies = append(l.Dependencies, RunPackage{RunID: l.request.RunID, Role: PackageConsumed, Alias: alias,
			Package: entry.Package, Selector: taken.Dependencies[alias].Version, Digest: entry.Digest, Commit: entry.Commit})
	}
	return nil
}

// whySkip says why a stage cannot run here, or "". The stages before it have
// been looked at.
func (l *LocalBuild) whySkip(ctx context.Context, name string, engines map[string]error) (string, error) {
	stage := l.prepared.spec.Stages[name]
	if stage.Sign != nil {
		return fmt.Sprintf("signing with certificate %q needs a control repo", stage.Sign.Certificate), nil
	}
	for _, need := range stage.Needs() {
		if _, skipped := l.prepared.skipped[need]; skipped {
			return fmt.Sprintf("needs stage %s, which is skipped", need), nil
		}
	}
	if len(stage.Credentials) > 0 && l.request.CheckCredentials != nil {
		if err := l.request.CheckCredentials(stage.Credentials); err != nil {
			return err.Error(), nil
		}
	}
	err, checked := engines[stage.Platform]
	if !checked {
		err = l.service.dockerForPlatform(stage.Platform).CheckBuildReadiness(ctx)
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		engines[stage.Platform] = err
	}
	if err != nil {
		return strings.TrimSpace(err.Error()), nil
	}
	return "", nil
}

func (l *LocalBuild) whyNotMade(declared pipeline.Package) string {
	for _, file := range declared.Files {
		stage, _, _ := strings.Cut(file.From, "/")
		if _, skipped := l.prepared.skipped[stage]; skipped {
			return "needs stage " + stage + ", which is skipped"
		}
		if !slices.Contains(l.prepared.order, stage) {
			return "needs stage " + stage + ", which was not asked for"
		}
	}
	return ""
}

// Run builds what was planned and records it.
func (l *LocalBuild) Run(ctx context.Context) (Run, error) {
	s, request := l.service, l.request
	run := Run{
		ID: request.RunID, Repository: request.Repository.ID, Commit: request.Commit,
		Status: "running", Trigger: TriggerLocal, StartedAt: s.now(), Attempts: 1,
	}
	if request.Uncommitted {
		run.Trigger = TriggerLocalUncommitted
	}
	if l.Version != nil {
		run.Version = l.Version.String()
	}
	repo := request.Repository
	// It has no identity, because nothing says what its files were. So it reuses no
	// other build, and no other build reuses it.
	if err := s.Store.SaveRun(ctx, run); err != nil {
		return Run{}, fmt.Errorf("record run: %w", err)
	}
	err := s.recordPackages(ctx, run.ID, l.prepared)
	if err == nil {
		prepared, spec := l.prepared, *l.prepared.spec
		spec.Packages = maps.Clone(spec.Packages)
		for _, declared := range l.Packages {
			if declared.NotMade != "" {
				delete(spec.Packages, declared.Name)
			}
		}
		prepared.spec = &spec
		err = s.execute(ctx, repo, prepared, &run, "", nil)
	}
	run, err = s.finish(ctx, repo, l.prepared, run, err)
	l.prepared.root = ""
	return run, err
}

// StageOutput is the folder that holds the outputs of a stage that ran.
func (l *LocalBuild) StageOutput(ctx context.Context, stage StageRun) (path string, kept bool, err error) {
	return l.service.Artifacts.Stored(ctx, stageOutputKey(stage.RunID, stage.Name), stage.OutputHash)
}

// Close removes the copy of the files.
func (l *LocalBuild) Close() error {
	err := l.prepared.remove()
	l.prepared.root = ""
	return err
}
