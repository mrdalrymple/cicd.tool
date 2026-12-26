package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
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
	cfg   config.Config
	out   io.Writer
	now   func() time.Time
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
	removed, err := m.store.PruneBefore(ctx, now.UTC().AddDate(0, 0, -days))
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

// runMaintenanceService cleans up at once and then at each interval, until
// the context ends. A failed cleanup is reported and tried again next time.
func runMaintenanceService(ctx context.Context, m maintenance) error {
	every := m.cfg.Maintenance.Every()
	fmt.Fprintf(m.out, "[maintenance] Cleaning up data past its retention now and every %s.\n", every)
	ticker := time.NewTicker(every)
	defer ticker.Stop()
	for {
		_ = m.runOnce(ctx) // each failure is already reported, and retried next time
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func printMaintenanceUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> maintenance run

Clean up data past its retention once, then exit: build history
(artifact_retention_days) and the credential audit (credential_audit). Kinds
listed in maintenance.external in config.yaml are skipped, for organizations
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
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	return maintenance{store: store, cfg: cfg, out: out, now: time.Now}.runOnce(context.Background())
}
