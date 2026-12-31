package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"app/internal/config"
	"app/internal/dockersetup"
	"app/internal/product"
)

func runSetup(args []string, workspaceArg string, in io.Reader, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(out, `Usage: `+product.Name+` -w <workspace> setup <topic> [flags]

Topics:
  docker   Check or prepare the Docker engines this host needs. A Windows host runs Linux
           and Windows containers side by side, with or without Docker Desktop; a Linux
           host runs Linux containers only`)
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
	flags.IntVar(&options.Port, "port", 0, fmt.Sprintf("loopback TCP port for the WSL Docker Engine (default %d)", dockersetup.DefaultPort))
	flags.StringVar(&options.ContextName, "context", "", "Docker context name for the WSL Docker Engine (default: an existing one, or a new one named linux)")
	flags.StringVar(&options.Engine, "engine", "auto", "Windows engine: auto (one that works, else the native engine if installed, else Docker Desktop), desktop, or native (fails if not installed)")
	flags.BoolVar(&options.LinuxOnly, "linux-only", false, "set up only the Linux engine (skip Windows containers)")
	flags.BoolVar(&options.Yes, "yes", false, "do not prompt before switching Docker Desktop to Windows containers")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: `+product.Name+` -w <workspace> setup docker [--engine auto|desktop|native] [--linux-only] [--distro NAME] [--port N] [--context NAME] [--yes]

Contexts named in the settings are kept. Otherwise a Docker context that works
is used, whatever its name: your current one first, then the first by name.

Windows host: when no Linux engine works, setup uses a Docker Engine inside
WSL 2. Naming --distro, --port or --context asks for that one even if another
works. When no Windows engine works, setup uses the Docker Engine for Windows
that scripts\setup-docker.ps1 installs (--engine native) if it is installed,
otherwise Docker Desktop (--engine desktop) if it is installed. An explicit --engine fails if that engine is
not installed. The script needs an Administrator PowerShell, so setup prints its
command instead of elevating itself. Use --linux-only if you build no Windows
stages.

Linux host: checks that Docker Engine is running and explains how to install or
start it (scripts/setup-docker.sh does it). A Linux host runs Linux containers
only; running Windows stages from Linux needs Kubernetes with Windows nodes,
which has not been tried.

Safe to re-run; it only changes what is missing. Omit -w when `+product.EnvWorkspace+` is set.`)
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" -w <workspace> setup docker [--engine auto|desktop|native] [--linux-only] [--distro NAME] [--port N] [--yes]", flags.Arg(0))
	}
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return err
	}
	workspace, err := filepath.Abs(workspacePath)
	if err != nil {
		return fmt.Errorf("resolve workspace path: %w", err)
	}
	if _, err := rememberLocal(workspace, lookup); err != nil {
		return err
	}
	if err := os.MkdirAll(workspace, 0o700); err != nil {
		return fmt.Errorf("create workspace %q: %w", workspace, err)
	}
	// Load before touching Docker so a broken config fails before any system change.
	cfg, err := config.Load(workspace, "", lookup)
	if err != nil {
		return err
	}
	options.Current = cfg.Docker
	options.Engines = newDockerCLI(cfg)
	options.In = in
	options.Out = out
	result, err := dockersetup.Setup(context.Background(), options)
	if err != nil {
		return err
	}
	if !applySetupResult(&cfg, result) {
		// A Linux host uses its default Docker context, so there is nothing to save.
		return nil
	}
	if err := config.Save(cfg); err != nil {
		return err
	}
	fmt.Fprintf(out, "Saved docker settings to %s\n", filepath.Join(workspace, "config.yaml"))
	if result.Pending != "" {
		// The Linux engine is ready and saved; the exit status still says setup is unfinished.
		return fmt.Errorf("setup is incomplete:\n\n%s", result.Pending)
	}
	return nil
}

// applySetupResult copies what setup arranged into the config and reports
// whether there is anything to save.
//
// A service name is kept with its own context only: it would otherwise be used to
// start the engine that setup found or arranged.
func applySetupResult(cfg *config.Config, result dockersetup.Result) bool {
	if result.LinuxContext == "" {
		return false
	}
	if cfg.Docker.Contexts == nil {
		cfg.Docker.Contexts = make(map[string]string)
	}
	if !result.KeptLinux {
		delete(cfg.Docker.Services, "linux")
	}
	if !result.KeptWindows {
		delete(cfg.Docker.Services, "windows")
	}
	cfg.Docker.Contexts["linux"] = result.LinuxContext
	if result.WindowsContext != "" {
		cfg.Docker.Contexts["windows"] = result.WindowsContext
	} else {
		// Left over from an earlier setup, it would send Windows stages to an
		// engine this setup did not arrange.
		delete(cfg.Docker.Contexts, "windows")
	}
	cfg.Docker.WSLDistro = result.Distro
	cfg.Docker.Engine = result.Engine
	return true
}
