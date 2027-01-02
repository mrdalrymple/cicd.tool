package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"time"

	"app/internal/config"
	"app/internal/localdata"
	"app/internal/product"
)

// maintenance cleans up data past its retention. It runs as the maintenance
// serve component, which every all-components serve includes, or once with
// `maintenance run` (from cron or a Kubernetes CronJob, say). It is the only
// place data is cleaned up automatically.
type maintenance struct {
	store *localdata.Store
	// artifactRoot holds each run's stored stage outputs.
	artifactRoot string
	cfg          config.Config
	out          io.Writer
	now          func() time.Time
	// reliability returns the effective reliability settings; nil uses the
	// deployment's alone.
	reliability func() config.ReliabilitySettings
	images      stageImageEngine
}

// stageImageEngine is the local Docker engines, as cleanup sees them.
type stageImageEngine interface {
	// EngineRunning says why no engine for the platform answers, or nil. It
	// must not start one.
	EngineRunning(ctx context.Context, platform string) error
	RemoveImage(ctx context.Context, platform, reference string) (removed bool, err error)
}

// cleanupTask cleans up one kind of data and describes what it did.
type cleanupTask struct {
	kind string
	run  func(context.Context, time.Time) (string, error)
}

func (m maintenance) tasks() []cleanupTask {
	return []cleanupTask{
		{config.CleanupBuildHistory, m.buildHistory},
		{config.CleanupCredentialAudit, m.credentialAudit},
		{config.CleanupReliability, m.reliabilitySummary},
		{config.CleanupOperational, m.operational},
		{config.CleanupActivity, m.activity},
		{config.CleanupStageImages, m.stageImages},
	}
}

// runOnce cleans up every kind of data not cleaned up outside this
// application. A kind that fails is reported and the rest still run.
func (m maintenance) runOnce(ctx context.Context) error {
	now := m.now()
	var failures []error
	for _, task := range m.tasks() {
		if m.cfg.Maintenance.IsExternal(task.kind) {
			fmt.Fprintf(m.out, "[maintenance] %s: not cleaned up here; maintenance.external says it is cleaned up outside %s.\n",
				task.kind, product.DisplayName)
			continue
		}
		done, err := task.run(ctx, now)
		if err != nil {
			fmt.Fprintf(m.out, "[maintenance] %s: cleanup failed: %v\n", task.kind, err)
			failures = append(failures, fmt.Errorf("%s: %w", task.kind, err))
			continue
		}
		fmt.Fprintf(m.out, "[maintenance] %s: %s\n", task.kind, done)
	}
	return errors.Join(failures...)
}

func (m maintenance) buildHistory(ctx context.Context, now time.Time) (string, error) {
	days := m.cfg.ArtifactRetention
	if days <= 0 {
		return "kept forever (artifact_retention_days is not set).", nil
	}
	removed, err := m.store.PruneBefore(ctx, now.UTC().AddDate(0, 0, -days), m.artifactRoot)
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d completed runs older than %d days.", removed, days), nil
}

func (m maintenance) credentialAudit(ctx context.Context, now time.Time) (string, error) {
	r := m.cfg.CredentialAudit.Retention()
	pruned, err := m.store.PruneCredentialAudit(ctx, now, localdata.AuditRetention{
		ChangeDays: r.ChangeDays, ResolveDays: r.ResolveDays, MaxResolveRows: r.MaxResolveRows,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d change events and %d old rollups; rolled up %d resolves.",
		pruned.Changes, pruned.UsageRollups, pruned.Resolves), nil
}

// reliabilitySummary deletes days past the summary's retention. Switching the
// summary off stops counting but keeps its data, which still ages out here.
func (m maintenance) reliabilitySummary(ctx context.Context, now time.Time) (string, error) {
	settings := m.cfg.EffectiveReliability(config.ReliabilityConfig{})
	if m.reliability != nil {
		settings = m.reliability()
	}
	days := settings.RetentionDays
	if days.Value == 0 {
		return fmt.Sprintf("kept forever (retention_days is never, from %s).", days.Source), nil
	}
	cutoff := now.UTC().AddDate(0, 0, -days.Value).Format(time.DateOnly)
	removed, err := m.store.ClearReliability(ctx, cutoff, "")
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d rows of days before %s (kept %d days, from %s).", removed, cutoff, days.Value, days.Source), nil
}

func (m maintenance) operational(ctx context.Context, now time.Time) (string, error) {
	r := m.cfg.Operational.Retention()
	pruned, err := m.store.PruneOperational(ctx, now, localdata.OperationalRetention{
		EventsDays: r.EventsDays, WorkerDays: r.WorkerDays, QueueDays: r.QueueDays,
	})
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d control-repo events, %d stale workers, %d finished queue jobs and %d webhook delivery IDs.",
		pruned.Events, pruned.Workers, pruned.QueueJobs, pruned.Deliveries), nil
}

func (m maintenance) activity(ctx context.Context, now time.Time) (string, error) {
	kept := m.cfg.ActivityKept()
	if kept == 0 {
		return "kept forever (activity_retention is never).", nil
	}
	removed, err := m.store.PruneActivity(ctx, now.Add(-kept))
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("removed %d events older than %d hours.", removed, int(kept.Hours())), nil
}

