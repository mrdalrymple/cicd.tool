package cli

import (
	"bufio"
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"app/internal/activity"
	"app/internal/artifact"
	"app/internal/build"
	"app/internal/buildworker"
	"app/internal/config"
	"app/internal/controlrepo"
	"app/internal/execution"
	"app/internal/localdata"
	"app/internal/packagestore"
	"app/internal/pipeline"
	"app/internal/product"
	"app/internal/source"
)

func Run(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	args, workspace, err := extractWorkspace(args)
	if err != nil {
		return err
	}
	args, lookup, err = extractLocal(args, lookup)
	if err != nil {
		return err
	}
	if len(args) == 1 && (args[0] == "version" || args[0] == "--version") {
		fmt.Fprintln(out, product.Name+" "+product.BuildDescription())
		return nil
	}
	if len(args) == 0 || isHelpArg(args[0]) {
		printUsage(out)
		return nil
	}
	if strings.HasPrefix(args[0], "-") {
		return fmt.Errorf("option %s comes before a command; name the command first, such as '"+product.Name+" serve', and see '"+product.Name+" help'", args[0])
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], out)
	case "build":
		return runBuild(args[1:], workspace, in, out, lookup)
	case "run":
		return runCommit(args[1:], workspace, in, out, lookup)
	case "promote":
		return runPromote(args[1:], workspace, out, lookup)
	case "package":
		return runPackage(args[1:], workspace, out, lookup)
	case "secret":
		return runSecret(args[1:], workspace, in, out, lookup)
	case "runs":
		return runRuns(args[1:], workspace, in, out, lookup)
	case "maintenance":
		return runMaintenance(args[1:], workspace, out, lookup)
	case "reliability":
		return runReliability(args[1:], workspace, in, out, lookup)
	case "setup":
		return runSetup(args[1:], workspace, in, out, lookup)
	case "status":
		return runStatus(args[1:], workspace, out, lookup)
	case "serve":
		return runServe(args[1:], workspace, in, out, lookup)
	case "webhook", "ui", "poll", "worker":
		return fmt.Errorf("use '"+product.Name+" serve %s' to start this server", args[0])
	default:
		return fmt.Errorf("unknown command %q; run '"+product.Name+" help'", args[0])
	}
}

func runValidate(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: "+product.Name+" validate <pipeline.yaml>")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("usage: " + product.Name + " validate <pipeline.yaml>")
	}
	order, err := pipeline.LoadFile(flags.Arg(0))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Valid pipeline. One possible dependency order: %s\n", strings.Join(order, " -> "))
	return nil
}

// runOptions is what the run command was asked to do.
type runOptions struct {
	repositoryURL, ref          string
	rebuild                     bool
	rebuildReason               string
	controlRepo, controlRepoURL string
}

func parseRunOptions(args []string) (runOptions, error) {
	var options runOptions
	var positional []string
	for index := 0; index < len(args); index++ {
		name, value, hasValue := strings.Cut(args[index], "=")
		var target *string
		switch name {
		case "--rebuild":
			target, options.rebuild = &options.rebuildReason, true
		case "--control-repo":
			target = &options.controlRepo
		case "--control-repo-url":
			target = &options.controlRepoURL
		default:
			if strings.HasPrefix(name, "-") {
				return options, fmt.Errorf("unknown option %q; run '"+product.Name+" run --help'", name)
			}
			positional = append(positional, args[index])
			continue
		}
		if !hasValue {
			if index++; index == len(args) {
				return options, fmt.Errorf("option %s requires a value", name)
			}
			value = args[index]
		}
		*target = value
	}
	if len(positional) != 2 {
		return options, fmt.Errorf("usage: " + product.Name + " -w <workspace> run <repository-url> <ref> [flags]")
	}
	options.repositoryURL, options.ref = positional[0], positional[1]
	return options, nil
}

