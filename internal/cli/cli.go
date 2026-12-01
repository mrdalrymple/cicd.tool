package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"cicd/internal/artifact"
	"cicd/internal/build"
	"cicd/internal/buildworker"
	"cicd/internal/config"
	"cicd/internal/controlrepo"
	"cicd/internal/execution"
	"cicd/internal/github"
	"cicd/internal/localdata"
	"cicd/internal/pipeline"
	"cicd/internal/polling"
	"cicd/internal/source"
	"cicd/internal/web"
)

func Run(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 {
		return runStartup(args, in, out, lookup)
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], out)
	case "repo":
		return runRepo(args[1:], out, lookup)
	case "run":
		return runBuild(args[1:], out, lookup)
	case "runs":
		return runRuns(args[1:], out, lookup)
	case "serve":
		return runServe(args[1:], in, out, lookup)
	case "webhook", "ui", "info", "poll", "worker":
		return fmt.Errorf("use 'cicd serve %s' to start this server", args[0])
	case "help", "-h", "--help":
		printUsage(out)
		return nil
	case "init":
		return fmt.Errorf("setup runs automatically at startup; use 'cicd [workspace]' or set CICD_WORKSPACE")
	default:
		return runStartup(args, in, out, lookup)
	}
}

func runStartup(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet("cicd", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: cicd [--control-repo PATH] [workspace]")
		flags.VisitAll(func(option *flag.Flag) {
			fmt.Fprintf(out, "  --%s: %s\n", option.Name, option.Usage)
		})
	}
	var controlRepo string
	flags.StringVar(&controlRepo, "control-repo", "", "local control-repo checkout path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("usage: cicd [--control-repo PATH] [workspace]")
	}
	explicitWorkspace := ""
	if flags.NArg() == 1 {
		explicitWorkspace = flags.Arg(0)
	}
	workspacePath, err := resolveWorkspace(explicitWorkspace, lookup)
	if err != nil {
		return err
	}
	workspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return fmt.Errorf("create workspace %q: %w", workspace, err)
	}
	cfg, err := config.Load(workspace, controlRepo, lookup)
	if err != nil {
		return err
	}
	setupInput := bufio.NewReader(in)
	if err := configureControlRepo(&cfg, setupInput, out); err != nil {
		return err
	}
	controlRepository, err := controlrepo.Open(cfg.ControlRepo)
	if err != nil {
		return err
	}
	if err := controlRepository.Sync(context.Background()); err != nil {
		return err
	}
	databasePath := filepath.Join(workspace, "cicd.db")
	artifactDir := filepath.Join(workspace, "artifacts")
	if err := localdata.Initialize(context.Background(), databasePath, artifactDir); err != nil {
		return err
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	if cfg.ArtifactRetention > 0 {
		store, err := localdata.OpenStore(context.Background(), databasePath)
		if err != nil {
			return err
		}
		cutoff := time.Now().UTC().AddDate(0, 0, -cfg.ArtifactRetention)
		if _, err := store.PruneBefore(context.Background(), cutoff); err != nil {
			store.Close()
			return err
		}
		if err := store.Close(); err != nil {
			return err
		}
	}
	store, err := localdata.OpenStore(context.Background(), databasePath)
	if err != nil {
		return err
	}
	if err := refreshConfiguredRepositories(context.Background(), controlRepository, store, workspace); err != nil {
		store.Close()
		return err
	}
	if err := store.Close(); err != nil {
		return err
	}

	fmt.Fprintf(out, "Local workspace ready.\nWorkspace: %s\nControl repo: %s\nArtifacts: %s\nSQLite cache: %s\nConfig: %s\n",
		workspace, cfg.ControlRepo, artifactDir, databasePath, filepath.Join(workspace, "config.yaml"))
	return nil
}