// activityCleanupInterval is how often old activity is removed. It is kept for
// hours by default, so once a day would be too rare.
const activityCleanupInterval = time.Hour

// cleanUpActivity removes old activity between the regular cleanups. Only a
// failure is reported.
func (m maintenance) cleanUpActivity(ctx context.Context) {
	if m.cfg.Maintenance.IsExternal(config.CleanupActivity) {
		return
	}
	if _, err := m.activity(ctx, m.now()); err != nil && ctx.Err() == nil {
		fmt.Fprintf(m.out, "[maintenance] %s: cleanup failed: %v\n", config.CleanupActivity, err)
	}
}

// stageImages removes the images no build has used for a while. It only touches
// references this workspace's builds recorded, because on a PC the engine also
// holds the user's own images; labels would not do, since an image built FROM a
// stage image inherits them. Images of an engine that is not running wait.
func (m maintenance) stageImages(ctx context.Context, now time.Time) (string, error) {
	days := m.cfg.Docker.UnusedImageRetention()
	if days == 0 {
		return "kept forever (docker.unused_image_days is never).", nil
	}
	cutoff := now.AddDate(0, 0, -days)
	unused, err := m.store.StageImagesUnusedSince(ctx, cutoff)
	if err != nil {
		return "", err
	}
	removed, waiting, unavailable, err := removeStageImages(ctx, m.store, m.images, unused, cutoff)
	done := fmt.Sprintf("removed %d stage images unused for more than %d days.", removed, days)
	if waiting > 0 {
		done += fmt.Sprintf(" Left %d for later, because their Docker engine is not available here: %v", waiting, unavailable)
	}
	if err != nil {
		return "", fmt.Errorf("%s %w", done, err)
	}
	return done, nil
}

// removeStageImages removes those of the images that no build has used since
// cutoff. It leaves the images of an engine that is not running, and says how
// many those are and why.
func removeStageImages(ctx context.Context, store *localdata.Store, docker stageImageEngine, images []localdata.StageImage, cutoff time.Time) (removed, waiting int, unavailable, err error) {
	engines := map[string]error{}
	var failures []error
	for _, image := range images {
		engineErr, checked := engines[image.Platform]
		if !checked {
			engineErr = docker.EngineRunning(ctx, image.Platform)
			engines[image.Platform] = engineErr
		}
		if engineErr != nil {
			waiting++
			unavailable = engineErr
			continue
		}
		forgotten, err := store.ForgetStageImage(ctx, image.Reference, cutoff)
		if err != nil {
			failures = append(failures, err)
			continue
		}
		if !forgotten {
			continue // a build has just used it
		}
		done, err := docker.RemoveImage(ctx, image.Platform, image.Reference)
		if err != nil {
			// Put the record back, so the next cleanup tries again.
			failures = append(failures, err, store.RecordImageUse(ctx, image.Reference, image.Platform, image.LastUsed))
			continue
		}
		if done {
			removed++
		}
	}
	return removed, waiting, unavailable, errors.Join(failures...)
}

// runMaintenanceService cleans up at once and then at each interval, until
// the context ends. A failed cleanup is reported and tried again next time.
func runMaintenanceService(ctx context.Context, m maintenance) error {
	every := m.cfg.Maintenance.Every()
	fmt.Fprintf(m.out, "[maintenance] Cleaning up data past its retention now and every %s.\n", every)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	activity := time.NewTicker(activityCleanupInterval)
	defer activity.Stop()
	_ = m.runOnce(ctx) // each failure is already reported, and retried next time
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-activity.C:
			m.cleanUpActivity(ctx)
		case <-ticker.C:
			_ = m.runOnce(ctx)
		}
	}
}

func printMaintenanceUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> maintenance run

Clean up data past its retention once, then exit: build history
(artifact_retention_days), the credential audit (credential_audit), the
reliability summary (reliability.retention_days), operational records
(operational), the Activity page's events (activity_retention) and stage images in the local Docker engine that no build has
used for a while (docker.unused_image_days). Kinds listed in maintenance.external in config.yaml are skipped, for organizations
that clean them up themselves. The exit status is non-zero if any kind failed.

`+"`"+product.Name+` serve`+"`"+` does the same every maintenance.interval (default 24h) in its
maintenance component; running both is harmless but redundant.`)
}

func runMaintenance(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printMaintenanceUsage(out)
		if len(args) == 0 {
			return fmt.Errorf("usage: " + product.Name + " -w <workspace> maintenance run")
		}
		return nil
	}
	if args[0] != "run" || len(args) > 1 {
		return fmt.Errorf("usage: " + product.Name + " -w <workspace> maintenance run")
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	store, workspace, err := openWorkspace(workspacePath, lookup)
	if err != nil {
		return err
	}
	defer store.Close()
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	var control reliabilitySource
	if cfg.ControlRepoConfigured() {
		opened, err := openControlRepo(cfg)
		if err != nil {
			return err
		}
		control = opened
	}
	return maintenance{store: store, cfg: cfg, out: out, now: time.Now, images: newDockerCLI(cfg),
		artifactRoot: filepath.Join(workspace, "artifacts"),
		reliability:  reliabilitySettings(cfg, control, &noteLog{out: out, prefix: "[maintenance]"}),
	}.runOnce(context.Background())
}