func runCommit(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		printRunUsage(out)
		return nil
	}
	options, err := parseRunOptions(args)
	if err != nil {
		return err
	}
	rebuildReason := options.rebuildReason
	if options.rebuild {
		reason, err := build.CheckRebuildReason(rebuildReason)
		if err != nil {
			return err
		}
		rebuildReason = reason
	}
	repositoryURL, commit := options.repositoryURL, options.ref
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	workspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	cfg, err := loadWithControlRepo(workspace, options.controlRepo, options.controlRepoURL, lookup)
	if err != nil {
		return err
	}
	if !cfg.ControlRepoConfigured() {
		return fmt.Errorf("the control repo is not configured; name its folder with --control-repo or " + product.EnvControlRepo +
			", or its Git URL with --control-repo-url or " + product.EnvControlRepoURL)
	}
	if saved, err := rememberLocal(workspace, lookup); err != nil {
		return err
	} else if saved {
		cfg.SavedLocal = true
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	control, err := prepareControlRepo(ctx, &cfg, in, out)
	if err != nil {
		return err
	}
	if err := control.Sync(ctx); err != nil {
		return err
	}
	store, _, err := openStore(workspace)
	if err != nil {
		return err
	}
	defer store.Close()
	if err := (&registrar{control: control, store: store, out: out}).Register(ctx); err != nil {
		return err
	}
	printWorkspace(out, cfg)
	printLocalMode(out, localMode(cfg))
	service := newBuildService(cfg, workspace, store, control, lookup, out, "[run]", nil)
	if _, err := service.RegisteredURL(ctx, repositoryURL); errors.Is(err, sql.ErrNoRows) {
		return notRegisteredError(cfg, repositoryURL)
	} else if err != nil {
		return err
	}
	if !isFullCommitSHA(commit) {
		resolved, err := newGit(workspace, cfg.Local, control, lookup, store, out, nil).ResolveRef(ctx, repositoryURL, commit)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Resolved %s to %s\n", commit, resolved)
		commit = resolved
	}
	run, err := runInline(ctx, service, store, build.TriggerRequest{
		RepositoryURL: repositoryURL, Commit: commit, Trigger: "manual", RebuildReason: rebuildReason,
	})
	if run.ID != "" {
		fmt.Fprintf(out, "Run %s: %s (%s)\n", run.ID, run.Status, run.Commit)
		if run.ReusedRun != "" && run.Status == "succeeded" {
			fmt.Fprintf(out, "Reused the outputs of run %s, which built the same inputs.\n", run.ReusedRun)
		}
		if run.Failure != nil {
			printFailureAdvice(out, workspacePath, repositoryURL, run)
		}
	}
	if err != nil {
		return err
	}
	return nil
}

// newBuildService returns the service that builds and promotes in this process.
// prefix starts the lines it writes about what it does by itself.
func newBuildService(cfg config.Config, workspace string, store *localdata.Store, control controlSettings, lookup config.LookupEnv, out io.Writer, prefix string, log *activity.Log) *build.Service {
	return &build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       newGit(workspace, cfg.Local, control, lookup, store, out, log),
		Docker: newExecutionBackend(cfg, func() {
			fmt.Fprintln(out, prefix+" Docker daemon is unavailable; attempting to start it.")
		}, store.BuildWaiting, func(message string) { fmt.Fprintln(out, prefix+" "+message) }),
		Images:    control,
		Policies:  control,
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
		Packages:  packagestore.Local{Root: cfg.PackageStoreDir()},
		// Credentials are resolved from the control repo only for stages that ask.
		Credentials:       liveCredentials(workspace, control, lookup, auditRecorder(store, out)),
		Signing:           control,
		SignerCredentials: liveCredentials(workspace, control, lookup, auditRecorder(store, out)),
		Registry:          registryLogins{liveCredentials(workspace, control, lookup, auditRecorder(store, out))},
		Summary:           newSummaryRecorder(store, cfg, control, out, prefix),
		ImageUses:         store,
		LiveLogs:          build.NewLiveLogs(store, func(err error) { fmt.Fprintf(out, "%s %v\n", prefix, err) }),
	}
}