func runValidate(args []string, out io.Writer) error {
	flags := flag.NewFlagSet("validate", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: cicd validate <pipeline.yaml>")
	}
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 1 {
		return fmt.Errorf("usage: cicd validate <pipeline.yaml>")
	}
	order, err := pipeline.LoadFile(flags.Arg(0))
	if err != nil {
		return err
	}
	fmt.Fprintf(out, "Valid pipeline. One possible dependency order: %s\n", strings.Join(order, " -> "))
	return nil
}

func runRepo(args []string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 {
		return fmt.Errorf("usage: cicd repo <add|refresh|list> [workspace] [repository-url]")
	}
	action := args[0]
	workspaceArg := ""
	var repositoryURL string
	switch action {
	case "list":
		if len(args) > 2 {
			return fmt.Errorf("usage: cicd repo list [workspace]")
		}
		if len(args) == 2 {
			workspaceArg = args[1]
		}
	case "add", "refresh":
		switch len(args) {
		case 2:
			repositoryURL = args[1]
		case 3:
			workspaceArg = args[1]
			repositoryURL = args[2]
		default:
			return fmt.Errorf("usage: cicd repo %s [workspace] <repository-url>", action)
		}
	default:
		return fmt.Errorf("unknown repo command %q", action)
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	var controlRepository *controlrepo.Repository
	if action == "add" {
		cfg, err := config.Load(workspacePath, "", lookup)
		if err != nil {
			return err
		}
		if cfg.ControlRepo == "" {
			return fmt.Errorf("control repo is not configured; run 'cicd %s' or set CICD_CONTROL_REPO", workspacePath)
		}
		controlRepository, err = controlrepo.Open(cfg.ControlRepo)
		if err != nil {
			return err
		}
		if err := controlRepository.Sync(context.Background()); err != nil {
			return err
		}
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	switch action {
	case "list":
		repositories, err := store.Repositories(context.Background())
		if err != nil {
			return err
		}
		if len(repositories) == 0 {
			fmt.Fprintln(out, "No Git repositories registered.")
			return nil
		}
		for _, repo := range repositories {
			fmt.Fprintf(out, "%s\t%s\t%d branches\n", repo.FullName, repo.URL, len(repo.Branches))
			for _, branch := range repo.Branches {
				fmt.Fprintf(out, "  %s\t%s\n", branch.Name, branch.Head)
			}
		}
		return nil
	case "add", "refresh":
		service := build.Service{
			Store: store,
			Git:   &source.Git{Root: filepath.Join(workspace, "repositories")},
		}
		repo, err := service.RefreshRepository(context.Background(), repositoryURL)
		if err != nil {
			return err
		}
		fmt.Fprintf(out, "Repository %s refreshed (%d branches).\n", repo.FullName, len(repo.Branches))
		if action == "add" {
			changed, err := controlRepository.Register(context.Background(), repo.URL)
			if err != nil {
				return err
			}
			if changed {
				fmt.Fprintf(out, "Control repo updated and pushed: %s\n", filepath.Join(controlRepository.Path(), controlrepo.RegistryPath))
			} else {
				fmt.Fprintf(out, "Repository already registered in control repo: %s\n", filepath.Join(controlRepository.Path(), controlrepo.RegistryPath))
			}
		}
		return nil
	}
	return nil
}

func runBuild(args []string, out io.Writer, lookup config.LookupEnv) error {
	var workspaceArg, repositoryURL, commit string
	switch len(args) {
	case 2:
		repositoryURL, commit = args[0], args[1]
	case 3:
		workspaceArg, repositoryURL, commit = args[0], args[1], args[2]
	default:
		return fmt.Errorf("usage: cicd run [workspace] <github-url> <commit>")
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
	service := build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       &source.Git{Root: filepath.Join(workspace, "repositories")},
		Docker:    execution.DockerCLI{},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
	}
	run, err := service.Trigger(context.Background(), repositoryURL, commit, "manual")
	if run.ID != "" {
		fmt.Fprintf(out, "Run %s: %s (%s)\n", run.ID, run.Status, run.Commit)
	}
	if err != nil {
		return err
	}
	return nil
}

func runRuns(args []string, out io.Writer, lookup config.LookupEnv) error {
	var workspaceArg, id string
	switch len(args) {
	case 0:
	case 1:
		if env(lookup, "CICD_WORKSPACE") != "" && isRunID(args[0]) {
			id = args[0]
		} else {
			workspaceArg = args[0]
		}
	case 2:
		workspaceArg, id = args[0], args[1]
	default:
		return fmt.Errorf("usage: cicd runs [workspace] [run-id]")
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	store, _, err := openStore(workspacePath)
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
		stages, err := store.Stages(context.Background(), run.ID)
		if err != nil {
			return err
		}
		for _, stage := range stages {
			fmt.Fprintf(out, "  %s\t%s\t%s\n", stage.Name, stage.Status, stage.OutputHash)
			if stage.Error != "" {
				fmt.Fprintf(out, "    error: %s\n", stage.Error)
			}
		}
		if run.Error != "" {
			fmt.Fprintf(out, "  error: %s\n", run.Error)
		}
	}
	return nil
}

func runWebhook(args []string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprintln(out, "Usage: cicd serve webhook [workspace] [listen-address]")
		return nil
	}
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd serve webhook [workspace] [listen-address]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	if cfg.ControlRepo == "" {
		return fmt.Errorf("control repo is not configured; run 'cicd %s' or set CICD_CONTROL_REPO", workspacePath)
	}
	controlRepository, err := controlrepo.Open(cfg.ControlRepo)
	if err != nil {
		return err
	}
	if err := controlRepository.Sync(context.Background()); err != nil {
		return err
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	addr := "127.0.0.1:8080"
	if len(args) == 2 {
		addr = args[1]
	}
	if err := refreshConfiguredRepositories(context.Background(), controlRepository, store, workspace); err != nil {
		return err
	}
	secret := env(lookup, "CICD_WEBHOOK_SECRET")
	if secret == "" {
		return fmt.Errorf("CICD_WEBHOOK_SECRET must be set to start the GitHub webhook listener")
	}
	handler := github.WebhookHandler{
		Secret:      secret,
		Queue:       store,
		QueueLimit:  queueLimit(cfg),
		Store:       store,
		ControlRepo: controlRepository,
		OnControlRepoSync: func(ctx context.Context) error {
			return refreshConfiguredRepositories(ctx, controlRepository, store, workspace)
		},
	}
	mux := http.NewServeMux()
	mux.Handle("/github/webhook", handler)
	fmt.Fprintf(out, "GitHub webhook listener: http://%s/github/webhook\n", addr)
	return http.ListenAndServe(addr, mux)
}

func runServe(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || (len(args) == 1 && isHelpArg(args[0])) {
		printServeUsage(out)
		return nil
	}
	switch args[0] {
	case "ui":
		return runServeUI(args[1:], in, out, lookup)
	case "info":
		return runServeInfo(args[1:], out, lookup)
	case "webhook":
		return runWebhook(args[1:], out, lookup)
	case "poll":
		return runPoll(args[1:], out, lookup)
	case "worker":
		return runServeWorker(args[1:], out, lookup)
	case "help":
		printServeUsage(out)
		return nil
	default:
		return fmt.Errorf("unknown serve command %q; usage: cicd serve <ui|info|webhook|poll|worker>", args[0])
	}
}

func runPoll(args []string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprintln(out, "Usage: cicd serve poll [workspace] [poll-interval]")
		return nil
	}
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd serve poll [workspace] [poll-interval]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
	}
	interval := 5 * time.Minute
	if len(args) == 2 {
		var err error
		interval, err = time.ParseDuration(args[1])
		if err != nil || interval <= 0 {
			return fmt.Errorf("poll interval must be a positive Go duration (for example, 5m)")
		}
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	if cfg.ControlRepo == "" {
		return fmt.Errorf("control repo is not configured; run 'cicd %s' or set CICD_CONTROL_REPO", workspacePath)
	}
	controlRepository, err := controlrepo.Open(cfg.ControlRepo)
	if err != nil {
		return err
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	poller := polling.Poller{
		ControlRepo: controlRepository,
		Store:       store,
		Git:         &source.Git{Root: filepath.Join(workspace, "repositories")},
		Queue:       store,
		QueueLimit:  queueLimit(cfg),
		Concurrency: polling.DefaultConcurrency,
	}
	fmt.Fprintf(out, "Git polling service: checking all branches every %s (up to %d repositories concurrently).\n",
		interval, polling.DefaultConcurrency)
	for {
		stats, err := poller.Poll(context.Background())
		fmt.Fprintf(out, "Polling complete: checked %d repositories; queued %d builds.\n",
			stats.Repositories, stats.BuildsQueued)
		if err != nil {
			fmt.Fprintf(out, "Polling errors: %v\n", err)
		}
		time.Sleep(interval)
	}
}

func runServeWorker(args []string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprintln(out, "Usage: cicd serve worker [workspace] [concurrency]")
		return nil
	}
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd serve worker [workspace] [concurrency]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	concurrency := cfg.BuildConcurrency
	if concurrency < 1 {
		concurrency = 2
	}
	if len(args) == 2 {
		concurrency, err = strconv.Atoi(args[1])
		if err != nil || concurrency < 1 {
			return fmt.Errorf("worker concurrency must be a positive integer")
		}
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	service := &build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       &source.Git{Root: filepath.Join(workspace, "repositories")},
		Docker:    execution.DockerCLI{},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
	}
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read worker hostname: %w", err)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	fmt.Fprintf(out, "Build worker started with concurrency %d; waiting for database queue jobs.\n", concurrency)
	var workers sync.WaitGroup
	for index := 0; index < concurrency; index++ {
		workers.Add(1)
		go func(index int) {
			defer workers.Done()
			workerID := fmt.Sprintf("%s-%d-%d", hostname, os.Getpid(), index+1)
			runner := buildworker.Worker{
				ID:       workerID,
				Queue:    store,
				Executor: service,
				OnBuildFailure: func(job localdata.BuildJob, err error) {
					fmt.Fprintf(out, "Build queue job %d failed: %v\n", job.ID, err)
				},
			}
			for ctx.Err() == nil {
				if err := runner.Run(ctx); err != nil && ctx.Err() == nil {
					fmt.Fprintf(out, "Build worker %s: %v\n", workerID, err)
					time.Sleep(time.Second)
				}
			}
		}(index)
	}
	<-ctx.Done()
	workers.Wait()
	fmt.Fprintln(out, "Build worker stopped.")
	return nil
}

func runServeUI(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 1 && isHelpArg(args[0]) {
		fmt.Fprintln(out, "Usage: cicd serve ui [workspace] [listen-address]")
		return nil
	}
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd serve ui [workspace] [listen-address]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	workspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return fmt.Errorf("create workspace %q: %w", workspace, err)
	}
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	if err := configureControlRepo(&cfg, bufio.NewReader(in), out); err != nil {
		return err
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	controlRepository, err := controlrepo.Open(cfg.ControlRepo)
	if err != nil {
		return err
	}
	if err := controlRepository.Sync(context.Background()); err != nil {
		return err
	}
	store, workspace, err := openStore(workspacePath)
	if err != nil {
		return err
	}
	defer store.Close()
	addr := "127.0.0.1:8080"
	if len(args) == 2 {
		addr = args[1]
	}
	if err := refreshConfiguredRepositories(context.Background(), controlRepository, store, workspace); err != nil {
		return err
	}
	authToken := ""
	if cfg.AuthTokenRef == "env:CICD_AUTH_TOKEN" {
		authToken = env(lookup, "CICD_AUTH_TOKEN")
	}
	handler := web.Handler{Store: store, Queue: store, QueueLimit: queueLimit(cfg), AuthToken: authToken}
	fmt.Fprintf(out, "CI/CD local web UI: http://%s/\nPress Ctrl+C to exit.\n", addr)
	return http.ListenAndServe(addr, handler)
}

func runServeInfo(args []string, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet("cicd serve info", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	componentValue := flags.String("component", string(web.InfoComponentBoth), "which info surface to serve: both, api, or ui")
	apiURL := flags.String("api-url", "", "diagnostics API endpoint used by UI-only mode")
	apiTokenEnv := flags.String("api-token-env", "", "environment variable containing the upstream API bearer token")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			printServeInfoUsage(out)
			return nil
		}
		return err
	}
	if flags.NArg() > 2 {
		return fmt.Errorf("usage: cicd serve info [--component both|api|ui] [--api-url URL] [--api-token-env NAME] [workspace] [listen-address]")
	}
	component := web.InfoComponent(*componentValue)
	if component != web.InfoComponentBoth && component != web.InfoComponentAPI && component != web.InfoComponentUI {
		return fmt.Errorf("invalid info component %q; choose both, api, or ui", *componentValue)
	}
	if component == web.InfoComponentUI {
		if err := validateDiagnosticsURL(*apiURL); err != nil {
			return err
		}
	} else if *apiURL != "" || *apiTokenEnv != "" {
		return fmt.Errorf("--api-url and --api-token-env are only valid with --component ui")
	}
	workspaceArg := ""
	if flags.NArg() > 0 {
		workspaceArg = flags.Arg(0)
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	cfg, err := config.Load(workspacePath, "", lookup)
	if err != nil {
		return err
	}
	addr := "127.0.0.1:8080"
	if flags.NArg() == 2 {
		addr = flags.Arg(1)
	}
	authToken := ""
	if cfg.AuthTokenRef == "env:CICD_AUTH_TOKEN" {
		authToken = env(lookup, "CICD_AUTH_TOKEN")
	}
	apiToken := ""
	if *apiTokenEnv != "" {
		apiToken = env(lookup, *apiTokenEnv)
		if apiToken == "" {
			return fmt.Errorf("upstream API token environment variable %q is not set", *apiTokenEnv)
		}
		if authToken == "" {
			return fmt.Errorf("CICD_AUTH_TOKEN must be set to protect the UI-only proxy when --api-token-env is used")
		}
		endpoint, _ := url.Parse(*apiURL)
		if endpoint.Scheme != "https" {
			return fmt.Errorf("--api-token-env requires an https --api-url")
		}
	}
	var store *localdata.Store
	var reporter web.OperationalReporter
	if component != web.InfoComponentUI {
		store, _, err = openStore(workspacePath)
		if err != nil {
			return err
		}
		defer store.Close()
		reporter = store
	}
	handler := web.InfoHandler{
		Component: component, Operations: reporter, QueueLimit: queueLimit(cfg),
		AuthToken: authToken, DiagnosticsURL: *apiURL, DiagnosticsToken: apiToken,
	}
	if component == web.InfoComponentAPI {
		fmt.Fprintf(out, "CI/CD diagnostics API: http://%s/api/diagnostics\nPress Ctrl+C to exit.\n", addr)
	} else {
		fmt.Fprintf(out, "CI/CD instance information: http://%s/\nPress Ctrl+C to exit.\n", addr)
	}
	return http.ListenAndServe(addr, handler)
}

func validateDiagnosticsURL(value string) error {
	parsed, err := url.ParseRequestURI(value)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") ||
		parsed.Host == "" || parsed.User != nil || parsed.RawQuery != "" ||
		parsed.Fragment != "" || parsed.Path != "/api/diagnostics" {
		return fmt.Errorf("--api-url must be an absolute http(s) URL ending in /api/diagnostics")
	}
	return nil
}

func printServeInfoUsage(out io.Writer) {
	fmt.Fprintln(out, "Usage: cicd serve info [--component both|api|ui] [--api-url URL] [--api-token-env NAME] [workspace] [listen-address]")
	fmt.Fprintln(out, "  both  Serve the info UI and diagnostics API (default)")
	fmt.Fprintln(out, "  api   Serve only the diagnostics API")
	fmt.Fprintln(out, "  ui    Serve the info UI and proxy its API requests to --api-url")
}

func refreshConfiguredRepositories(ctx context.Context, controlRepository *controlrepo.Repository, store *localdata.Store, workspace string) error {
	registrations, err := controlRepository.Repositories(ctx)
	if err != nil {
		return err
	}
	service := build.Service{
		Store: store,
		Git:   &source.Git{Root: filepath.Join(workspace, "repositories")},
	}
	for _, registration := range registrations {
		if _, err := service.RefreshRepository(ctx, registration.URL); err != nil {
			return fmt.Errorf("refresh control-repo target %q: %w", registration.URL, err)
		}
	}
	return nil
}

func resolveWorkspace(explicit string, lookup config.LookupEnv) (string, error) {
	if workspace := strings.TrimSpace(explicit); workspace != "" {
		return workspace, nil
	}
	if workspace := strings.TrimSpace(env(lookup, "CICD_WORKSPACE")); workspace != "" {
		return workspace, nil
	}
	return "", fmt.Errorf("workspace is required; provide it or set CICD_WORKSPACE")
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
	databasePath := filepath.Join(workspace, "cicd.db")
	artifactDir := filepath.Join(workspace, "artifacts")
	if err := localdata.Initialize(context.Background(), databasePath, artifactDir); err != nil {
		return nil, "", err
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

func promptControlRepo(in *bufio.Reader, out io.Writer) (string, error) {
	fmt.Fprint(out, "Control repo path (existing Git checkout or location for cloning): ")
	line, err := in.ReadString('\n')
	if err != nil && !(errors.Is(err, io.EOF) && line != "") {
		if errors.Is(err, io.EOF) {
			return "", fmt.Errorf("control repo is required; rerun with --control-repo")
		}
		return "", fmt.Errorf("read control repo path: %w", err)
	}
	path := strings.TrimSpace(line)
	if path == "" {
		return "", fmt.Errorf("control repo path must not be empty")
	}
	return path, nil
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

func configureControlRepo(cfg *config.Config, in *bufio.Reader, out io.Writer) error {
	if cfg.ControlRepo == "" {
		path, err := promptControlRepo(in, out)
		if err != nil {
			return err
		}
		cfg.ControlRepo = path
	}
	absolutePath, err := filepath.Abs(cfg.ControlRepo)
	if err != nil {
		return fmt.Errorf("resolve control repo path: %w", err)
	}
	cfg.ControlRepo = absolutePath
	return ensureControlRepo(cfg.ControlRepo, in, out)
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
  cicd [--control-repo PATH] [workspace]
  cicd validate <pipeline.yaml>
  cicd repo <add|refresh|list> [workspace] [github-url]
  cicd run [workspace] <github-url> <commit>
  cicd runs [workspace] [run-id]
  cicd serve <ui|info|webhook|poll|worker> [workspace] [listen-address|poll-interval|concurrency]

Commands:
  [workspace]  Use this workspace or CICD_WORKSPACE; run first-time setup when needed
  validate     Validate pipeline stage dependencies and print one possible order
  repo         Add Git repositories and refresh branches and head commits using Git
  run          Trigger a local Docker build for a registered repository and commit
  runs         List run and stage outcomes
  serve        Start a local server; use 'cicd serve --help' for server commands`)
}

func printServeUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  cicd serve <ui|info|webhook|poll|worker> [workspace] [listen-address|poll-interval|concurrency]
  cicd serve ui [workspace] [listen-address]
  cicd serve info [--component both|api|ui] [--api-url URL] [--api-token-env NAME] [workspace] [listen-address]
  cicd serve webhook [workspace] [listen-address]
  cicd serve poll [workspace] [poll-interval]
  cicd serve worker [workspace] [concurrency]

Servers:
  ui       Start the local loopback web UI and JSON API
  info     Show operational queue and build timing information
  webhook  Listen for signed GitHub push events at /github/webhook
  poll     Poll registered repositories for updated branch heads
  worker   Execute queued builds from the workspace database`)
}

func isHelpArg(arg string) bool {
	return arg == "help" || arg == "-h" || arg == "--help"
}
