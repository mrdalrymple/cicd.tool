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

// statusCategory is one thing `status` can report on. Add an entry here to add
// a category, such as the build agent or Kubernetes, when there is something real
// to report.
type statusCategory struct {
	name    string
	summary string
	run     func(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error
}

// statusCategories lists the categories in the order `status` reports them. It
// is a variable so tests can substitute fakes for real machine detection.
var statusCategories = func() []statusCategory {
	return []statusCategory{
		{name: "agent", summary: "Where stages run: today the local Docker engines, what was detected and which one each build would use", run: runStatusAgent},
		{name: "agent-builder", summary: "How the images that agents run stages in are built", run: runStatusAgentBuilder},
	}
}

func printStatusUsage(out io.Writer) {
	fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] status [category] [flags]

Shows what was detected on this machine and whether it is ready. It only reads:
it never starts, installs or changes anything.

With no category it reports every category below, one after another. Name a
category to see only that one, and to pass it flags.

Categories:`)
	for _, category := range statusCategories() {
		fmt.Fprintf(out, "  %-14s %s\n", category.name, category.summary)
	}
	fmt.Fprintln(out, `
Exit status: 0 when everything reported is ready, 1 when something is not (the
output says what and how to fix it).`)
}

func runStatus(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) > 0 && isHelpArg(args[0]) {
		printStatusUsage(out)
		return nil
	}
	categories := statusCategories()
	if len(args) == 0 {
		var failures []string
		for index, category := range categories {
			if index > 0 {
				fmt.Fprintln(out)
			}
			fmt.Fprintf(out, "=== %s ===\n\n", category.name)
			if err := category.run(nil, workspaceArg, out, lookup); err != nil {
				failures = append(failures, err.Error())
			}
		}
		if len(failures) > 0 {
			return errors.New(strings.Join(failures, "\n"))
		}
		return nil
	}
	for _, category := range categories {
		if category.name == args[0] {
			return category.run(args[1:], workspaceArg, out, lookup)
		}
	}
	names := make([]string, 0, len(categories))
	for _, category := range categories {
		names = append(names, category.name)
	}
	return fmt.Errorf("unknown status category %q; use one of %s, or no category for all of them", args[0], strings.Join(names, ", "))
}

// runStatusAgentBuilder reports how agent images are built. Today that is the
// local Docker engine the agent already uses, so there is nothing of its own to
// check: whether that engine works is reported under `agent`. A builder service
// that someone implements, with a plugin here, would be reported by this
// category when it exists.
func runStatusAgentBuilder(args []string, _ string, out io.Writer, _ config.LookupEnv) error {
	if len(args) > 0 {
		if isHelpArg(args[0]) {
			fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] status agent-builder

Reports how the images that agents run stages in are built. It takes no flags.
Images a stage builds for itself are a separate use case and are not covered.`)
			return nil
		}
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" status agent-builder", args[0])
	}
	fmt.Fprintln(out, "Agent images are built with the local Docker engine, the same one the agent uses.")
	fmt.Fprintln(out, "No separate builder service is supported yet. Whether the engine is ready is reported under `agent`.")
	return nil
}

func runStatusAgent(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet(product.Name+" status agent", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.Int("port", dockersetup.DefaultPort, "loopback TCP port setup uses for the WSL Docker Engine")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] status agent [--port N]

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
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" status agent [--port N]", flags.Arg(0))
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