// printFailureAdvice says what kind of failure a run had and how to run it
// again: a plain run for a failure a rerun may fix, a rebuild with a reason
// for a failure of the pipeline's own steps, which a plain run would only
// repeat.
func printFailureAdvice(out io.Writer, workspace, repositoryURL string, run build.Run) {
	if run.Failure.Kind == build.FailureInterrupted {
		fmt.Fprintf(out, "Stopped: %s\n", run.Failure.Summary())
	} else {
		fmt.Fprintf(out, "Failure: %s\n", run.Failure.Summary())
	}
	command := fmt.Sprintf("%s -w %q run %s %s", product.Name, workspace, repositoryURL, run.Commit)
	switch run.Failure.Kind {
	case build.FailureBuild:
		fmt.Fprintln(out, "The build's own steps failed. Running the same commit again will not rerun them: it records this failure again.")
		fmt.Fprintln(out, "Fix the code and push a new commit, or, if the failure did not come from the code (a flaky test,")
		fmt.Fprintln(out, "a failed download, a server the build depends on), build it again with a reason:")
		fmt.Fprintf(out, "  %s --rebuild \"<what went wrong>\"\n", command)
	case build.FailureInterrupted:
		fmt.Fprintln(out, "The build was stopped before it finished. Run it again to continue; stages that had finished are kept:")
		fmt.Fprintf(out, "  %s\n", command)
	default:
		fmt.Fprintln(out, "This failure did not come from the build's own steps, so running it again may pass:")
		fmt.Fprintf(out, "  %s\n", command)
	}
}

// inlineQueue is the part of the build queue an inline build uses.
type inlineQueue interface {
	StartInlineBuild(context.Context, build.TriggerRequest, string, time.Duration) (localdata.BuildJob, error)
	RenewBuildLease(context.Context, localdata.BuildJob, time.Duration) (bool, bool, error)
	CompleteBuildJob(context.Context, localdata.BuildJob, error) error
}

// runInline builds in this process, holding the commit's slot in the build
// queue while it does, so it never runs beside another build of the same
// commit, whether that one was queued or started by another run command.
func runInline(ctx context.Context, service *build.Service, queue inlineQueue, request build.TriggerRequest) (build.Run, error) {
	registered, err := service.RegisteredURL(ctx, request.RepositoryURL)
	if err != nil {
		return build.Run{}, err
	}
	request.RepositoryURL = registered
	hostname, _ := os.Hostname()
	holder := fmt.Sprintf("inline:%s:%d", hostname, os.Getpid())
	job, err := queue.StartInlineBuild(ctx, request, holder, buildworker.DefaultLeaseDuration)
	if errors.Is(err, localdata.ErrBuildActive) {
		return build.Run{}, fmt.Errorf("%w. Nothing was started: wait for it to finish (see "+product.Name+" runs or the Builds page), then run this again", err)
	}
	if err != nil {
		return build.Run{}, err
	}
	// The job's ID lets the server clean up if this command is killed. Nothing
	// comes back for the build, so request.Returns stays false.
	request.EventID = job.Request.EventID
	var run build.Run
	var buildErr error
	holdErr := buildworker.Hold(ctx, queue, job, buildworker.DefaultLeaseDuration, func(buildContext context.Context) {
		run, buildErr = service.TriggerRequest(buildContext, request)
	})
	buildErr = errors.Join(buildErr, holdErr)
	if errors.Is(holdErr, buildworker.ErrLeaseLost) {
		// The slot expired while the build ran; whoever recovered it has
		// already finished the job.
		return run, buildErr
	}
	completeContext, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return run, errors.Join(buildErr, queue.CompleteBuildJob(completeContext, job, buildErr))
}

