package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"cicd/internal/artifact"
	"cicd/internal/build"
	"cicd/internal/config"
	"cicd/internal/execution"
	"cicd/internal/github"
	"cicd/internal/localdata"
	"cicd/internal/pipeline"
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
	case "webhook":
		return runWebhook(args[1:], out, lookup)
	case "serve", "ui":
		return runServe(args[1:], out, lookup)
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
	if cfg.ControlRepo == "" {
		cfg.ControlRepo, err = promptControlRepo(in, out)
		if err != nil {
			return err
		}
	}
	cfg.ControlRepo, err = filepath.Abs(cfg.ControlRepo)
	if err != nil {
		return fmt.Errorf("resolve control repo path: %w", err)
	}
	if err := ensureControlRepo(cfg.ControlRepo); err != nil {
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
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd webhook [workspace] [listen-address]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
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
	addr := "127.0.0.1:8080"
	if len(args) == 2 {
		addr = args[1]
	}
	service := &build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       &source.Git{Root: filepath.Join(workspace, "repositories")},
		Docker:    execution.DockerCLI{},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
	}
	scheduler := build.NewScheduler(func(ctx context.Context, request build.TriggerRequest) (build.Run, error) {
		return service.TriggerRequest(ctx, request)
	}, 2, 20)
	defer scheduler.Close()
	secret := env(lookup, "CICD_WEBHOOK_SECRET")
	if secret == "" {
		return fmt.Errorf("CICD_WEBHOOK_SECRET must be set to start the GitHub webhook listener")
	}
	handler := github.WebhookHandler{
		Secret:  secret,
		Trigger: scheduler,
		Store:   store,
	}
	mux := http.NewServeMux()
	mux.Handle("/github/webhook", handler)
	fmt.Fprintf(out, "GitHub webhook listener: http://%s/github/webhook\n", addr)
	return http.ListenAndServe(addr, mux)
}

func runServe(args []string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) > 2 {
		return fmt.Errorf("usage: cicd serve [workspace] [listen-address]")
	}
	workspaceArg := ""
	if len(args) > 0 {
		workspaceArg = args[0]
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
	addr := "127.0.0.1:8080"
	if len(args) == 2 {
		addr = args[1]
	}
	service := &build.Service{
		Workspace: workspace,
		Store:     store,
		Git:       &source.Git{Root: filepath.Join(workspace, "repositories")},
		Docker:    execution.DockerCLI{},
		Artifacts: artifact.Local{Root: filepath.Join(workspace, "artifacts")},
	}
	scheduler := build.NewScheduler(func(ctx context.Context, request build.TriggerRequest) (build.Run, error) {
		return service.TriggerRequest(ctx, request)
	}, 2, 20)
	defer scheduler.Close()
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	authToken := ""
	if cfg.AuthTokenRef == "env:CICD_AUTH_TOKEN" {
		authToken = env(lookup, "CICD_AUTH_TOKEN")
	}
	handler := web.Handler{Store: store, Trigger: service, Queue: scheduler, AuthToken: authToken}
	fmt.Fprintf(out, "CI/CD local web UI: http://%s/\nPress Ctrl+C to exit.\n", addr)
	return http.ListenAndServe(addr, handler)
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

func promptControlRepo(in io.Reader, out io.Writer) (string, error) {
	fmt.Fprint(out, "Control repo path (existing Git checkout or new directory): ")
	line, err := bufio.NewReader(in).ReadString('\n')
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

func ensureControlRepo(path string) error {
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
	if os.IsNotExist(err) {
		if err := os.MkdirAll(absolutePath, 0o755); err != nil {
			return fmt.Errorf("create control repo directory %q: %w", absolutePath, err)
		}
		if output, err := exec.Command("git", "-C", absolutePath, "init", "--quiet").CombinedOutput(); err != nil {
			return fmt.Errorf("initialize control repo with git: %w: %s", err, strings.TrimSpace(string(output)))
		}
		return nil
	}
	if err := exec.Command("git", "-C", absolutePath, "rev-parse", "--show-toplevel").Run(); err != nil {
		return fmt.Errorf("control repo path %q is not a Git checkout: %w", absolutePath, err)
	}
	return nil
}

func printUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage:
  cicd [--control-repo PATH] [workspace]
  cicd validate <pipeline.yaml>
  cicd repo <add|refresh|list> [workspace] [github-url]
  cicd run [workspace] <github-url> <commit>
  cicd runs [workspace] [run-id]
  cicd webhook [workspace] [listen-address]
  cicd serve [workspace] [listen-address]

Commands:
  [workspace]  Use this workspace or CICD_WORKSPACE; run first-time setup when needed
  validate     Validate pipeline stage dependencies and print one possible order
  repo         Add Git repositories and refresh branches and head commits using Git
  run          Trigger a local Docker build for a registered repository and commit
  runs         List run and stage outcomes
  webhook      Listen for signed GitHub push events at /github/webhook
  serve        Start the local loopback web UI and JSON API`)
}
