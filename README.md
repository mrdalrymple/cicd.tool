# CI/CD

A configuration-as-code CI/CD service for building Git repositories. It runs locally (CLI and web UI) by default and can use pluggable Docker, Kubernetes, or worker-agent execution backends.

## Status

Phase 1 foundation: local setup and provisional pipeline dependency validation are available. Build execution, web UI, Git provider integration, and hosted operation are not implemented yet.

## Try it

Initialize local settings, a control-repo checkout, a SQLite cache, and an artifact directory:

```powershell
go run ./cmd/cicd init
```

Provide `--control-repo PATH` to avoid the first-run prompt. Runtime settings can also be supplied through `CICD_CONTROL_REPO`, `CICD_CONFIG`, `CICD_DATA_DIR`, `CICD_ARTIFACT_DIR`, and `CICD_DATABASE_PATH`, or in the local config file. Precedence is CLI flags, environment, then config file.

Validate a pipeline's stage inbox references and dependency graph:

```powershell
go run ./cmd/cicd validate .cicd/pipeline.yaml
```

The pipeline file and package-dependency syntax remain provisional; validation currently focuses on stage ordering and inbox references.

## Project guide

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Pipeline example](examples.md)
- [Guidance for coding agents](agents.md)

## Initial direction

Go, YAML configuration, GitHub as the first Git host, and a Git-backed **control repo** as the source of truth. Local setup defaults to Docker, SQLite, and filesystem artifact storage; Kubernetes and registered worker agents are optional advanced backends.
