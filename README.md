# CI/CD

A small, Git-focused CI/CD tool. Describe build stages in your repository, and the tool runs them in isolated Docker containers, passing only declared outputs between stages. Configuration lives in Git: a **control repo** lists the repositories to build, and each target repo holds a small `.cicd/pipeline.yaml`.

## Prerequisites

- Git
- Docker with a reachable daemon (the tool tries once to start Docker Desktop if it is stopped)
- Go, only if you build from source

## Quickstart

Download the executable for your platform from the project's GitHub releases, or build it from source (Windows shown; on Linux or macOS run `go build -o cicd ./cmd/cicd`):

```text
.\build.ps1
```

Run it from the build output as `.\.dev\bin\cicd.exe` (called `cicd` below), then set up, register a repository, and build a branch:

```text
cicd
cicd repo add https://github.com/owner/repository
cicd run https://github.com/owner/repository main
cicd runs
```

The first command asks you to choose a control repo, either an existing checkout or a remote to clone. Local data lives in a per-user workspace (`%LOCALAPPDATA%\cicd` on Windows, `~/.local/share/cicd` on Linux, `~/Library/Application Support/cicd` on macOS). To use another location, pass it as the first argument of any command (for example `cicd C:\cicd-data`) or set `CICD_WORKSPACE`. `run` accepts a branch, tag, `HEAD`, or commit SHA.

Run `cicd serve` to start the web UI at `http://127.0.0.1:8080`, along with the worker, polling, and the optional webhook listener.

## Pipelines

A target repository defines its build in `.cicd/pipeline.yaml`. The format is still provisional; see the [pipeline example](examples.md). Before a build is queued, the tool checks that the commit has a valid pipeline and that the referenced Dockerfiles and contexts exist.

## More detail

- [Operations guide](docs/operations.md): `serve` components, webhooks and polling, the build queue, Docker contexts, history cleanup, and the Info dashboard
- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Implementation status](docs/implementation-status.md)
- [Guidance for coding agents](AGENTS.md)
