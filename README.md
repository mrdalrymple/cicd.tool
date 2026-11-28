# CI/CD

A small, Git-focused CI/CD tool: describe build stages in your repository, then run them locally in isolated Docker containers. Use it to keep build definitions reviewable in Git while making stage dependencies, file transfers, and outputs explicit instead of relying on one shared workspace. The tool records each run and stores outputs outside the checkout.

## Get started

You need Go to build from this source checkout, Git, and Docker with a reachable daemon. On Windows, build the executable with:

```text
.\build.bat
```

PowerShell users can run `.\build.ps1`; on Linux or macOS, use `go build -o cicd ./cmd/cicd`. Add a Git repository and build a full commit SHA:

```text
.\cicd.exe repo add C:\cicd-data https://github.com/owner/repository
.\cicd.exe run C:\cicd-data https://github.com/owner/repository <full-commit-sha>
.\cicd.exe runs C:\cicd-data
```

On Linux or macOS, replace `.\cicd.exe` with `./cicd` and use a workspace path such as `$HOME/cicd-data`.

## Develop locally on Windows

Run `.\dev.bat` to execute the current source with `go run`. It uses `.\.dev\platform` as the local control-repo checkout and `.\.dev\workspace` as a persistent workspace. First launch creates the control repo if needed and saves its path in `.dev\workspace\config.yaml`; the workspace also holds `cicd.db` and `artifacts\`. Subsequent launches reuse those settings. These folders and the built `cicd.exe` are local and Git-ignored.

This command initializes the local workspace and prints its locations. Start the loopback web UI and JSON API with `.\cicd.exe serve C:\cicd-data` (use a listen address as the optional second argument). To exercise the build flow from the CLI, use the commands shown above.

The first build expects `.cicd/pipeline.yaml` in the target repository. Its format is still provisional; see the [pipeline example](examples.md). Repository branches and commits are read through Git and cached as local mirrors under the workspace's `repositories` directory. Public repositories need no credentials; for private repositories, configure Git's credential helper or another supported Git credential mechanism.

## What it does

The local CLI discovers repository branches and their head commits through Git, starts manual builds, accepts signed GitHub push webhooks, and shows run/stage results. Each stage gets its own source copy and container; only declared outputs are transferred to dependent stages. Stage outputs and selected artifacts are kept under the workspace's `artifacts` directory.

To receive webhooks, run `cicd.exe webhook C:\cicd-data`, set `CICD_WEBHOOK_SECRET`, and expose the printed `/github/webhook` address to GitHub through your network or a reverse proxy. The default listener is loopback-only.

The local UI/API and build queue run on the loopback address by default. Docker stages remain Linux-oriented unless a compatible platform/backend is configured. Kubernetes, Windows physical-worker dispatch, hosted operation, and remote authentication are not yet implemented execution backends.

## More detail

- [Architecture and delivery plan](docs/architecture.md)
- [Requirements and open decisions](requirements.md)
- [Provisional pipeline example](examples.md)
- [Guidance for coding agents](agents.md)
