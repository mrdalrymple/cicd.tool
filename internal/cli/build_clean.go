package cli

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/product"
	"app/internal/source"
)

// keptBuilds is how many builds of a repository are kept.
const keptBuilds = 10

// runsOf returns the builds of a repository, the newest first.
func (b *folderBuilds) runsOf(ctx context.Context, repositoryID string) ([]build.Run, error) {
	runs, err := b.store.Runs(ctx, "")
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(runs, func(run build.Run) bool { return run.Repository != repositoryID }), nil
}

// packagesOf returns the packages that a repository made.
func (b *folderBuilds) packagesOf(ctx context.Context, repository build.Repository) ([]packagestore.Package, error) {
	all, err := b.packages.List(ctx)
	if err != nil {
		return nil, err
	}
	owner := packagestore.RepositoryIdentity(repository.URL)
	return slices.DeleteFunc(all, func(pkg packagestore.Package) bool { return pkg.Owner != owner }), nil
}

// cleanUp removes the old builds of a repository after a new one, the packages
// that nothing needs any more, and the stage images that no build has used for
// a while. The caller has the repository's lock.
func (b *folderBuilds) cleanUp(ctx context.Context, repository build.Repository) error {
	runs, err := b.runsOf(ctx, repository.ID)
	if err != nil {
		return err
	}
	for _, run := range runs[min(keptBuilds, len(runs)):] {
		if err := b.store.DeleteRun(ctx, run.ID, b.artifacts()); err != nil {
			return err
		}
	}
	// Builds of other repositories count as well, also those that run now.
	used, err := b.packageUses(ctx, "")
	if err != nil {
		return err
	}
	packages, err := b.packagesOf(ctx, repository)
	if err != nil {
		return err
	}
	removed := false
	for _, pkg := range packages {
		for _, entry := range pkg.Entries {
			if slices.ContainsFunc(pkg.Labels, func(label packagestore.Label) bool { return label.Entry == entry.Name }) ||
				len(used[packageUse{pkg.Name, entry.Digest, entry.Commit}]) > 0 {
				continue
			}
			if err := b.packages.DeleteEntry(ctx, pkg.Name, entry.Name); err != nil {
				return err
			}
			removed = true
		}
	}
	if removed {
		if err := b.indexPackages(ctx); err != nil {
			return err
		}
	}
	_, err = maintenance{store: b.store, cfg: b.cfg, images: b.docker}.stageImages(ctx, time.Now())
	return err
}

func (b *folderBuilds) indexPackages(ctx context.Context) error {
	packages, err := b.packages.List(ctx)
	if err != nil {
		return err
	}
	return b.store.ReplacePackageIndex(ctx, packages)
}

type packageUse struct{ name, digest, commit string }

// packageUses returns the IDs of the repositories whose builds took or made each
// package, without those of one repository.
func (b *folderBuilds) packageUses(ctx context.Context, except string) (map[packageUse][]string, error) {
	runs, err := b.store.Runs(ctx, "")
	if err != nil {
		return nil, err
	}
	uses := map[packageUse][]string{}
	for _, run := range runs {
		if run.Repository == except {
			continue
		}
		records, err := b.store.RunPackages(ctx, run.ID)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			use := packageUse{record.Package, record.Digest, record.Commit}
			if !slices.Contains(uses[use], run.Repository) {
				uses[use] = append(uses[use], run.Repository)
			}
		}
	}
	return uses, nil
}

func listFolderBuilds(ctx context.Context, options buildOptions, workspace string, out io.Writer, lookup config.LookupEnv) error {
	folder, err := source.OpenFolder(ctx, options.folder)
	if err != nil {
		return err
	}
	builds, err := openFolderBuilds(workspace, false, lookup)
	if err != nil {
		return err
	}
	var runs []build.Run
	if builds != nil {
		defer builds.store.Close()
		if runs, err = builds.runsOf(ctx, folder.Repository.ID); err != nil {
			return err
		}
	}
	if len(runs) == 0 {
		fmt.Fprintf(out, "No builds of %s on this machine.\n", folder.Repository.FullName)
		return nil
	}
	fmt.Fprintf(out, "Builds of %s, the newest first:\n", folder.Repository.FullName)
	for _, run := range runs {
		took := "-"
		if !run.FinishedAt.IsZero() && run.FinishedAt.After(run.StartedAt) {
			took = tookText(run.FinishedAt.Sub(run.StartedAt))
		}
		base := run.Commit[:min(12, len(run.Commit))]
		if run.Trigger == build.TriggerLocalUncommitted {
			base += " + uncommitted changes"
		}
		fmt.Fprintf(out, "  %s  %-11s  %8s  %s", run.StartedAt.Local().Format("2006-01-02 15:04:05"), run.Status, took, base)
		if run.Version != "" {
			fmt.Fprintf(out, "  %s", run.Version)
		}
		fmt.Fprintf(out, "\n    %s\n", builds.logPath(run.ID))
	}
	return nil
}

