package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"cicd/internal/config"
	"cicd/internal/dockersetup"
	"cicd/internal/product"
)

func runSetup(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(out, `Usage: `+product.Name+` -w <workspace> setup <topic> [flags]

Topics:
  docker   Run Linux (WSL) and Windows (Docker Desktop) container engines side by side`)
		return nil
	}
	if args[0] != "docker" {
		return fmt.Errorf("unknown setup topic %q; run '"+product.Name+" setup' to list topics", args[0])
	}
	return runSetupDocker(args[1:], workspaceArg, in, out, lookup)
}

func runSetupDocker(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet(product.Name+" setup docker", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var options dockersetup.Options
	flags.StringVar(&options.Distro, "distro", "", "WSL 2 distro for the Linux engine (default: the default WSL 2 distro)")
	flags.IntVar(&options.Port, "port", dockersetup.DefaultPort, "loopback TCP port for the WSL Docker Engine")
	flags.StringVar(&options.ContextName, "context", dockersetup.DefaultContextName, "Docker context name for the Linux engine")
	flags.BoolVar(&options.Yes, "yes", false, "do not prompt before installing or changing anything")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: `+product.Name+` -w <workspace> setup docker [--distro NAME] [--port N] [--context NAME] [--yes]

Runs Linux builds on a Docker Engine inside WSL 2 and Windows builds on Docker
Desktop, so both can run at the same time. Safe to re-run; it only changes what
is missing. Omit -w when `+product.EnvWorkspace+` is set.`)
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" -w <workspace> setup docker [--distro NAME] [--port N] [--yes]", flags.Arg(0))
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
	// Load before touching Docker so a broken config fails before any system change.
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	options.In = in
	options.Out = out
	result, err := dockersetup.Setup(context.Background(), options)
	if err != nil {
		return err
	}
	if cfg.Docker.Contexts == nil {
		cfg.Docker.Contexts = make(map[string]string)
	}
	cfg.Docker.Contexts["linux"] = result.LinuxContext
	cfg.Docker.Contexts["windows"] = result.WindowsContext
	cfg.Docker.WSLDistro = result.Distro
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved docker.contexts to %s\n", filepath.Join(workspace, "config.yaml"))
	return nil
}
