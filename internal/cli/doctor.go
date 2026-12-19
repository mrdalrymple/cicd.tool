package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"app/internal/config"
	"app/internal/dockersetup"
	"app/internal/execution"
	"app/internal/product"
)

func runDoctor(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) == 0 || isHelpArg(args[0]) {
		fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] doctor <topic> [flags]

Topics:
  docker   Show what Docker setup was detected on this machine and what a build would use

Read-only: it never starts, installs or changes anything.`)
		return nil
	}
	if args[0] != "docker" {
		return fmt.Errorf("unknown doctor topic %q; run '"+product.Name+" doctor' to list topics", args[0])
	}
	return runDoctorDocker(args[1:], workspaceArg, out, lookup)
}

func runDoctorDocker(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet(product.Name+" doctor docker", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.Int("port", dockersetup.DefaultPort, "loopback TCP port setup uses for the WSL Docker Engine")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] doctor docker [--port N]

Reports the host, the Docker command line, Docker Desktop, the native Windows
engine, WSL, every Docker context, your saved settings, and which engine a Linux
or Windows build would use, then says what to run if one is not ready.

It is read-only. It does not start a stopped WSL distro just to look inside it.
With -w (or `+product.EnvWorkspace+`) it also shows that workspace's saved settings and
uses its configured contexts, as a build would; without a workspace it shows
what it detects on its own.

Exit status: 0 when every container OS this host is meant to build is ready,
1 when one is not (the verdict lines say which and how to fix it).`)
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" doctor docker [--port N]", flags.Arg(0))
	}

	options := dockersetup.DiagnoseOptions{Port: *port, Out: out, Runner: dockersetup.ExecRunner{}}
	cli := &execution.DockerCLI{}
	if workspacePath, err := resolveWorkspace(workspaceArg, lookup); err == nil {
		options.Workspace = workspacePath
		// Only reads <workspace>/config.yaml; a workspace that does not exist yet is not created.
		cfg, err := config.Load(workspacePath, "", lookup)
		if err != nil {
			options.ConfigError = err.Error()
		} else {
			options.Config = cfg
			cli = &execution.DockerCLI{
				Contexts: cfg.Docker.Contexts, WSLDistro: cfg.Docker.WSLDistro,
				Engine: cfg.Docker.Engine, Services: cfg.Docker.Services,
			}
		}
	}
	options.Engines = cli

	report := dockersetup.Diagnose(context.Background(), options)
	report.Write(out)
	if !report.Ready() {
		var notReady []string
		for _, verdict := range report.Verdicts {
			if verdict.Expected && !verdict.Ready {
				notReady = append(notReady, verdict.OS)
			}
		}
		return fmt.Errorf("docker is not ready for %s containers; the fix is above", strings.Join(notReady, " and "))
	}
	return nil
}
