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
		{name: "agent", summary: "Where stages run: the local Docker engines or a Kubernetes cluster, what was detected and which one each build would use", run: runStatusAgent},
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

// statusSettings reads the workspace's saved settings for a status report. It
// only reads: a workspace that does not exist yet is not created.
func statusSettings(workspaceArg string, lookup config.LookupEnv) (workspace string, cfg config.Config, configError string) {
	workspacePath, err := resolveWorkspace(workspaceArg, lookup)
	if err != nil {
		return "", config.Config{}, ""
	}
	cfg, err = config.Load(workspacePath, "", lookup)
	if err != nil {
		return workspacePath, config.Config{}, err.Error()
	}
	return workspacePath, cfg, ""
}

// runStatusAgentBuilder reports how agent images are built: always with the
// local Docker engine today. With the Docker backend that engine is also the
// agent, so there is nothing more than a pointer to `agent`. With Kubernetes the
// engine is only the builder, so its full report belongs here.
func runStatusAgentBuilder(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	if len(args) > 0 {
		if isHelpArg(args[0]) {
			fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] status agent-builder

Reports how the images that agents run stages in are built, which is with the
local Docker engine. When stages run in Kubernetes, this is where that Docker
engine is reported in full. It takes no flags.
Images a stage builds for itself are a separate use case and are not covered.`)
			return nil
		}
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" status agent-builder", args[0])
	}
	workspace, cfg, configError := statusSettings(workspaceArg, lookup)
	if cfg.ExecutionBackend != config.ExecutionKubernetes {
		fmt.Fprintln(out, "Agent images are built with the local Docker engine, the same one the agent uses.")
		fmt.Fprintln(out, "No separate builder service is supported yet. Whether the engine is ready is reported under `agent`.")
		return nil
	}
	fmt.Fprintln(out, "Agent images are built with the local Docker engine. The cluster does not build them, and it has to pull")
	fmt.Fprintln(out, "them from a registry: set images.push in the control repo, with an images.prefix that names the registry, to have builds push them.")
	fmt.Fprintln(out)
	return reportDocker(out, dockersetup.DefaultPort, workspace, cfg, configError)
}

func runStatusAgent(args []string, workspaceArg string, out io.Writer, lookup config.LookupEnv) error {
	flags := flag.NewFlagSet(product.Name+" status agent", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	port := flags.Int("port", dockersetup.DefaultPort, "loopback TCP port setup uses for the WSL Docker Engine")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			fmt.Fprintln(out, `Usage: `+product.Name+` [-w <workspace>] status agent [--port N]

Reports where stages run, according to the workspace's execution_backend.

For the Docker backend (the default) that is the host, the Docker command line,
Docker Desktop, the native Windows engine, WSL, every Docker context, your saved
settings, and which engine a Linux or Windows build would use.

For the Kubernetes backend it is kubectl, the configured context and namespace,
whether the cluster answers, whether this identity may create pods and run
commands in them, and the nodes' platforms. The Docker engine that builds the
images is then reported by `+"`status agent-builder`"+`.

Either way it says what to run if something is not ready. It is read-only: it
does not start a stopped WSL distro, create a pod, or touch the kubeconfig.
With -w (or `+product.EnvWorkspace+`) it uses that workspace's saved settings, as a
build would; without a workspace it shows what it detects on its own.

Exit status: 0 when everything this setup is meant to run is ready, 1 when
something is not (the lines say which and how to fix it).`)
			return nil
		}
		return err
	}
	if flags.NArg() > 0 {
		return fmt.Errorf("unexpected argument %q; usage: "+product.Name+" status agent [--port N]", flags.Arg(0))
	}
	workspace, cfg, configError := statusSettings(workspaceArg, lookup)
	if cfg.Local {
		fmt.Fprintf(out, "Mode\n  %s\n\n", strings.Join(localMode(cfg, false)[:3], "\n  "))
	}
	if cfg.ExecutionBackend == config.ExecutionKubernetes {
		return reportKubernetes(out, workspace, cfg)
	}
	return reportDocker(out, *port, workspace, cfg, configError)
}

// reportDocker prints the Docker diagnosis and fails when a container OS this
// host is meant to build is not ready.
func reportDocker(out io.Writer, port int, workspace string, cfg config.Config, configError string) error {
	options := dockersetup.DiagnoseOptions{Port: port, Out: out, Runner: dockersetup.ExecRunner{}, Workspace: workspace, ConfigError: configError}
	cli := &execution.DockerCLI{}
	if workspace != "" && configError == "" {
		options.Config = cfg
		cli = &execution.DockerCLI{
			Contexts: cfg.Docker.Contexts, WSLDistro: cfg.Docker.WSLDistro,
			Engine: cfg.Docker.Engine, Services: cfg.Docker.Services,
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

// reportKubernetes prints what a read-only look at the configured cluster found.
func reportKubernetes(out io.Writer, workspace string, cfg config.Config) error {
	status := (&execution.Kubernetes{Context: cfg.Kubernetes.Context, Namespace: cfg.Kubernetes.Namespace}).Inspect(context.Background())
	fmt.Fprintln(out, "Settings")
	fmt.Fprintf(out, "  workspace: %s\n  execution_backend: %s\n  kubernetes.context: %s\n  kubernetes.namespace: %s\n\n",
		workspace, cfg.ExecutionBackend, status.Context, status.Namespace)

	fmt.Fprintln(out, "kubectl")
	switch {
	case !status.KubectlFound:
		fmt.Fprintln(out, "  not found on PATH")
	default:
		fmt.Fprintf(out, "  client %s\n", orUnknown(status.ClientVersion))
		fmt.Fprintf(out, "  cluster %s\n", orUnknown(status.ServerVersion))
		if status.VersionSkew != "" {
			fmt.Fprintf(out, "  warning: %s\n", status.VersionSkew)
		}
	}
	fmt.Fprintln(out)

	if status.KubectlFound {
		fmt.Fprintln(out, "Cluster")
		fmt.Fprintf(out, "  context %q: %s\n", status.Context, yesNo(status.ContextKnown, "in the kubeconfig", "not in the kubeconfig (known: "+strings.Join(status.KnownContexts, ", ")+")"))
		if status.ContextKnown {
			fmt.Fprintf(out, "  answers: %s\n", yesNo(status.Reachable, "yes", "no ("+status.ReachError+")"))
		}
		if status.Reachable {
			fmt.Fprintf(out, "  namespace %q: %s\n", status.Namespace, map[string]string{
				"exists": "exists", "missing": "does not exist", "unknown": "not checked (this identity may not read namespaces)"}[status.NamespaceState])
			for _, permission := range status.Permissions {
				fmt.Fprintf(out, "  may %s: %s\n", permission.Action, permission.Allowed)
			}
			fmt.Fprintln(out)
			fmt.Fprintln(out, "Nodes")
			if status.NodesNote != "" {
				fmt.Fprintf(out, "  %s\n", status.NodesNote)
			}
			windows := false
			for _, node := range status.Nodes {
				windows = windows || node.OS == "windows"
				fmt.Fprintf(out, "  %s: %s/%s, %s\n", node.Name, node.OS, node.Arch, yesNo(node.Ready, "ready", "not ready"))
			}
			if status.NodesNote == "" && !windows {
				fmt.Fprintln(out, "  no Windows nodes: a Windows stage cannot be scheduled here")
			}
		}
		fmt.Fprintln(out)
	}

	fmt.Fprintln(out, "Verdict")
	if status.Ready {
		fmt.Fprintln(out, "  kubernetes  READY: stages can be created as pods in this namespace")
		fmt.Fprintln(out, "              note: images are built by the local Docker engine and pulled by the cluster, which needs a registry;")
		fmt.Fprintln(out, "              builds push them only when the control repo sets images.push; see `"+product.Name+" status agent-builder`")
		return nil
	}
	fmt.Fprintf(out, "  kubernetes  NOT READY: %s\n              fix: %s\n", status.Problem, status.Fix)
	return fmt.Errorf("kubernetes is not ready: %s; the fix is above", status.Problem)
}

func orUnknown(value string) string {
	if value == "" {
		return "unknown"
	}
	return value
}

func yesNo(condition bool, yes, no string) string {
	if condition {
		return yes
	}
	return no
}