// doomed is what a cleanup of one repository removes.
type doomed struct {
	repository build.Repository
	runs       []build.Run
	packages   []packagestore.Package
	images     []localdata.StageImage
}

func cleanFolderBuilds(ctx context.Context, options buildOptions, workspace string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	var only *build.Repository
	if !options.all {
		folder, err := source.OpenFolder(ctx, options.folder)
		if err != nil {
			return err
		}
		only = &folder.Repository
	}
	builds, err := openFolderBuilds(workspace, false, lookup)
	if err != nil {
		return err
	}
	if builds == nil {
		fmt.Fprintf(out, "Nothing to remove: there is no data in %s.\n", workspace)
		return nil
	}
	defer builds.store.Close()
	known, err := builds.store.Repositories(ctx)
	if err != nil {
		return err
	}
	repositories := known
	if only != nil {
		repositories = []build.Repository{*only}
	}
	for _, repository := range repositories {
		unlock, err := builds.lock(repository)
		if err != nil {
			return err
		}
		defer unlock()
	}
	return builds.clean(ctx, repositories, known, options, in, out)
}

// clean removes what the builds of some repositories left, after asking. The
// caller has their locks.
func (b *folderBuilds) clean(ctx context.Context, repositories, known []build.Repository, options buildOptions, in io.Reader, out io.Writer) error {
	now := time.Now()
	for _, repository := range repositories {
		if err := b.service(repository, nil).CloseKilled(ctx, repository.ID); err != nil {
			return err
		}
	}
	// An image may be recorded as used at this very moment.
	images, err := b.store.StageImagesUnusedSince(ctx, now.Add(time.Minute))
	if err != nil {
		return err
	}
	names := map[string]string{}
	for _, repository := range known {
		names[repository.ID] = repository.FullName
	}
	var plans []doomed
	for _, repository := range repositories {
		plan := doomed{repository: repository}
		if plan.runs, err = b.runsOf(ctx, repository.ID); err != nil {
			return err
		}
		if plan.packages, err = b.packagesOf(ctx, repository); err != nil {
			return err
		}
		location, err := folderImages{repository}.ImageLocation(ctx, "")
		if err != nil {
			return err
		}
		prefix := location.Prefix + "/" + location.RepositoryPath + "/"
		for _, image := range images {
			if strings.HasPrefix(image.Reference, prefix) {
				plan.images = append(plan.images, image)
			}
		}
		if len(plan.runs)+len(plan.packages)+len(plan.images) == 0 {
			continue
		}
		uses, err := b.packageUses(ctx, repository.ID)
		if err != nil {
			return err
		}
		if len(plans) == 0 {
			fmt.Fprintf(out, "This removes from %s:\n", b.cfg.Workspace)
		}
		fmt.Fprintf(out, "  %s\n    %s, with logs and outputs\n", repository.FullName, counted(len(plan.runs), "build"))
		for _, pkg := range plan.packages {
			var users []string
			for _, entry := range pkg.Entries {
				for _, id := range uses[packageUse{pkg.Name, entry.Digest, entry.Commit}] {
					if name := names[id]; !slices.Contains(users, name) {
						users = append(users, name)
					}
				}
			}
			fmt.Fprintf(out, "    package %s", pkg.Name)
			if len(users) > 0 {
				fmt.Fprintf(out, ", which %s used", strings.Join(users, " and "))
			}
			fmt.Fprintln(out)
		}
		if len(plan.images) > 0 {
			fmt.Fprintf(out, "    %s in Docker\n", counted(len(plan.images), "stage image"))
		}
		plans = append(plans, plan)
	}
	vaults, err := b.vaults(repositories, options.all)
	if err != nil {
		return err
	}
	if len(vaults) > 0 && options.credentials {
		fmt.Fprintln(out, "  The saved credentials of:")
		for _, vault := range vaults {
			fmt.Fprintf(out, "    %s\n", b.vaultOwner(vault, names))
		}
	}
	if len(plans) == 0 && (len(vaults) == 0 || !options.credentials) {
		fmt.Fprintln(out, "No builds to remove.")
		keptCredentials(out, vaults, options)
		return nil
	}
	if !options.yes {
		fmt.Fprint(out, "Continue? [y/N] ")
		answer, err := bufio.NewReader(in).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return fmt.Errorf("read the answer: %w", err)
		}
		if answer == "" {
			fmt.Fprintln(out)
			return fmt.Errorf("nothing was removed, because nobody answered; add --yes to remove without asking")
		}
		if answer = strings.ToLower(strings.TrimSpace(answer)); answer != "y" && answer != "yes" {
			fmt.Fprintln(out, "Nothing was removed.")
			return nil
		}
	}
	for _, plan := range plans {
		if err := b.remove(ctx, plan, now.Add(time.Minute), out); err != nil {
			return fmt.Errorf("remove the builds of %s: %w", plan.repository.FullName, err)
		}
	}
	if err := b.indexPackages(ctx); err != nil {
		return err
	}
	// The rest of the repositories stay known, also one that was first built while
	// this waited for an answer.
	known, err = b.store.Repositories(ctx)
	if err != nil {
		return err
	}
	var others []string
	for _, repository := range known {
		if !slices.ContainsFunc(repositories, func(gone build.Repository) bool { return gone.ID == repository.ID }) {
			others = append(others, repository.URL)
		}
	}
	if err := b.store.PruneRepositories(ctx, others); err != nil {
		return err
	}
	if options.credentials {
		for _, vault := range vaults {
			if err := os.Remove(vault); err != nil {
				return fmt.Errorf("remove saved credentials: %w", err)
			}
		}
	}
	fmt.Fprintln(out, "Removed.")
	keptCredentials(out, vaults, options)
	return nil
}

