# CI/CD

A small, Git-focused CI/CD tool. Describe build stages in your repository, and the tool runs them in isolated Docker containers, passing only declared outputs between stages. Configuration lives in Git: a **control repo** lists the repositories to build, and each target repo holds a small `.cicd/pipeline.yaml`.

## Prerequisites

- Git
- A Docker engine on this machine; Docker Desktop is optional. See [Docker setup](#docker-setup)
- Go, only if you build from source

## Quickstart

Download the executable for your platform from the project's GitHub releases, or build it from source (Windows shown; on Linux or macOS run `go build -o cicd ./cmd/cicd`):

```text
.\build.ps1
```

If Docker is not set up yet, or you want to build Linux and Windows stages together, see [Docker setup](#docker-setup) first.

**Build the repository you are in.** With the executable (`.\.dev\bin\cicd.exe` after building; called `cicd` below), this needs no server, control repo or other setup:

```text
cd C:\src\my-app
cicd build
```

It runs the stages of `.cicd/pipeline.yaml` in your Docker, on your files as they are, uncommitted changes included, and shows each stage's inbox, steps and outbox. `cicd build -o out` also copies the results to a folder. See [Build a folder](docs/operations.md#build-a-folder).

**Run a server** for all your repositories. Choose a folder for local data (the workspace) and set `CICD_WORKSPACE` to it once, so later commands can omit it. Then start the server with your **control repo**, the Git repository that lists what to build:

```text
$env:CICD_WORKSPACE = "C:\cicd-data"
cicd serve --control-repo C:\src\control
```

`--control-repo` is a checkout of it, which is remembered. Without it, the web UI asks for the control repo's Git URL the first time. List the repositories to build in the control repo's `repositories.yaml`, then commit and push it:

```yaml
repositories:
  - url: https://github.com/owner/repository
```

Build from the web UI, or in your terminal:

```text
cicd run https://github.com/owner/repository main
cicd runs
```

`run` sets up a new workspace too, so it also works without `serve`; it takes the same `--control-repo`. `cicd` alone prints the help. Instead of setting the variable, pass `-w <workspace>` (or `--workspace`) to any command, for example `cicd -w C:\cicd-data runs`. `run` accepts a branch, tag, `HEAD`, or commit SHA.

`cicd serve` starts the web UI at `http://127.0.0.1:8080`, along with the worker, polling, and the optional webhook listener. Builds update on screen as they run, and the **Packages** tab lets you browse and download what they published.

**Try an existing control repo on your machine.** Add `--local` the first time: `cicd -w C:\cicd-local serve --local --control-repo <folder>`; after that, `cicd -w C:\cicd-local serve` is enough. Stages run in your Docker and nothing is pushed to shared systems, whatever the control repo says. See [Local mode](docs/operations.md#local-mode).

To host it instead, run the standalone image, which holds the server and its own Docker engine in one privileged container: `docker run -d --privileged -p 8080:8080 -v cicd-workspace:/workspace -v cicd-docker:/var/lib/docker ghcr.io/mrdalrymple/cicd-standalone:0.1.0`, then open port 8080 and give it your control repo's URL. See [Run in a container](docs/operations.md#run-in-a-container).

## Docker setup

Stages run in containers on this machine, so the tool needs a Docker engine. Docker Desktop is not required.

| Host | Builds | Set up with |
| --- | --- | --- |
| Windows | Linux **and** Windows stages, at the same time | `cicd setup docker` |
| Linux | Linux stages only | `scripts/setup-docker.sh`, then `cicd setup docker` to confirm |

A Linux host cannot run Windows containers. Running Windows stages from a Linux host will need Kubernetes with Windows nodes, which has not been tried yet.

**Kubernetes.** Linux stages can run as pods in a Linux cluster instead of in Docker (experimental); see [Execution backend](docs/operations.md#execution-backend).

**Windows.** Run `cicd setup docker`. It checks your machine, and if something is missing it stops and prints the exact command to run, so you can simply follow it and run `setup docker` again. In order:
1. *Linux engine, no Administrator needed:* `scripts\setup-docker-wsl.ps1` installs Docker Engine inside a WSL 2 distro and makes it reachable. WSL itself must already be installed.
2. *Windows engine, only if you build Windows stages:* use Docker Desktop if you have it, or run `scripts\setup-docker.ps1` in an Administrator PowerShell to install a Docker Engine for Windows. Setup prefers that engine when it is installed, then Docker Desktop.
3. `cicd setup docker` creates the Docker contexts that are missing and saves your settings.

If Docker already works on your machine, there is nothing to install: the tool uses a Docker context that works, whatever its name.

If you build no Windows stages, use `cicd setup docker --linux-only`. The setup without Docker Desktop is new and has not been verified end to end on a clean machine.

**Linux.** Run `scripts/setup-docker.sh`. It installs and starts Docker Engine, asks before each step that needs `sudo`, and does nothing if Docker already works.

**Not sure what is installed or why a build cannot start?** Run `cicd status` (or `cicd status agent` for just this part). It only reads: it lists what was detected (Docker, Docker Desktop, the Windows engine, WSL, your Docker contexts, your saved settings), which engine a Linux or Windows build would use, and the command that fixes anything that is not ready.

**Your own engine.** Already installed Docker yourself, in a different place or with different settings than setup uses? You do not need `cicd setup docker`, and if the engine already has a Docker context, you do not need settings either: run `cicd status agent` to see what would be used. To decide it yourself, point the tool at your engine with a Docker context, one per container OS:

1. The engine must be on this machine (a Unix socket, a Windows named pipe, or `tcp://127.0.0.1`/`localhost`), because stage files are mounted from this machine. Remote engines are rejected.
2. Create a context for it and check that it reports the OS you expect:

   ```text
   docker context create my-linux --docker "host=tcp://127.0.0.1:2375"
   docker --context my-linux info --format "{{.OSType}}"
   ```

3. Name the contexts in `<workspace>/config.yaml`, or set `CICD_DOCKER_LINUX_CONTEXT` and `CICD_DOCKER_WINDOWS_CONTEXT`. Omit an OS you do not build:

   ```yaml
   docker:
     contexts:
       linux: my-linux
       windows: my-windows
   ```

4. If your Linux engine runs inside a WSL distro, you can also set `docker.wsl_distro: <distro name>`. Without it, the tool finds the distro itself, and starts it when a build needs it. It keeps that distro running while a worker runs, which uses memory even when nothing is building.

5. Optional: if your engine runs as a service, name it so the tool can start it when it is stopped. Name one per container OS: the Windows service, or the systemd unit (on Linux, or inside the WSL distro):

   ```yaml
   docker:
     services:
       linux: my-docker-unit
       windows: my-windows-engine
   ```

   A name is only ever used for its own OS. Without one, the tool starts only the services it knows (`docker`, or the one setup installs); otherwise it reports the engine unavailable and tells you what to start. On Windows, starting a service needs an Administrator terminal, so that is where the tool's attempt may fail.

Run `cicd status agent` to confirm the tool sees your engines. `cicd setup docker` keeps contexts that you named here. With no contexts configured at all, the tool probes your Docker contexts and uses one that runs the OS a stage needs: your current context if it does, otherwise the first by name. See [Docker contexts](docs/operations.md#docker-contexts) for details.

If Docker is not ready when the tool runs, the console says which engine is missing and prints the command that fixes it. The worker then waits and claims no builds until Docker is ready.

## Pipelines

A target repository defines its build in `.cicd/pipeline.yaml`. The format is still provisional; see the [pipeline example](examples.md). Before a build is queued, the tool checks that the commit has a valid pipeline and that the referenced Dockerfiles and contexts exist.

Stage images are built once, reused until the Dockerfile changes, and named so you can find them in `docker image ls`, for example `cicd/owner/repository/linux:latest-linux-amd64`. To use your own registry path or Docker Hub, or to rename an image, see [Image names](docs/operations.md#image-names).

## Building again

A commit is not built twice with the same inputs (the commit, its version and the exact packages it consumes):

- **It succeeded:** a new trigger reuses that build's packages and finishes at once.
- **Its own steps failed** (a compile error, a failing test, a missing output): a new trigger records the same failure again without running anything, because nothing has changed. Fix the code and push, or change a dependency.
- **The tool or its infrastructure failed** (Docker, an image pull, copying files, the package store), or a step was killed (out of memory): a new trigger builds again as usual.

Every failed build says which of these it was, in the UI and in `cicd run` and `cicd runs`, and which stage, step and exit status failed.

If the failure did not come from the code, for example a flaky test, a download during the build, or a server the build depends on, build it again with a reason:

```text
cicd run https://github.com/owner/repository <commit> --rebuild "flaky test in the parser suite"
```

In the UI, use **Build again anyway** on the commit. The reason is required and kept with the build. When such a rebuild passes, the earlier failure is marked **passed on retry**: proof that the step depends on something outside its inputs. That record, with the step, its output and the reasons people gave, is the data to make builds depend less on the outside world. See [Reused builds and repeated failures](docs/operations.md#reused-builds-and-repeated-failures).

## More detail

- [Packages](docs/operations.md#packages): build one repository on another's output
- [Operations guide](docs/operations.md): `serve` components, webhooks and polling, the build queue, Docker contexts, data cleanup and retention, who owns which setting, and the Status dashboard
- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Implementation status](docs/implementation-status.md)
- [Guidance for coding agents](AGENTS.md)
