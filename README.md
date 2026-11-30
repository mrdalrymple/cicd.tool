# CI/CD

A small, Git-focused CI/CD tool: describe build stages in your repository, then run them locally in isolated Docker containers. Use it to keep build definitions reviewable in Git while making stage dependencies, file transfers, and outputs explicit instead of relying on one shared workspace. The tool records each run and stores outputs outside the checkout.

## Get started

You need Go to build from this source checkout, Git, and Docker with a reachable daemon. On Windows, build the executable with:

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

For example, start the loopback web UI and JSON API with `.\dev.ps1 serve ui`, or list repositories with `.\dev.ps1 repo list`. Run `.\dev.ps1` with no arguments to initialize the dev workspace and set up its control repo; `serve ui` also performs this control-repo check before listening. If `.dev\platform` is not a Git checkout, startup asks for a remote to clone. The `.dev\` folder is local and Git-ignored. Outside the dev wrappers, set `CICD_WORKSPACE` to omit the workspace argument and `CICD_CONTROL_REPO` to select the control repo; explicit command-line values take precedence.

The control repo is the source of truth. External changes are fast-forwarded into the local checkout at startup and when its GitHub push webhook arrives; configured target repositories are then refreshed into the local cache. `repo add` is a development convenience: it adds the URL to `repositories.yaml`, commits the change, and pushes it to the control repo's remote. Configure Git credentials and commit identity for that checkout; failed pushes are reported and the local commit is retained.

```yaml
repositories:
  - url: https://github.com/owner/repository
```

The first build expects `.cicd/pipeline.yaml` in the target repository. Its format is still provisional; see the [pipeline example](examples.md). Repository branches and commits are read through Git and cached as local mirrors under the workspace's `repositories` directory. Public repositories need no credentials; for private repositories, configure Git's credential helper or another supported Git credential mechanism.

## What it does

The local CLI discovers repository branches and their head commits through Git, starts manual builds, accepts signed GitHub push webhooks, and shows run/stage results. Each stage gets its own source copy and container; only declared outputs are transferred to dependent stages. Stage outputs and selected artifacts are kept under the workspace's `artifacts` directory.

To receive webhooks for target and control repos, run `.\dev.bat serve webhook` for the development workspace or `.\.dev\bin\cicd.exe serve webhook C:\cicd-data` for another workspace. Set `CICD_WEBHOOK_SECRET`, and expose the printed `/github/webhook` address to GitHub through your network or a reverse proxy. Control-repo pushes sync its local checkout and refresh configured targets; other repository push events trigger builds. The default listener is loopback-only. Run `cicd serve --help` to see the available server commands.

On first startup, choose a local control-repo location. If it is not already a Git checkout, the CLI asks for its remote URL and clones it there. Set `CICD_CONTROL_REPO` to choose the location non-interactively; a remote is still required if that location is not a checkout.

The local UI/API and build queue run on the loopback address by default. Set `CICD_AUTH_TOKEN` to require a bearer token for API access. Docker stages remain Linux-oriented unless a compatible platform/backend is configured. Kubernetes, Windows physical-worker dispatch, hosted database/storage integrations, and remote secret stores remain optional deployment integrations.

## More detail

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Provisional pipeline example](examples.md)
- [Guidance for coding agents](agents.md)
