# CI/CD

A small, Git-focused CI/CD tool: describe build stages in your repository, then run them locally in isolated Docker containers. Use it to keep build definitions reviewable in Git while making stage dependencies, file transfers, and outputs explicit instead of relying on one shared workspace. The tool records each run and stores outputs outside the checkout.

## Get started

You need Go to build from this source checkout, Git, and Docker with a reachable daemon. If Docker is installed but stopped, the tool makes one best-effort attempt to start Docker Desktop on Windows or macOS, or Docker Desktop/the Docker service on Linux. If it cannot start, it reports platform-specific recovery steps and waits without taking build jobs until Docker is ready. On Windows, build the executable with:

```text
.\build.bat
```

PowerShell users can run `.\build.ps1`; on Linux or macOS, use `go build -o cicd ./cmd/cicd`. Initialize the workspace and select a control repo, then add a Git repository and build a full commit SHA:

```text
.\.dev\bin\cicd.exe C:\cicd-data
.\.dev\bin\cicd.exe repo add C:\cicd-data https://github.com/owner/repository
.\.dev\bin\cicd.exe run C:\cicd-data https://github.com/owner/repository <full-commit-sha>
.\.dev\bin\cicd.exe runs C:\cicd-data
```

On Linux or macOS, replace `.\cicd.exe` with `./cicd` and use a workspace path such as `$HOME/cicd-data`.

## Develop locally on Windows

Run `.\build.bat` (or `.\build.ps1`) to build `.dev\bin\cicd.exe`. Use `.\dev.ps1` to run it with `CICD_WORKSPACE` set to `.dev\workspace` and `CICD_CONTROL_REPO` set to `.dev\platform`; it launches the executable directly. `.\dev.bat` starts the executable in a separate console window.

For example, start the user UI and administrator information dashboard together with `.\dev.ps1 serve ui info`. With no component names, `serve` starts all available components; naming one or more starts exactly those components. If no webhook secret is set, the default mode warns and skips the webhook while polling and the other components continue. All HTTP components share `--addr` (default `127.0.0.1:8080`): the main UI is at `/`, Info is at `/info/` with diagnostics at `/info/api/diagnostics`, and the webhook endpoint is `/github/webhook`. When both UIs are enabled, each page has navigation tabs between them.

Info serves its dashboard and diagnostics API by default. Use `--component api` to expose only the diagnostics API, or `--component ui --api-url https://host/api/diagnostics` to serve only the dashboard and proxy API requests. For a protected upstream, provide `--api-token-env ENV_NAME`; the named environment variable supplies the server-side bearer token, the upstream must use HTTPS, and `CICD_AUTH_TOKEN` must be set to protect the proxy. To enable webhooks in default mode, set `CICD_WEBHOOK_SECRET`; explicitly selecting `webhook` without a secret is an error. Run `.\dev.ps1` with no arguments to initialize the dev workspace and set up its control repo; starting `ui` also performs this control-repo check. If `.dev\platform` is not a Git checkout, startup asks for a remote to clone. The `.dev\` folder is local and Git-ignored. Outside the dev wrappers, set `CICD_WORKSPACE` to omit the workspace option and `CICD_CONTROL_REPO` to select the control repo; explicit command-line values take precedence.

The control repo is the source of truth. External changes are fast-forwarded into the local checkout at startup and when its GitHub push webhook arrives; configured target repositories are then refreshed into the local cache. Duplicate entries that resolve to the same remote (for example, with and without a trailing `.git`) are warned about and refreshed only once. Repositories removed from `repositories.yaml` are removed from the local repository list and polling snapshots on the next sync; build history is retained. Future cleanup should consider a grace period before purging a removed repository's remaining data, with an archive state and a UI for reviewing and deleting archived repositories. `repo add` is a development convenience: it adds the URL to `repositories.yaml`, commits the change, and pushes it to the control repo's remote. Configure Git credentials and commit identity for that checkout; failed pushes are reported and the local commit is retained.

```yaml
repositories:
  - url: https://github.com/owner/repository
