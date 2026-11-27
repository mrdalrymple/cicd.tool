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
		printUsage(out)
		return nil
	}
	switch args[0] {
	case "init":
		return runInit(args[1:], in, out, lookup)
	case "validate":
		return runValidate(args[1:], out)
	case "help", "-h", "--help":
		printUsage(out)
		return nil
	default:
		return fmt.Errorf("unknown command %q; run 'cicd help' for usage", args[0])
	}
}

func runInit(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet("init", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	flags.Usage = func() {
		fmt.Fprintln(out, "Usage: cicd init [options]")
		flags.VisitAll(func(option *flag.Flag) {
			fmt.Fprintf(out, "  --%s: %s\n", option.Name, option.Usage)
		})
	}
	var overrides config.Overrides
	flags.StringVar(&overrides.ConfigFile, "config", "", "local config file path")
	flags.StringVar(&overrides.ControlRepo, "control-repo", "", "local control-repo checkout path")
	flags.StringVar(&overrides.DataDir, "data-dir", "", "local application data directory")
	flags.StringVar(&overrides.ArtifactDir, "artifact-dir", "", "local artifact directory")
	flags.StringVar(&overrides.Database, "database", "", "SQLite database path")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return nil
		}
		return err
	}
	if flags.NArg() != 0 {
		return fmt.Errorf("init does not accept positional arguments")
	}

	defaults, err := config.UserDefaults()
	if err != nil {
		return err
	}
	cfg, err := config.Load(overrides, lookup, defaults)
	if err != nil {
		return err
	}
	cfg.ConfigFile, err = absolutePath(cfg.ConfigFile)
	if err != nil {
		return fmt.Errorf("resolve config file path: %w", err)
	}
	if cfg.ControlRepo == "" {
		cfg.ControlRepo, err = promptControlRepo(in, out)
		if err != nil {
			return err
		}
	}
	for _, path := range []struct {
		label string
		value *string
	}{
		{label: "control repo", value: &cfg.ControlRepo},
		{label: "data directory", value: &cfg.DataDir},
		{label: "artifact directory", value: &cfg.ArtifactDir},
		{label: "database path", value: &cfg.Database},
	} {
		*path.value, err = absolutePath(*path.value)
		if err != nil {
			return fmt.Errorf("resolve %s path: %w", path.label, err)
		}
	}
	if err := ensureControlRepo(cfg.ControlRepo); err != nil {
		return err
	}
	if err := localdata.Initialize(context.Background(), cfg.Database, cfg.ArtifactDir); err != nil {
		return err
	}
	if err := config.Save(cfg); err != nil {
		return err
	}

	fmt.Fprintf(out, "Initialized local runtime.\nControl repo: %s\nArtifacts: %s\nSQLite cache: %s\nConfig: %s\n",
		cfg.ControlRepo, cfg.ArtifactDir, cfg.Database, cfg.ConfigFile)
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

func absolutePath(path string) (string, error) {
	if path == "" {
		return "", fmt.Errorf("path is empty")
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return absolute, nil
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
  cicd init [--control-repo PATH] [--config PATH] [--data-dir PATH] [--artifact-dir PATH] [--database PATH]
  cicd validate <pipeline.yaml>

Commands:
  init      Select a control repo and initialize local SQLite/artifact storage
  validate  Validate pipeline stage dependencies and print one possible order`)
}
