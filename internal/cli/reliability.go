package cli

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"strings"
	"time"

	"app/internal/build"
	"app/internal/config"
	"app/internal/localdata"
	"app/internal/product"
)

// reliabilitySource is what the control repo says about the reliability
// summary.
type reliabilitySource interface {
	ReliabilitySettings() (config.ReliabilityConfig, error)
}

// reliabilitySettings returns a function giving the effective reliability
// settings, read again on each call so that a control-repo change applies
// without a restart. A control repo that cannot be read is reported and the
// deployment's settings are used alone.
func reliabilitySettings(cfg config.Config, control reliabilitySource, notes *noteLog) func() config.ReliabilitySettings {
	return func() config.ReliabilitySettings {
		var requested config.ReliabilityConfig
		if control != nil {
			var err error
			if requested, err = control.ReliabilitySettings(); err != nil {
				notes.report("reliability.read", "reliability: the control repo's settings could not be read, so this deployment's apply alone: "+err.Error())
				requested = config.ReliabilityConfig{}
			} else {
				notes.report("reliability.read", "")
			}
		}
		settings := cfg.EffectiveReliability(requested)
		notes.report("reliability.enabled", settings.Enabled.Note)
		notes.report("reliability.retention_days", settings.RetentionDays.Note)
		return settings
	}
}

// summaryRecorder adds runs to the reliability summary while it is enabled,
// reporting what it could not record without failing the build.
type summaryRecorder struct {
	store    *localdata.Store
	settings func() config.ReliabilitySettings
	out      io.Writer
	prefix   string
}

func newSummaryRecorder(store *localdata.Store, cfg config.Config, control reliabilitySource, out io.Writer, prefix string) build.SummaryRecorder {
	if store == nil {
		return nil
	}
	return summaryRecorder{store: store, out: out, prefix: prefix,
		settings: reliabilitySettings(cfg, control, &noteLog{out: out, prefix: prefix})}
}

func (r summaryRecorder) Enabled() bool { return r.settings().Enabled.Value }

func (r summaryRecorder) RecordRunSummary(ctx context.Context, summary build.RunSummary) {
	if err := r.store.RecordRunSummary(ctx, summary); err != nil {
		r.NotRecorded(summary.RunID, err)
	}
}

func (r summaryRecorder) NotRecorded(runID string, err error) {
	fmt.Fprintf(r.out, "%s Warning: run %s was not added to the reliability summary: %v\n", r.prefix, runID, err)
}

func printReliabilityUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> reliability clear [--before YYYY-MM-DD] [--repository URL] [--yes]

Delete days of the reliability summary: the daily counts of what ran and what
failed, per repository, stage and step. With no options every day of every
repository is deleted, after confirmation. Build history is not touched.

Days past reliability.retention_days (default 180) are deleted by the
maintenance component; see '`+product.Name+` maintenance help'.`)
}

func runReliability(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		printReliabilityUsage(out)
		if len(args) == 0 {
			return fmt.Errorf("usage: " + product.Name + " -w <workspace> reliability clear [--before YYYY-MM-DD] [--repository URL] [--yes]")
		}
		return nil
	}
	if args[0] != "clear" {
		return fmt.Errorf("unknown reliability command %q; run '"+product.Name+" reliability help'", args[0])
	}
	var before, repository string
	yes := false
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		name, value, hasValue := strings.Cut(rest[i], "=")
		switch name {
		case "--yes":
			yes = true
			continue
		case "--before", "--repository":
		default:
			return fmt.Errorf("unknown option %q; run '"+product.Name+" reliability help'", rest[i])
		}
		if !hasValue {
			if i+1 >= len(rest) {
				return fmt.Errorf("%s needs a value", name)
			}
			i++
			value = rest[i]
		}
		if name == "--before" {
			if _, err := time.Parse(time.DateOnly, value); err != nil {
				return fmt.Errorf("--before %q must be a date such as 2026-06-30", value)
			}
			before = value
		} else {
			repository = value
		}
	}
	if !yes {
		what := "every day"
		if before != "" {
			what = "every day before " + before
		}
		if repository != "" {
			what += " of " + repository
		}
		fmt.Fprintf(out, "Delete %s from the reliability summary? [y/N] ", what)
		answer, _ := bufio.NewReader(in).ReadString('\n')
		if a := strings.ToLower(strings.TrimSpace(answer)); a != "y" && a != "yes" {
			fmt.Fprintln(out, "Nothing was deleted.")
			return nil
		}
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	store, _, err := openWorkspace(workspacePath, lookup)
	if err != nil {
		return err
	}
	defer store.Close()
	removed, err := store.ClearReliability(context.Background(), before, repository)
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Deleted %d rows from the reliability summary.\n", removed)
	return nil
}