func keptCredentials(out io.Writer, vaults []string, options buildOptions) {
	if len(vaults) > 0 && !options.credentials {
		fmt.Fprintln(out, "Saved credentials kept; add --credentials to remove them too.")
	}
}

// vaultOwner names the repository that a file of saved credentials is for. One
// that was never built is known only by its ID.
func (b *folderBuilds) vaultOwner(vault string, names map[string]string) string {
	for id, name := range names {
		if b.vault(id).Files()[0] == vault {
			return name
		}
	}
	return filepath.Base(vault)
}

// vaults returns the files that hold saved credentials, of some repositories or
// of all, which includes those that were never built.
func (b *folderBuilds) vaults(repositories []build.Repository, all bool) ([]string, error) {
	var candidates []string
	for _, repository := range repositories {
		candidates = append(candidates, b.vault(repository.ID).Files()[0])
	}
	if all {
		entries, err := os.ReadDir(b.cfg.Workspace)
		if err != nil {
			return nil, fmt.Errorf("find saved credentials: %w", err)
		}
		candidates = nil
		for _, entry := range entries {
			if strings.HasPrefix(entry.Name(), "credentials-") && strings.HasSuffix(entry.Name(), ".json") {
				candidates = append(candidates, filepath.Join(b.cfg.Workspace, entry.Name()))
			}
		}
	}
	var found []string
	for _, file := range candidates {
		if _, err := os.Stat(file); err == nil {
			found = append(found, file)
		} else if !errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("find saved credentials: %w", err)
		}
	}
	return found, nil
}

func (b *folderBuilds) remove(ctx context.Context, plan doomed, cutoff time.Time, out io.Writer) error {
	for _, run := range plan.runs {
		if err := b.store.DeleteRun(ctx, run.ID, b.artifacts()); err != nil {
			return err
		}
	}
	for _, pkg := range plan.packages {
		if err := b.packages.Delete(ctx, pkg.Name); err != nil {
			return err
		}
	}
	_, waiting, unavailable, err := removeStageImages(ctx, b.store, b.docker, plan.images, cutoff)
	if waiting > 0 {
		fmt.Fprintf(out, "%s of %s stayed, because Docker is not running; run '%s build clean' again when it is: %v\n",
			counted(waiting, "stage image"), plan.repository.FullName, product.Name, unavailable)
	}
	return err
}
