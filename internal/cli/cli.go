package cli

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"cicd/internal/config"
	"cicd/internal/localdata"
	"cicd/internal/pipeline"
)

func Run(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 {
		return fmt.Errorf("workspace is required; run 'cicd <workspace>'")
	}
	switch args[0] {
	case "validate":
		return runValidate(args[1:], out)
	case "help", "-h", "--help":
		printUsage(out)
		return nil
	case "init":
		return fmt.Errorf("setup runs automatically at startup; use 'cicd <workspace>'")
	default:
		return runStartup(args, in, out, lookup)
	}
}

func runStartup(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet("cicd", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: cicd [--control-repo PATH] <workspace>")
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
	if flags.NArg() != 1 {
		return fmt.Errorf("workspace is required; usage: cicd [--control-repo PATH] <workspace>")
	}
	workspace, err := filepath.Abs(flags.Arg(0))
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
  cicd [--control-repo PATH] <workspace>
  cicd validate <pipeline.yaml>

Commands:
  <workspace>  Start using the workspace, running first-time setup when needed
  validate     Validate pipeline stage dependencies and print one possible order`)
}
