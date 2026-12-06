# CI/CD

A small, Git-focused CI/CD tool. Describe build stages in your repository, and the tool runs them in isolated Docker containers, passing only declared outputs between stages. Configuration lives in Git: a **control repo** lists the repositories to build, and each target repo holds a small `.cicd/pipeline.yaml`.

## Prerequisites

- Git
- Docker with a reachable daemon (the tool tries once to start Docker Desktop if it is stopped)
- Go, to build from source

## Quickstart

Build the executable (Windows shown; on Linux or macOS run `go build -o cicd ./cmd/cicd`):

```text
.\build.ps1
```

Pick a workspace folder for local data, then register a repository and build a commit:

```text
.\.dev\bin\cicd.exe C:\cicd-data
.\.dev\bin\cicd.exe repo add C:\cicd-data https://github.com/owner/repository
.\.dev\bin\cicd.exe run C:\cicd-data https://github.com/owner/repository <full-commit-sha>
.\.dev\bin\cicd.exe runs C:\cicd-data
```

The first command asks you to choose a control repo, either an existing checkout or a remote to clone. Run `cicd serve` to start the web UI at `http://127.0.0.1:8080`, along with the worker, polling, and the optional webhook listener.

## Pipelines

A target repository defines its build in `.cicd/pipeline.yaml`. The format is still provisional; see the [pipeline example](examples.md). Before a build is queued, the tool checks that the commit has a valid pipeline and that the referenced Dockerfiles and contexts exist.

## More detail

- [Operations guide](docs/operations.md): `serve` components, webhooks and polling, the build queue, Docker contexts, history cleanup, and the Info dashboard
- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Implementation status](docs/implementation-status.md)
- [Guidance for coding agents](agents.md)