func runRuns(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) > 0 {
		if isHelpArg(args[0]) {
			printRunsUsage(out)
			return nil
		}
		switch args[0] {
		case "delete":
			if len(args) == 2 && isHelpArg(args[1]) {
				fmt.Fprintln(out, "Usage:\n  "+product.Name+" -w <workspace> runs delete <run-id>")
				fmt.Fprintln(out, "\nDelete one completed run and its stored stage outputs. Published packages are kept.")
				return nil
			}
			return runDeleteRun(args[1:], workspaceArg, out, lookup)
		case "clear":
			return runClearRuns(args[1:], workspaceArg, in, out, lookup)
		}
	}
	var id string
	switch len(args) {
	case 0:
	case 1:
		id = args[0]
	default:
		return fmt.Errorf("usage: " + product.Name + " -w <workspace> runs [run-id]")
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
	runs, err := store.Runs(context.Background(), id)
	if err != nil {
		return err
	}
	if len(runs) == 0 {
		fmt.Fprintln(out, "No runs found.")
		return nil
	}
	for _, run := range runs {
		fmt.Fprintf(out, "%s\t%s\t%s\t%s\t%s\n", run.ID, run.Repository, run.Commit, run.Status, run.Trigger)
		if run.Version != "" {
			fmt.Fprintf(out, "  version: %s\n", run.Version)
		}
		if run.Promotion != "" {
			by := ""
			if run.Tag != "" {
				by = ", started by tag " + run.Tag
			}
			fmt.Fprintf(out, "  promotion: %s of run %s%s\n", run.Promotion, run.PromotedRun, by)
		}
		if run.ReusedRun != "" && run.Promotion != "" {
			fmt.Fprintf(out, "  reused: run %s had promoted that build the same way; nothing was run\n", run.ReusedRun)
		} else if run.ReusedRun != "" && run.Status == "failed" {
			fmt.Fprintf(out, "  repeated: run %s failed with the same inputs; nothing was run\n", run.ReusedRun)
		} else if run.ReusedRun != "" {
			fmt.Fprintf(out, "  reused: run %s (same inputs; nothing was built)\n", run.ReusedRun)
		}
		if run.RebuildReason != "" {
			fmt.Fprintf(out, "  rebuild: %s\n", run.RebuildReason)
		}
		if run.Failure != nil && run.Failure.Kind == build.FailureInterrupted {
			fmt.Fprintf(out, "  %s\n", run.Failure.Summary())
		} else if run.Failure != nil {
			fmt.Fprintf(out, "  failure: %s\n", run.Failure.Summary())
		}
		if run.PassedOnRetry != "" {
			fmt.Fprintf(out, "  passed on retry: run %s built the same inputs successfully\n", run.PassedOnRetry)
		}
		stages, err := store.Stages(context.Background(), run.ID)
		if err != nil {
			return err
		}
		for _, stage := range stages {
			fmt.Fprintf(out, "  %s\t%s\t%s\n", stage.Name, stage.Status, stage.OutputHash)
			if stage.KeptFrom != "" {
				fmt.Fprintf(out, "    kept: ran in run %s\n", stage.KeptFrom)
			}
			if stage.Error != "" {
				fmt.Fprintf(out, "    error: %s\n", stage.Error)
			}
		}
		records, err := store.RunPackages(context.Background(), run.ID)
		if err != nil {
			return err
		}
		for _, record := range records {
			if record.Role == build.PackageDeclared {
				continue
			}
			fmt.Fprintf(out, "  %s\t%s\t%s\t%s\n", record.Role, record.Package, record.Selector, record.Digest)
		}
		for _, record := range build.UnpublishedPackages(records) {
			fmt.Fprintf(out, "  not published\t%s\n", record.Package)
		}
		if run.Error != "" {
			fmt.Fprintf(out, "  error: %s\n", run.Error)
		}
	}
	return nil
}

func runDeleteRun(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) != 1 {
		return fmt.Errorf("usage: " + product.Name + " -w <workspace> runs delete <run-id>")
	}
	id := args[0]
	if !isRunID(id) {
		return fmt.Errorf("run ID must be a 32-character hexadecimal ID")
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
	if err := store.DeleteRun(context.Background(), id, filepath.Join(workspace, "artifacts")); err != nil {
		return err
	}
	fmt.Fprintf(out, "Deleted run %s and its stored artifacts. Published packages are kept.\n", id)
	return nil
}

