package build

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"app/internal/packagestore"
	"app/internal/pipeline"
	"app/internal/signing"
)

// A promotion releases a finished build. It is a run of its own that starts
// from the stored outputs of the build's stages, and runs again only the stages
// whose result differs in a release: those that sign, those that take a
// dependency whose released package has other contents, and those that depend on
// either. Those stages come last in the promotion's order, so to the rest of
// the engine it is a run that has already finished its first stages.

// ErrPromotionRefused means a build cannot be promoted as things are. Nothing
// ran and no run is recorded.
var ErrPromotionRefused = errors.New("the build cannot be promoted")

func refusePromotion(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrPromotionRefused}, args...)...)
}

// UnreleasedDependenciesError refuses a promotion until the packages that the
// build consumed are promoted.
type UnreleasedDependenciesError struct {
	Profile  string
	Packages []string
}

func (e *UnreleasedDependenciesError) Error() string {
	return fmt.Sprintf("%v: it was built with packages that have not been promoted to profile %q; promote these first: %s",
		ErrPromotionRefused, e.Profile, strings.Join(e.Packages, ", "))
}
func (e *UnreleasedDependenciesError) Unwrap() error { return ErrPromotionRefused }

// promotion is what a promotion run was prepared with.
type promotion struct {
	profile string
	// original is the build being promoted: the run that ran the stages.
	original Run
	// kept are the stages taken from it, which come first in the run's order.
	kept []StageRun
	// origins are the packages it published, by name.
	origins map[string]packagestore.Origin
}

// CheckPromotion works out whether a build can be promoted, without running or
// recording anything, and returns the request that promotes it. The promotion
// checks everything again when it starts.
func (s *Service) CheckPromotion(ctx context.Context, runID, name string) (TriggerRequest, error) {
	original, err := s.promotable(ctx, runID)
	if err != nil {
		return TriggerRequest{}, err
	}
	repositories, err := s.Store.Repositories(ctx)
	if err != nil {
		return TriggerRequest{}, err
	}
	index := slices.IndexFunc(repositories, func(repo Repository) bool { return repo.ID == original.Repository })
	if index < 0 {
		return TriggerRequest{}, refusePromotion("the repository of run %s is not registered", runID)
	}
	repo, err := s.RefreshRepository(ctx, repositories[index].URL)
	if err != nil {
		return TriggerRequest{}, err
	}
	check := Run{ID: "promotion-check", Repository: repo.ID, Commit: original.Commit, Promotion: name, PromotedRun: original.ID}
	prepared, err := s.preparePromotion(ctx, repo, &check)
	if err := errors.Join(err, prepared.remove()); err != nil {
		return TriggerRequest{}, err
	}
	return TriggerRequest{RepositoryURL: repo.URL, Commit: original.Commit, Promotion: name, PromotedRun: original.ID}, nil
}

// ReleaseVersion returns the version of a commit, after checking that the
// promotion accepts the commit. It needs no build, and reads only what the last
// refresh of the repository brought.
func (s *Service) ReleaseVersion(ctx context.Context, repositoryURL, commit, promotion string) (string, error) {
	if err := s.Git.EnsureCommit(ctx, repositoryURL, commit); err != nil {
		return "", err
	}
	if _, err := s.promotionPolicy(ctx, Repository{URL: repositoryURL}, Run{Commit: commit, Promotion: promotion}); err != nil {
		return "", err
	}
	resolved, err := s.Git.BuildVersion(ctx, repositoryURL, commit)
	if err != nil {
		return "", err
	}
	return resolved.String(), nil
}

// promotable returns the build a run stands for: the run itself, or the one
// whose outputs it reused.
func (s *Service) promotable(ctx context.Context, runID string) (Run, error) {
	if runID == "" {
		return Run{}, refusePromotion("no run was named")
	}
	for id := runID; ; {
		runs, err := s.Store.Runs(ctx, id)
		if err != nil {
			return Run{}, err
		}
		if len(runs) != 1 {
			return Run{}, refusePromotion("there is no record of run %s", id)
		}
		run := runs[0]
		switch {
		case run.Promotion != "":
			return Run{}, refusePromotion("run %s is itself a promotion; promote run %s, the build it came from", id, run.PromotedRun)
		case run.Status != "succeeded":
			return Run{}, refusePromotion("run %s did not succeed (it is %s)", id, run.Status)
		case run.ReusedRun == "" || run.ReusedRun == id:
			return run, nil
		}
		id = run.ReusedRun
	}
}

