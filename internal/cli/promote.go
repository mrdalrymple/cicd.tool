package cli

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/signal"
	"sort"

	"app/internal/build"
	"app/internal/config"
	"app/internal/product"
	"app/internal/signing"
)

func printPromoteUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> promote <run-id> <promotion>

Release a finished build with a promotion that the control repo defines under
signing.promotions. The build's stored outputs are used again: only stages that
sign, take a dependency whose released package differs, or depend on such a
stage run again. The packages are published under the promotion's signing
profile, and their version is locked to this commit.

Find the run ID with '`+product.Name+` -w <workspace> runs' or on the build's page.`)
}

func runPromote(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		printPromoteUsage(out)
		return nil
	}
	if len(args) != 2 {
		return fmt.Errorf("usage: " + product.Name + " -w <workspace> promote <run-id> <promotion>")
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	control, err := buildSettings(cfg.ControlRepoPath())
	if err != nil {
		return err
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	service := newBuildService(cfg, workspace, store, control, lookup, out, "[promote]")
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	request, err := service.CheckPromotion(ctx, args[0], args[1])
	if err != nil {
		return err
	}
	request.Trigger = "manual"
	run, err := runInline(ctx, service, store, request)
	if run.ID != "" {
		printPromotion(out, workspacePath, run)
	}
	return err
}

// printPromotion says how a promotion ended, and how to try a failed one again.
func printPromotion(out io.Writer, workspace string, run build.Run) {
	fmt.Fprintf(out, "Run %s: %s (promoted run %s with %s)\n", run.ID, run.Status, run.PromotedRun, run.Promotion)
	switch {
	case run.Failure != nil:
		label := "Failure"
		if run.Failure.Kind == build.FailureInterrupted {
			label = "Stopped"
		}
		fmt.Fprintf(out, "%s: %s\n", label, run.Failure.Summary())
		fmt.Fprintln(out, "The version was not released. Once the cause is fixed, promote the build again:")
		fmt.Fprintf(out, "  %s -w %q promote %s %s\n", product.Name, workspace, run.PromotedRun, run.Promotion)
	case run.Status == "succeeded" && run.ReusedRun != "":
		fmt.Fprintf(out, "Nothing was run: run %s already promoted this build the same way.\n", run.ReusedRun)
	}
}

// pagePromotions is what the web pages need to promote builds.
type pagePromotions struct {
	*build.Service
	control interface {
		Promotions() (map[string]signing.Promotion, error)
	}
}

// PromotionNames returns the promotions the control repo defines, in order.
func (p pagePromotions) PromotionNames() ([]string, error) {
	defined, err := p.control.Promotions()
	names := make([]string, 0, len(defined))
	for name := range defined {
		names = append(names, name)
	}
	sort.Strings(names)
	return names, err
}