func runClearRuns(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet("runs clear", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: "+product.Name+" -w <workspace> runs clear [--yes]")
		flags.VisitAll(func(option *flag.Flag) {
			fmt.Fprintf(out, "  --%s: %s\n", option.Name, option.Usage)
		})
	}
	var yes bool
	flags.BoolVar(&yes, "yes", false, "skip confirmation")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("usage: " + product.Name + " -w <workspace> runs clear [--yes]")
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
	runs, err := store.Runs(context.Background(), "")
	if err != nil {
		return err
	}
	completed := 0
	for _, run := range runs {
		if !run.FinishedAt.IsZero() {
			completed++
		}
	}
	if completed == 0 {
		fmt.Fprintln(out, "No completed builds to clear.")
		return nil
	}
	if !yes {
		fmt.Fprintf(out, "Delete %d completed build(s), including stages and stored artifacts? [y/N] ", completed)
		reader := bufio.NewReader(in)
		answer, readErr := reader.ReadString('\n')
		if readErr != nil && !errors.Is(readErr, io.EOF) {
			return fmt.Errorf("read cleanup confirmation: %w", readErr)
		}
		answer = strings.TrimSpace(answer)
		if !strings.EqualFold(answer, "y") && !strings.EqualFold(answer, "yes") {
			fmt.Fprintln(out, "\nCleanup cancelled.")
			return nil
		}
	}
	deleted, err := store.ClearCompletedRuns(context.Background(), filepath.Join(workspace, "artifacts"))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Deleted %d completed build(s) and their stored artifacts.\n", deleted)
	return nil
}

func runServe(args []string, workspace string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	return runServeComponents(args, workspace, in, out, lookup)
}

// registrar records which repositories the control repo lists. It contacts none
// of them: that takes too long with many, and one that is out of reach must not
// stop the server.
type registrar struct {
	control *controlrepo.Repository
	store   *localdata.Store
	out     io.Writer

	mu     sync.Mutex
	warned string
}

func (r *registrar) Register(ctx context.Context) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	registrations, err := r.control.Repositories(ctx)
	if err != nil {
		return err
	}
	registrations, duplicates := controlrepo.UniqueRegistrations(registrations)
	warning := controlrepo.DuplicateRegistrationWarning(duplicates)
	if warning != "" && warning != r.warned {
		fmt.Fprintln(r.out, "[control-repo] "+warning)
	}
	r.warned = warning
	repositories := make([]build.Repository, len(registrations))
	for index, registration := range registrations {
		if repositories[index], err = source.Describe(registration.URL); err != nil {
			return fmt.Errorf("control-repo target %q: %w", registration.URL, err)
		}
	}
	return r.store.RegisterRepositories(ctx, repositories)
}

// controlSettings is what building takes from the control repo.
type controlSettings interface {
	build.ImageNamer
	build.PackagePolicies
	build.Signing
	credentialDefiner
	reliabilitySource
}

// buildSettings reads image naming and package storage settings from the
// control repo checkout, so a command that builds refuses to start without one.
func buildSettings(cfg config.Config) (controlSettings, error) {
	if !cfg.ControlRepoConfigured() {
		return nil, fmt.Errorf("naming container images needs the control repo; set control_repo in the workspace config or " + product.EnvControlRepo)
	}
	controlRepository, err := openControlRepo(cfg)
	if err != nil {
		return nil, err
	}
	return controlRepository, nil
}

// extractWorkspace removes -w/--workspace (and the =value forms) from args so every
// command takes the workspace the same way, wherever the flag appears.
func extractWorkspace(args []string) ([]string, string, error) {
	var rest []string
	workspace, found := "", false
	for index := 0; index < len(args); index++ {
		arg := args[index]
		name, value, hasValue := strings.Cut(arg, "=")
		if name != "-w" && name != "--workspace" {
			rest = append(rest, arg)
			continue
		}
		if !hasValue {
			if index+1 == len(args) {
				return nil, "", fmt.Errorf("option %s requires a workspace path", name)
			}
			index++
			value = args[index]
		}
		if found {
			return nil, "", fmt.Errorf("the workspace was specified more than once")
		}
		if strings.TrimSpace(value) == "" {
			return nil, "", fmt.Errorf("option %s requires a workspace path", name)
		}
		workspace, found = value, true
	}
	return rest, workspace, nil
}

func resolveWorkspace(explicit string, lookup config.LookupEnv) (string, error) {
	if workspace := strings.TrimSpace(explicit); workspace != "" {
		return workspace, nil
	}
	if workspace := strings.TrimSpace(env(lookup, product.EnvWorkspace)); workspace != "" {
		return workspace, nil
	}
	return "", fmt.Errorf("workspace is required; provide -w <workspace> or set " + product.EnvWorkspace)
}

