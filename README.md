# CI/CD

A configuration-as-code CI/CD service for building Git repositories. It runs locally (CLI and web UI) by default and can use pluggable Docker, Kubernetes, or worker-agent execution backends.

## Status

Planning; the application is not implemented yet.

## Project guide

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Pipeline example](examples.md)
- [Guidance for coding agents](agents.md)

## Initial direction

Go, YAML configuration, GitHub as the first Git host, and a Git-backed **control repo** as the source of truth. Local setup defaults to Docker, SQLite, and filesystem artifact storage; Kubernetes and registered worker agents are optional advanced backends.
