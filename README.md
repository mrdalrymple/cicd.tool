# CI/CD

A configuration-as-code CI/CD service for building Git repositories. It runs locally (CLI and web UI) by default and can use pluggable Docker, Kubernetes, or worker-agent execution backends.

## Status

Phase 1 foundation: workspace setup and provisional pipeline dependency validation are available. Build execution, web UI, Git provider integration, and hosted operation are not implemented yet.

## Try it

Run the compiled application with a workspace directory. The first launch prompts for a control-repo checkout if the workspace has not been configured; config, SQLite, and artifacts are stored under that workspace.

```text
cicd <workspace>
```

For example, mount a persistent volume at `/data` in a container and run `cicd /data`. On Windows, use a mounted or local directory such as `cicd C:\cicd-data`. A control repo can be provided with `--control-repo PATH` or `CICD_CONTROL_REPO`; precedence is CLI flag, environment, then the workspace config file.

Validate a pipeline's stage inbox references and dependency graph:

```text
cicd validate .cicd/pipeline.yaml
```

The pipeline file and package-dependency syntax remain provisional; validation currently focuses on stage ordering and inbox references.

The Go application compiles to a standalone executable; Go is needed to build from source, not to run that executable. This repository does not yet publish release binaries. To build locally, install Go and run `go build -o cicd.exe ./cmd/cicd` on Windows (use an appropriate output name on other platforms).

## Project guide

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Pipeline example](examples.md)
- [Guidance for coding agents](agents.md)

## Initial direction

Go, YAML configuration, GitHub as the first Git host, and a Git-backed **control repo** as the source of truth. Local setup defaults to Docker, SQLite, and filesystem artifact storage; Kubernetes and registered worker agents are optional advanced backends.