func isFullCommitSHA(value string) bool {
	if len(value) != 40 && len(value) != 64 {
		return false
	}
	for _, r := range value {
		if !strings.ContainsRune("0123456789abcdefABCDEF", r) {
			return false
		}
	}
	return true
}

func isRunID(value string) bool {
	if len(value) != 32 {
		return false
	}
	for _, char := range value {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
}

func openStore(workspacePath string) (*localdata.Store, string, error) {
	workspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return nil, "", fmt.Errorf("resolve workspace path: %w", err)
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return nil, "", fmt.Errorf("create workspace: %w", err)
	}
	databasePath := filepath.Join(workspace, localdata.DatabaseFile)
	if err := os.MkdirAll(filepath.Join(workspace, "artifacts"), 0o700); err != nil {
		return nil, "", fmt.Errorf("create artifact directory: %w", err)
	}
	store, err := localdata.OpenStore(context.Background(), databasePath)
	if err != nil {
		return nil, "", err
	}
	return store, workspace, nil
}

func env(lookup config.LookupEnv, key string) string {
	if lookup == nil {
		return ""
	}
	value, _ := lookup(key)
	return value
}

func promptControlRepoRemote(in *bufio.Reader, out io.Writer) (string, error) {
	fmt.Fprint(out, "Control repo remote URL: ")
	line, err := in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("control repo remote is required")
		}
		return "", fmt.Errorf("read control repo remote: %w", err)
	}
	remote := strings.TrimSpace(line)
	if remote == "" {
		return "", fmt.Errorf("control repo remote must not be empty")
	}
	return remote, nil
}

// configureControlRepo makes sure the control repo has a checkout: cloned from
// its URL when one is set, otherwise from a remote asked for on the terminal
// when the path holds none.
func configureControlRepo(ctx context.Context, cfg *config.Config, in *bufio.Reader, out io.Writer) error {
	if cfg.ControlRepoURL != "" && !cfg.ReadsControlRepoFolder() {
		return checkoutControlRepo(ctx, *cfg, out)
	}
	absolutePath, err := filepath.Abs(cfg.ControlRepo)
	if err != nil {
		return fmt.Errorf("resolve control repo path: %w", err)
	}
	cfg.ControlRepo = absolutePath
	if cfg.Local {
		return nil // The folder is read as it is; opening it reports a missing one.
	}
	return ensureControlRepo(cfg.ControlRepo, in, out)
}

// checkoutControlRepo clones or replaces the checkout at the configured path
// from the configured URL, and warns about a URL that differs from the saved
// one and about a checkout it replaced.
func checkoutControlRepo(ctx context.Context, cfg config.Config, out io.Writer) error {
	if warning := cfg.ControlRepoURLWarning(); warning != "" {
		fmt.Fprintln(out, "[control-repo] Warning: "+warning)
	}
	path := cfg.ControlRepoPath()
	replaced, err := controlrepo.EnsureCheckout(ctx, path, cfg.ControlRepoURL)
	if err != nil {
		return err
	}
	if replaced != "" {
		fmt.Fprintf(out, "[control-repo] Warning: the checkout at %s was a clone of %s; it was replaced with a clone of %s.\n",
			path, replaced, cfg.ControlRepoURL)
	}
	return nil
}

func ensureControlRepo(path string, in *bufio.Reader, out io.Writer) error {
	absolutePath, err := filepath.Abs(path)
	if err != nil {
		return fmt.Errorf("resolve control repo path %q: %w", path, err)
	}
	info, err := os.Stat(absolutePath)
	if err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("inspect control repo path %q: %w", absolutePath, err)
	}
	if err == nil && !info.IsDir() {
		return fmt.Errorf("control repo path %q is not a directory", absolutePath)
	}
	if err == nil && exec.Command("git", "-C", absolutePath, "rev-parse", "--show-toplevel").Run() == nil {
		return nil
	}
	remote, err := promptControlRepoRemote(in, out)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(absolutePath), 0o755); err != nil {
		return fmt.Errorf("create parent directory for control repo %q: %w", absolutePath, err)
	}
	if output, err := exec.Command("git", "clone", "--quiet", "--", remote, absolutePath).CombinedOutput(); err != nil {
		return fmt.Errorf("clone control repo from %q: %w: %s", remote, err, strings.TrimSpace(string(output)))
	}
	return nil
}