// preparePromotion prepares the run of a promotion, whose Promotion and
// PromotedRun say what to promote and how. The returned value must be removed
// even when it fails.
func (s *Service) preparePromotion(ctx context.Context, repo Repository, run *Run) (preparedRun, error) {
	original, err := s.promotable(ctx, run.PromotedRun)
	if err != nil {
		return preparedRun{}, err
	}
	run.PromotedRun = original.ID
	if original.Repository != repo.ID || original.Commit != run.Commit {
		return preparedRun{}, refusePromotion("run %s built another commit", original.ID)
	}
	if err := s.Git.EnsureCommit(ctx, repo.URL, run.Commit); err != nil {
		return preparedRun{}, fmt.Errorf("ensure the promoted commit is available: %w", err)
	}
	policy, err := s.promotionPolicy(ctx, repo, *run)
	if err != nil {
		return preparedRun{}, err
	}
	prepared, err := s.prepare(ctx, repo, *run)
	if err != nil {
		return prepared, err
	}
	if prepared.version != nil {
		run.Version = prepared.version.String()
	}
	if run.Version != original.Version {
		return prepared, refusePromotion("run %s has version %q, but its commit now gives %q", original.ID, original.Version, run.Version)
	}
	prepared.promotion = &promotion{profile: policy.Profile, original: original}
	if err := s.findOrigins(ctx, *run, prepared); err != nil {
		return prepared, err
	}
	changed, err := s.releasedDependencies(ctx, &prepared)
	if err != nil {
		return prepared, err
	}
	if err := s.keepUnchangedStages(ctx, &prepared, changed); err != nil {
		return prepared, err
	}
	return prepared, s.resolveSigning(ctx, repo, &prepared)
}

// promotionPolicy looks up the promotion and checks that the commit may be
// promoted with it.
func (s *Service) promotionPolicy(ctx context.Context, repo Repository, run Run) (signing.Promotion, error) {
	if s.Signing == nil {
		return signing.Promotion{}, refusePromotion("no control repo is configured to define promotions")
	}
	defined, err := s.Signing.Promotions()
	if err != nil {
		return signing.Promotion{}, err
	}
	policy, found := defined[run.Promotion]
	if !found {
		known := "it defines none"
		if len(defined) > 0 {
			known = "it defines " + strings.Join(sortedKeys(defined), ", ")
		}
		return signing.Promotion{}, refusePromotion("the control repo does not define promotion %q under signing.promotions; %s", run.Promotion, known)
	}
	branches, err := s.Git.BranchesContaining(ctx, repo.URL, run.Commit)
	if err != nil {
		return signing.Promotion{}, fmt.Errorf("find the branches of commit %s: %w", run.Commit, err)
	}
	if !policy.EligibleFrom(branches) {
		return signing.Promotion{}, refusePromotion("commit %s is not eligible for %q: it must be on a branch matching %s",
			run.Commit, run.Promotion, strings.Join(policy.Eligible.ReachableFrom, ", "))
	}
	return policy, nil
}

// findOrigins finds what the original build published, and checks that no other
// commit has been released under the same versions.
func (s *Service) findOrigins(ctx context.Context, run Run, prepared preparedRun) error {
	original := prepared.promotion.original
	records, err := s.Store.RunPackages(ctx, original.ID)
	if err != nil {
		return fmt.Errorf("read the packages of run %s: %w", original.ID, err)
	}
	origins := make(map[string]packagestore.Origin)
	for _, record := range records {
		if record.Role == PackagePublished {
			origins[record.Package] = packagestore.Origin{
				Entry: packagestore.EntryName(record.Commit, record.Digest, record.Profile), RunID: original.ID,
				Promotion: run.ID, Trigger: run.Trigger, Tag: run.Tag,
			}
		}
	}
	prepared.promotion.origins = origins
	packages := packageVersions(prepared.spec.Packages, run.Version)
	if len(packages) == 0 {
		return refusePromotion("its pipeline publishes no packages, so there is nothing to release")
	}
	for _, name := range sortedKeys(packages) {
		if _, published := origins[name]; !published {
			return refusePromotion("there is no record that run %s published package %s", original.ID, name)
		}
		if packages[name].Version == "" {
			continue
		}
		err := s.Packages.CheckRelease(ctx, prepared.promotion.profile, name, packages[name].Version, run.Commit)
		if errors.Is(err, packagestore.ErrReleased) {
			return refusePromotion("%w", err)
		}
		if err != nil {
			return err
		}
	}
	return nil
}

