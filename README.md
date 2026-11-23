# CI/CD

A configuration-as-code CI/CD service for building Git repositories on Kubernetes. It is intended to run locally (CLI and web UI) or as a hosted service.

## Status

Planning; the application is not implemented yet.

## Project guide

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Pipeline example](examples.md)
- [Guidance for coding agents](agents.md)

## Initial direction

Go, YAML configuration, GitHub as the first Git host, and a Git-backed **control repo** as the source of truth. The first usable mode is local CLI plus a local web UI. Kubernetes is the initial build execution backend.