const defaultQueueSize = 1000

func queueLimit(cfg config.Config) int {
	if cfg.QueueSize > 0 {
		return cfg.QueueSize
	}
	return defaultQueueSize
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` version
  `+product.Name+` validate <pipeline.yaml>
  `+product.Name+` build [folder] [flags]
  `+product.Name+` build <list|clean> [folder]
  `+product.Name+` -w <workspace> setup docker [flags]
  `+product.Name+` [-w <workspace>] status [category]
  `+product.Name+` -w <workspace> run <repository-url> <ref> [flags]
  `+product.Name+` -w <workspace> runs [run-id]
  `+product.Name+` -w <workspace> promote <run-id> <promotion>
  `+product.Name+` -w <workspace> package <list|label|transfer>
  `+product.Name+` -w <workspace> secret <set|delete|list>
  `+product.Name+` -w <workspace> maintenance run
  `+product.Name+` -w <workspace> reliability clear [--before DATE] [--repository URL]
  `+product.Name+` -w <workspace> serve [components...] [flags]

'build' needs no setup, server or control repo. Every other command that uses a
workspace takes it as -w/--workspace <path>, or from `+product.EnvWorkspace+` when the
option is omitted.

--local (or `+product.EnvLocal+`=true) is local mode: whatever the control repo says,
stages run in this machine's Docker and nothing is written to shared systems. A
new workspace remembers it, so only the first command needs it; --local=false
turns it off for one command. With --control-repo, that folder is used as it is.

'serve' and 'run' set up a new workspace by themselves. Repositories are added in
the control repo, under repositories in `+controlrepo.RegistryPath+`.

Commands:
  version      Print the program's version and the commit it was built from
  validate     Validate pipeline stage dependencies and print one possible order
  build        Build the repository you are in, with your uncommitted changes, in this
               machine's Docker; '`+product.Name+` build --help' lists its flags
  setup        One-time machine setup; '`+product.Name+` setup' lists the topics
  status       Read-only report of what was detected and whether it is ready; '`+product.Name+` status --help' lists the categories
  run          Build a branch, tag, HEAD, or commit of a repository that the control
               repo lists; '`+product.Name+` run --help' lists its flags
  runs         List, delete, or clear completed run history and stored artifacts
  promote      Release a finished build, signed with another profile, without building it again
  package      List published packages, label them, or transfer ownership
  secret       Set, delete or list credential values in the encrypted workspace store
  maintenance  Clean up data past its retention once (serve does it daily)
  reliability  Delete days of the reliability summary of build failures
  serve        Start all services or the selected components; use '`+product.Name+` serve --help' for details`)
}

func printRunUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> run <repository-url> <ref> [flags]

Build a branch, tag, HEAD, or commit in this terminal. The control repo must list
the repository. A new workspace is set up first.

Flags:
  --rebuild REASON          Build again although the same inputs were built before
  --local                   Local mode: use this machine's Docker and push nothing;
                            a new workspace remembers it
  --control-repo PATH       Control repo's checkout; in local mode the folder is
                            used as it is, with uncommitted changes
  --control-repo-url URL    Control repo's Git URL, cloned into <workspace>/control
                            when there is no checkout (or `+product.EnvControlRepoURL+`)

Examples:
  `+product.Name+` run https://github.com/owner/repository main
  `+product.Name+` run https://github.com/owner/repository main --local --control-repo C:\src\control`)
}

func printRunsUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` -w <workspace> runs [run-id]
  `+product.Name+` -w <workspace> runs delete <run-id>
  `+product.Name+` -w <workspace> runs clear [--yes]

Commands:
  runs         List run and stage outcomes
  delete       Delete one completed run and its stored artifacts
  clear        Delete all completed runs and their stored artifacts

Published packages are kept.

The clear command prompts for confirmation unless --yes is provided.
Active runs are preserved. Omit -w when `+product.EnvWorkspace+` is set.

Examples:
  `+product.Name+` -w C:\`+product.Name+`-data runs
  `+product.Name+` -w C:\`+product.Name+`-data runs delete <run-id>
  `+product.Name+` -w C:\`+product.Name+`-data runs clear
  `+product.Name+` -w C:\`+product.Name+`-data runs clear --yes`)
}

func printServeUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  `+product.Name+` serve [ui] [packages] [status] [webhook] [poll] [worker] [maintenance] [flags]

With no components, all available components are started. The webhook listener
is skipped with a warning when the control repo does not name a webhook secret
(internal_credentials.webhook_secret). When one or more components are named,
only those components are started; an explicitly selected webhook requires it.
All HTTP components share --addr.

Components:
  ui       Main web UI at /, with its API under /api
  packages Package pages at /packages, with their API and downloads
  status   Status page at /status (queue, workers, control-repo updates) and its
           API at /api/status
  webhook  Signed GitHub push events at /github/webhook
  poll     Check registered repositories for changes regularly; webhook does
           so too, for pushes it was not told about
  worker   Execute queued builds from the workspace database
  maintenance  Clean up data past its retention at start and every
           maintenance.interval (default 24h); see `+"`"+product.Name+` maintenance help`+"`"+`

Flags:
  --workspace PATH          Workspace directory (defaults to `+product.EnvWorkspace+`)
  --addr ADDRESS            Shared HTTP listen address (default 127.0.0.1:8080)
  --poll-interval DURATION  How often each repository is checked for changes
                            (default 1h with webhooks, 5m without; 0 for never)
  --worker-concurrency N    Concurrent builds (defaults to workspace config or 2)
  --status-surface both|api|page
                            Status surfaces to serve (default both)
  --status-api-url URL      Upstream status API for --status-surface page
  --status-api-token-env NAME
                            Environment variable with the upstream API token
  --local                   Local mode: use this machine's Docker, push nothing
                            and build only on request; a new workspace remembers it
  --auto-build              Build new pushes in local mode too
  --control-repo PATH       Control repo's checkout; in local mode the folder is
                            used as it is, with uncommitted changes
  --control-repo-url URL    Control repo's Git URL, cloned into <workspace>/control
                            when there is no checkout (or `+product.EnvControlRepoURL+`)

With no control repo configured, serve with the ui component shows a setup
page instead: paste the control repo's URL and the setup code from the log.

Examples:
  `+product.Name+` serve
  `+product.Name+` serve worker webhook --workspace C:\`+product.Name+`-data --poll-interval 6h
  `+product.Name+` serve --local --workspace C:\`+product.Name+`-local --control-repo C:\src\control
  `+product.Name+` serve ui status --addr 127.0.0.1:8080`)
}

func isHelpArg(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "--help"
}

// newDockerCLI returns the local Docker engines, which build the stage images
// for every execution backend.
func newDockerCLI(cfg config.Config) *execution.DockerCLI {
	return &execution.DockerCLI{
		Contexts: cfg.Docker.Contexts, WSLDistro: cfg.Docker.WSLDistro,
		Engine: cfg.Docker.Engine, Services: cfg.Docker.Services,
		StartTimeout: cfg.Docker.StartTimeout(),
	}
}

// newExecutionBackend returns what runs stages for the configured backend. With
// Kubernetes, stages run in pods and the images are still built by the local
// Docker engine; onDockerStart is told when that engine has to be started, and
// buildWaiting says whether a build needs it to be tried again, and onNotice is
// told which engine was found when the settings name none.
func newExecutionBackend(cfg config.Config, onDockerStart func(), buildWaiting func(context.Context) (bool, error), onNotice func(string)) build.Docker {
	docker := newDockerCLI(cfg)
	docker.OnStart = onDockerStart
	docker.BuildWaiting = buildWaiting
	docker.OnNotice = onNotice
	docker.OnDistroFound = rememberEngine(cfg, onNotice)
	if cfg.ExecutionBackend == config.ExecutionKubernetes {
		return &execution.Cluster{
			Images: docker,
			Pods:   &execution.Kubernetes{Context: cfg.Kubernetes.Context, Namespace: cfg.Kubernetes.Namespace},
		}
	}
	return docker
}