```

The first build expects `.cicd/pipeline.yaml` in the target repository. Before a build is queued, the app checks that the requested commit contains valid pipeline YAML and that its Dockerfile and build context paths exist; errors are returned with the missing file or syntax problem. The format is still provisional; see the [pipeline example](examples.md). Repository branches and commits are read through Git and cached as local mirrors under the workspace's `repositories` directory. Public repositories need no credentials; for private repositories, configure Git's credential helper or another supported Git credential mechanism.

## What it does

The local CLI discovers repository branches and their head commits through Git, starts manual builds, accepts signed GitHub push webhooks or polls branch heads, and shows run/stage results. Each stage gets its own source copy and container; only declared outputs are transferred to dependent stages. Stage outputs and selected artifacts are kept under the workspace's `artifacts` directory.

Build execution runs in a worker component. Start it alone with `.\dev.bat serve worker`, or combine it with producers in one process. It claims queued jobs from the workspace SQLite database and runs their pipelines. The default is two concurrent builds; configure `build_concurrency` or pass `--worker-concurrency`.

To receive webhooks and poll in the same process, run `.\dev.bat serve poll webhook --poll-interval 1m`. Set `CICD_WEBHOOK_SECRET`, and expose the printed `/github/webhook` address to GitHub through your network or a reverse proxy. Control-repo pushes sync its local checkout and refresh configured targets; target pushes are added to the database queue. The default listener is loopback-only. For another workspace, pass `--workspace C:\cicd-data`.

If configuring webhooks is inconvenient, run `.\dev.bat serve poll` or combine polling with another component. Polling checks all registered branch heads every five minutes by default and queues builds only for changed heads; use `--poll-interval 1m` to change the interval. Repository fetches are bounded to four concurrent workers. The database queue allows up to 1,000 waiting builds by default; set `queue_size` in the workspace `config.yaml` to a different positive limit (for example, `queue_size: 5000`). This counts waiting jobs, not builds already running. If the limit is reached, webhook requests receive HTTP 503; GitHub does not automatically redeliver failed webhook deliveries, so use a larger limit or arrange delivery reconciliation if missing a webhook-triggered build is unacceptable. Polling does not advance its snapshot when enqueueing fails, so a later poll can enqueue the branch's then-current head; intermediate commits may be skipped if the branch advances meanwhile. Newly registered repositories are recorded as a baseline instead of building their existing history. Run `cicd serve --help` to see all components and options.

The worker and producers must use the same local workspace database. A worker crash leaves its claimed job leased; another worker retries it after the lease expires, so a partially executed pipeline may run again. Keep pipeline side effects safe to repeat. Pipeline failures are recorded as failed jobs and are not automatically retried.

On first startup, choose a local control-repo location. If it is not already a Git checkout, the CLI asks for its remote URL and clones it there. Set `CICD_CONTROL_REPO` to choose the location non-interactively; a remote is still required if that location is not a checkout.

The local UI/API binds to loopback by default; the build queue is stored in the workspace SQLite database. The Builds page uses searchable, scrollable columns: select a repository to reveal branches, then a branch to browse its commits. It shows 20 commits at a time (up to 100 loaded); select one to see recorded builds and their stage outcomes, timings, errors, and output hashes below. Each stage expands into container setup/image selection, inbox transfer into the running container, user build steps, and output stashing, with errors shown under the phase that failed. The URL tracks the selection with routes such as `/builds/<repository>/branches/<branch>/commits/<sha>`, so refreshing or sharing the link preserves it; browser Back and Forward navigate previous selections. If a commit has no recorded build and no queued or running job, select **Build this commit** to queue one. The UI and API reject another request for that repository and commit while a job is queued or running. Repository rows retain copy-URL and open-repository actions. Set `CICD_AUTH_TOKEN` to require a bearer token for API access.

Local Docker stages support Linux and Windows containers when a compatible engine is available. To route each OS to a named Docker context, set this in the workspace `config.yaml`:

```yaml
docker:
  contexts:
    linux: linux-engine
    windows: windows-engine
```

The equivalent environment overrides are `CICD_DOCKER_LINUX_CONTEXT` and `CICD_DOCKER_WINDOWS_CONTEXT`. If contexts are not configured, the runner probes available Docker contexts and selects a reachable engine reporting the requested OS; it errors when the match is ambiguous. It never switches Docker Desktop modes. Docker Desktop on Windows runs only one container OS at a time, so concurrent mixed-platform builds need two independently running, addressable engines (or compatible workers). The runner makes a best-effort startup attempt only for recognized local Docker endpoints; remote engines must be started by their administrator. Windows stages use PowerShell; workspace transfers use Docker copy operations so they work across separate daemon endpoints without host bind mounts. Kubernetes, Windows physical-worker dispatch, hosted database/storage integrations, and remote secret stores remain optional deployment integrations.

Build-history cleanup is an administrator CLI operation; the UI has no delete action or role-based permissions. Run `cicd runs --help` for command syntax and examples. Delete one completed run and its stored stage outputs and artifacts with `cicd runs delete [workspace] <run-id>`. Clear all completed runs with `cicd runs clear [workspace]`, which prompts for confirmation, or pass `cicd runs clear --yes [workspace]` for an intentional non-interactive cleanup. Active runs are preserved and cannot be individually deleted. The workspace defaults to `CICD_WORKSPACE`.

Operational information is available out of the box through `serve info`: it summarizes queue state, queue wait time, build start patterns, worker readiness and Docker diagnostics, and the ten most recent control-repo update events. Worker health is shared through the workspace database, so separately running worker and Info components report the same status. Instance Info shows the last heartbeat and marks workers stale if they have not checked in for 45 seconds; it reports when no worker has checked in during the last 24 hours. Polling logs each control-repo refresh and prints the local SHA and any updated SHA; when the SHA changes, the event log records both commits. We favor useful built-in views with clean reporting boundaries; future integrations (for example, exporting operational data to Splunk) can build on these without delaying current features or requiring users to assemble a monitoring stack.

## More detail

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Provisional pipeline example](examples.md)
- [Guidance for coding agents](agents.md)
