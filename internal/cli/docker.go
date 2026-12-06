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
)

func runDocker(args []string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || args[0] != "setup" {
		return fmt.Errorf("usage: cicd docker setup [--distro NAME] [--port N] [--yes] [workspace]")
	}
	flags := flag.NewFlagSet("cicd docker setup", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	var options dockersetup.Options
	flags.StringVar(&options.Distro, "distro", "", "WSL 2 distro for the Linux engine (default: the default WSL 2 distro)")
	flags.IntVar(&options.Port, "port", dockersetup.DefaultPort, "loopback TCP port for the WSL Docker Engine")
	flags.StringVar(&options.ContextName, "context", dockersetup.DefaultContextName, "Docker context name for the Linux engine")
	flags.BoolVar(&options.Yes, "yes", false, "do not prompt before installing or changing anything")
	if err := flags.Parse(args[1:]); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: cicd docker setup [--distro NAME] [--port N] [--context NAME] [--yes] [workspace]

Runs Linux builds on a Docker Engine inside WSL 2 and Windows builds on Docker
Desktop, so both can run at the same time. Safe to re-run; it only changes what
is missing. Omit [workspace] when CICD_WORKSPACE is set.`)
			return nil
		}
		return err
	}
	if flags.NArg() > 1 {
		return fmt.Errorf("usage: cicd docker setup [--distro NAME] [--port N] [--yes] [workspace]")
	}
	explicit := ""
	if flags.NArg() == 1 {
		explicit = flags.Arg(0)
	}
	workspacePath, err := resolveWorkspace(explicit, lookup)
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