// releasedDependencies replaces each package the original build consumed with
// the one promoted from it, and returns the aliases whose contents differ.
func (s *Service) releasedDependencies(ctx context.Context, prepared *preparedRun) (changed map[string]bool, err error) {
	original := prepared.promotion.original
	records, err := s.Store.RunPackages(ctx, original.ID)
	if err != nil {
		return nil, fmt.Errorf("read the packages of run %s: %w", original.ID, err)
	}
	changed = map[string]bool{}
	prepared.dependencies = map[string]packagestore.Entry{}
	var missing []string
	for _, record := range records {
		if record.Role != PackageConsumed {
			continue
		}
		entry, err := s.Packages.Promoted(ctx, prepared.promotion.profile, record.Package,
			packagestore.EntryName(record.Commit, record.Digest, record.Profile))
		if errors.Is(err, packagestore.ErrNotFound) {
			missing = append(missing, fmt.Sprintf("%s (%s, commit %s, from run %s)", record.Package, record.Selector, record.Commit, record.ProducerRunID))
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("find the released package of dependency %q: %w", record.Alias, err)
		}
		prepared.dependencies[record.Alias] = entry
		changed[record.Alias] = entry.Digest != record.Digest
	}
	if len(missing) > 0 {
		return nil, &UnreleasedDependenciesError{Profile: prepared.promotion.profile, Packages: missing}
	}
	for alias := range prepared.spec.Dependencies {
		if _, found := prepared.dependencies[alias]; !found {
			return nil, refusePromotion("there is no record of the package run %s was given for dependency %q", original.ID, alias)
		}
	}
	return changed, nil
}

// keepUnchangedStages decides which stages are taken from the original build,
// checks that their outputs are still stored, and moves them to the front of
// the order. What runs again includes everything that depends on it, so that is
// still an order of dependencies.
func (s *Service) keepUnchangedStages(ctx context.Context, prepared *preparedRun, changed map[string]bool) error {
	original := prepared.promotion.original
	recorded, err := s.Store.Stages(ctx, original.ID)
	if err != nil {
		return fmt.Errorf("read the stages of run %s: %w", original.ID, err)
	}
	stages := make(map[string]StageRun, len(recorded))
	for _, stage := range recorded {
		stages[stage.Name] = stage
	}
	again := map[string]bool{}
	var kept, rerun []string
	for _, name := range prepared.order {
		if again[name] = runsAgain(prepared.spec.Stages[name], again, changed); again[name] {
			rerun = append(rerun, name)
			continue
		}
		kept = append(kept, name)
		stage := stages[name]
		intact := stage.Status == "succeeded" && stage.OutputHash != ""
		if intact {
			if _, intact, err = s.Artifacts.Stored(ctx, stageOutputKey(original.ID, name), stage.OutputHash); err != nil {
				return fmt.Errorf("check the outputs of stage %q: %w", name, err)
			}
		}
		if !intact {
			return refusePromotion("the stored outputs of stage %s of run %s are gone or changed, so what was tested can no longer be released; "+
				"rebuild the commit with a reason, then promote that build", name, original.ID)
		}
		prepared.promotion.kept = append(prepared.promotion.kept, stage)
	}
	prepared.order = append(kept, rerun...)
	return nil
}

// runsAgain reports whether a promotion has to run a stage: because it signs,
// or because it takes something that differs from what the original build had.
func runsAgain(stage pipeline.Stage, again, changed map[string]bool) bool {
	if stage.Sign != nil {
		return true
	}
	for _, source := range stage.Inbox {
		if alias, isPackage := strings.CutPrefix(source, "dependency."); isPackage && changed[alias] || !isPackage && again[source] {
			return true
		}
	}
	return false
}

// takeStages copies the kept stages of the original build to a promotion.
func (s *Service) takeStages(ctx context.Context, from *promotion, run Run) (kept []StageRun, outputs map[string]string, err error) {
	outputs = make(map[string]string)
	for position, stage := range from.kept {
		path, intact, err := s.Artifacts.CopyStored(ctx, stageOutputKey(from.original.ID, stage.Name), stageOutputKey(run.ID, stage.Name), stage.OutputHash)
		if err != nil {
			return nil, nil, fmt.Errorf("take stage %q of run %s: %w", stage.Name, from.original.ID, err)
		}
		if !intact {
			return nil, nil, fmt.Errorf("the stored outputs of stage %q of run %s were removed", stage.Name, from.original.ID)
		}
		if stage.KeptFrom == "" {
			stage.KeptFrom = from.original.ID
		}
		stage.RunID, stage.Position, stage.Phases = run.ID, position+1, newStagePhases("skipped")
		kept = append(kept, stage)
		outputs[stage.Name] = path
	}
	return kept, outputs, nil
}
