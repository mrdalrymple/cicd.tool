# Operations guide

Running, serving, and administering the CI/CD tool. For the shortest path to a first build, see the [README](../README.md).

## Contents

- [Develop locally on Windows](#develop-locally-on-windows)
- [Build a folder](#build-a-folder)
- [Local mode](#local-mode)
- [Control repo](#control-repo)
- [Who owns which setting](#who-owns-which-setting)
- [Image names](#image-names)
- [Run components](#run-components)
- [Run in a container](#run-in-a-container)
- [Webhooks and polling](#webhooks-and-polling)
- [Build queue and workers](#build-queue-and-workers)
- [Web UI](#web-ui)
- [Docker contexts](#docker-contexts)
- [Packages](#packages)
- [Credentials](#credentials)
- [Signing](#signing)
- [Promotion](#promotion)
- [Data cleanup](#data-cleanup)
- [Operational information](#operational-information)
- [API reference](#api-reference)

## Develop locally on Windows

Build with `.\build.ps1` (or `.\build.bat`) to produce `.dev\bin\cicd.exe`. Two wrappers run it against a local, Git-ignored dev area under `.dev\`:

| Wrapper | Behavior |
| --- | --- |
| `.\dev.ps1 <args>` | Runs the executable directly in the current console. |
| `.\dev.bat <args>` | Starts the executable in a separate console window. |

Both run one of two setups, each with its own workspace, so neither sees the other's builds, packages or secrets:

| | Default | With `-Kubernetes` as the first argument |
| --- | --- | --- |
| Example | `.\dev.ps1 serve` | `.\dev.ps1 -Kubernetes serve` |
| Mode | [Local mode](#local-mode): Docker on this machine, nothing pushed | Stages run in a cluster, images are pushed to the registry the control repo names, and new pushes are built |
| Workspace | `.dev\local` | `.dev\kubernetes` |
| Control repo | `lab\control` as it is, with uncommitted changes | Its own clone, `.dev\control`, which only sees what is pushed |

`serve` and `run` set up the workspace the first time. To run both servers at once, give one another address, such as `--addr 127.0.0.1:8081`.

**Before the first `-Kubernetes` run**, name the cluster in `.dev\kubernetes\config.yaml` (see [Execution backend](#execution-backend)):

```yaml
kubernetes:
  context: my-cluster
  namespace: ci-builds
```

Then set the registry login in that workspace, if the control repo names one: `.\dev.ps1 -Kubernetes secret set internal/registry-push/username`, and the same for `password`. This needs the control repo's checkout: if `.dev\control` is not there yet, run `.\dev.ps1 -Kubernetes serve` first, which asks for a remote to clone. Do not edit it by hand: the app manages it, and reports a dirty or divergent checkout rather than overwriting it.

Outside the dev wrappers, set `CICD_WORKSPACE` to omit the workspace argument and `CICD_CONTROL_REPO` to select the control repo. Explicit command-line values take precedence.

## Build a folder

`cicd build [folder]` builds the Git repository that you are in, or that the folder is in, with this machine's Docker. It needs no control repo, server or workspace. Use `cicd run` instead to build a commit of a repository that a control repo lists.

```text
cicd build                          # the repository you are in
cicd build ../service --stage test  # one stage, and the stages it needs
cicd build -f ci/nightly.yaml       # another pipeline file
cicd build -o out                   # also copy the packages and outputs to a folder
cicd build --ask                    # type in the credentials that stages need
cicd build -q                       # show steps' output only when a stage fails
cicd build list                     # recent builds of this repository
cicd build clean                    # remove them
```

**What is built.** Your files as they are, with uncommitted changes and new files, but without those that Git ignores. The stages get a copy, so your folder does not change. The repository needs at least one commit. Nested repositories and submodules are left out. On Windows, files keep the line endings that they have in your folder.

**Images.** As on a server, an image is built again only when its Dockerfile changes, because the Dockerfile describes the tools and your files are mounted when a stage runs. So if a Dockerfile copies one of your files with `COPY` and you change that file, the image keeps the old one. Change the Dockerfile as well, or run `cicd build clean`.

**The pipeline** is `.cicd/pipeline.yaml` in the folder or its nearest parent, up to the top of the repository. Paths in it count from the top of the repository, also with `-f`.

**What is skipped.** Some stages cannot run here: signing stages, because certificates are defined in a control repo; stages for a platform that no Docker engine on this machine has; and stages with a missing credential. They and the stages that need them are skipped with the reason, and a package that needs one is not made. The build still succeeds if everything else did. It fails if no stage can run.

**Packages** stay on this machine, where other repositories can use them: build the library first, then the application. A package that was never built here stops the build before any stage runs. The version is that of the commit that your files are based on, or `<version>.0` if you changed the version file, and the full version ends in `.local`. Each build moves the version to what it made, so `1.4.2.7` is always your latest build of it. A package belongs to the repository that made it first, which is known by its remote or else its folder. If you add or change the remote later, the next build says how to take its packages over.

**Credentials.** A stage that asks for `team/npm-token` gets it from `CICD_CRED_TEAM_NPM_TOKEN`, or for a login from that name with `_USERNAME` and `_PASSWORD` after it. Otherwise it gets the value that `--ask` saved. `--ask` asks for everything the stages need before they start, and Enter keeps a saved value. Values are encrypted and belong to one repository. They are not saved in a folder from which Git could commit them; the error then says what to add to `.gitignore`. A stage always receives a credential under its default variable name (`NPM_TOKEN` here). If your control repo sets another name with `env`, `build` does not know it.

**Where things are kept.** In one folder for all your repositories: `%LOCALAPPDATA%\cicd` on Windows, `~/Library/Application Support/cicd` on macOS, and `$XDG_DATA_HOME/cicd` or `~/.local/share/cicd` on Linux. `-w` or `CICD_BUILD_WORKSPACE` names another one. `CICD_WORKSPACE` is not used, and the workspace of a control repo is refused. Each build's log is `artifacts/<run>/build.log`, and its path is the last thing the build prints. Docker contexts can be set in `config.yaml` there, as in [Docker contexts](#docker-contexts).

**Cleanup.** The newest 10 builds of each repository are kept. After a build, older ones are removed with their logs and outputs, as are packages that no version points to and no kept build used, and stage images that no build used for 30 days (`docker.unused_image_days`). With a version file, each commit has a version of its own, which keeps its package until `build clean`. `cicd build clean` removes everything of this repository after asking, except saved credentials, which need `--credentials` (or `--creds`). `--all` does it for all repositories, and `--yes` does not ask.

**Stopping.** Ctrl+C, or closing the terminal, stops the build and removes its container. If the command is killed, its container goes on until its step ends; remove it with `docker rm -f`. The next build cleans up the rest.

`-o` takes a new or empty folder, or one that an earlier build filled, in which it replaces `packages` and `stages`. It puts a `.gitignore` there, so the results are neither committed nor part of the next build. A build that fails leaves the folder as it was.

## Local mode

Run any control repo on your own machine, whatever it says about shared resources:

```text
cicd -w C:\cicd-local serve --local --control-repo C:\src\control
cicd -w C:\cicd-local serve     # from then on
```

- **Stages** run in this machine's Docker, also when `execution_backend` says otherwise.
- **Nothing is written to shared systems:** images are not pushed.
- **Image names** leave out the registry host of `images.prefix`: with `registry.example.com/ci`, images are named `ci/...` here.
- **What a pipeline does itself is not limited:** a stage whose own steps upload or deploy something still does so, if it has the secrets for it.
- **The control repo** can be a folder (`--control-repo`), which is used as it is, so you can try a change before you commit it. A repository you add there is listed after the next [regular check](#webhooks-and-polling) or a restart. With `--control-repo-url` it is cloned and synced as usual.
- **New pushes** are not built; build from the UI or with `run`. `serve --auto-build` builds them. Release tags release nothing, but `promote` works.
- **Secrets** are your own: the server starts without them, and a stage that needs one fails and names it. Set it with `secret set`. Git uses your own login when `internal_credentials.git_read` has no value here.
- **Remembered:** a new workspace saves `local: true`, so only the first command needs `--local`. On a workspace that is not local, `--local` applies to that command and saves nothing. `CICD_LOCAL` does the same as the flag, and `--local=false` turns the mode off for one command.
- **Your Linux engine in WSL is remembered:** a new local workspace needs no Docker settings, even when WSL has stopped the engine. The first build that needs it finds and starts it, and the workspace saves `docker.contexts.linux` and `docker.wsl_distro`, so that later starts need not look again.
- **Not together with shared stores:** `database_url`, or a `package_store` outside the workspace, is an error.

Base registries and the image proxy still apply. If this machine cannot reach them, ignore them in `config.yaml`:

```yaml
ignore_control_repo: [images.base_registries, images.proxy]
```

Every page shows a "Local" label, and the Status page lists what the mode does.

## Control repo

The control repo is the source of truth. It lists the repositories to build:

```yaml
repositories:
  - url: https://github.com/owner/repository
```

- **Sync:** external changes are fast-forwarded into the local checkout when `serve` starts, before each `run`, and when its GitHub push webhook arrives. That only updates the list of repositories; each is fetched when it is [checked](#webhooks-and-polling), built, or opened for the first time in the web UI.
- **Duplicates:** entries that resolve to the same remote (for example, with and without a trailing `.git`) produce a warning and are checked once.
- **Full example:** [`examples/repositories.yaml`](examples/repositories.yaml) shows every setting the file supports.
- **Removal:** repositories removed from `repositories.yaml` leave the local repository list and polling snapshots on the next sync. Build history is retained. A future cleanup could add a grace period, an archive state, and a UI for reviewing and deleting archived repositories.
- **Adding a repository:** change `repositories.yaml` and push it. That is the only way: no command does it, and the app never changes the control repo. `run` refuses a repository that is not listed, and says what to add.
- **First start:** `serve` and `run` set up a new workspace themselves. Name the control repo's checkout with `--control-repo` or `CICD_CONTROL_REPO`; when it is not a Git checkout, they ask for its remote URL on the terminal and clone it there. The path is saved when `config.yaml` names no control repo yet; after that, another one given as a flag or in the environment is for that command only.
- **By URL:** set `control_repo_url` in `config.yaml`, `CICD_CONTROL_REPO_URL`, or `--control-repo-url` (on `serve` and `run`, which also take `--control-repo` for a path). With no `control_repo` path, the checkout is `<workspace>/control`; with both, the URL is cloned into that path. Precedence is flag, then environment, then `config.yaml`. A flag or environment URL that differs from the saved one is used, with a warning naming both on every start, and the saved one is left as it is.
- **Setup in the browser:** `serve` with no control repo path or URL, and with the `ui` component, serves only a setup page. Builds, Packages and the API answer "not configured"; the Status tab and `/healthz` keep working, and the worker, polling, webhook and maintenance wait. The log prints a one-time setup code. Paste the control repo's Git URL (https, ssh, git or `git@host:path`; no local paths and no credentials in the URL) and the code (or the `CICD_AUTH_TOKEN` value). The server clones it, checks that `repositories.yaml` reads, saves the URL to `config.yaml`, and starts everything else without a restart. A clone that fails shows Git's error on the page and saves nothing. The page is for first-time setup only: change the repository later through the flag, the environment or `config.yaml`. Without the `ui` component, `serve` stops with an error saying what to set.
- **A different URL:** when the checkout's `origin` is not the configured URL, it is replaced with a fresh clone if it has no uncommitted changes and no unpushed commits, with a warning; otherwise startup stops with an error naming the path. A non-empty directory that is not a checkout is never touched. Only public repositories can be cloned by URL without further setup; for a private one, give Git credentials through a credential helper or a mounted Git configuration.
- **Source links:** the web UI links to commits, to files and to the changes between two commits on the hosting service. The links start with the repository's own address and go on as on GitHub: `/commit/{sha}`, `/blob/{sha}/{file}#L{line}` and `/compare/{from}...{to}`. That is a guess for other hosts. If the links do not work on yours, define its URLs in `repositories.yaml`; what you leave out keeps the default:

```yaml
source_links:
  - host: git.example.com   # host name only, without scheme or port
    commit: "https://git.example.com/{path}/-/commit/{sha}"
    file: "https://git.example.com/{path}/-/blob/{sha}/{file}#L{line}"
    diff: "https://git.example.com/{path}/-/compare/{from}...{to}"
```

`{path}` is the repository's path on the host without `.git`. `commit` needs `{sha}`, `file` needs `{sha}` and `{file}`, and `diff` needs `{from}` and `{to}`. For a repository with an SSH address, the default assumes a web server with HTTPS on the same host. A repository without a host, such as a local path, gets no links. If `repositories.yaml` cannot be read, builds are still shown, without links and with the reason.

A target repository defines its build in `.cicd/pipeline.yaml` (see the [pipeline example](../examples.md); the format is still provisional). Before a build is queued, the app checks that the requested commit contains valid pipeline YAML and that its Dockerfile and build-context paths exist, and reports the missing file or syntax problem. Branches and commits are read through Git and cached as mirrors under the workspace's `repositories` directory. Public repositories need no credentials; for private ones, configure Git's credential helper or another supported Git credential mechanism.

## Who owns which setting

Settings come from two places with different owners (the rules are "Settings ownership" in [requirements.md](../requirements.md)):

- **The deployment**: flags, environment variables and `<workspace>/config.yaml`, owned by whoever runs the server and its database. It decides what uses the server's resources and how long data is kept. Keep this file in the repository that stands up the server (Helm values, compose file, infrastructure repo), so a new deployment can be recreated from it.
- **The control repo**: repositories, pipelines, credentials, images and package format, owned by the CI administrators.

Where both can set something, the control repo can only narrow the deployment's value: a shorter retention, a lower limit, a feature switched off. A wider control-repo value is ignored and logged as a warning, because one control repo may serve deployments with different limits. A deployment can ignore the control repo for a setting altogether:

```yaml
# config.yaml
ignore_control_repo: [reliability, package_storage.max_conversions]
```

The same list takes `images.base_registries` and `images.proxy`, for a machine that cannot reach them.

`serve` logs each of these settings at startup with its value and source (`default`, `config.yaml` or `control repo`):

```text
[settings] package_storage.max_conversions: 2 (default)
```

A command that prints all effective deployment settings as YAML, to commit beside the deployment, is planned and not built.

## Image names

Each stage's image is named after its repository and Dockerfile, so you can find it in `docker image ls`. With no configuration, `Dockerfile.linux` in `github.com/owner/repo` for `linux/amd64` becomes:

```text
cicd/owner/repo/linux:linux-amd64-6f02c1e39a12    the image a build reuses
cicd/owner/repo/linux:latest-linux-amd64          what the default branch uses now
```

The last part of the path is the Dockerfile's path without the word "Dockerfile" (`docker/gcc/Dockerfile` is `docker-gcc`; a plain `Dockerfile` is `dockerfile`). Without a `platform`, the tags are the hash alone and `latest`.

**What goes in the image:** the Dockerfile describes what a build needs, such as compilers and tools, not the source being built. The checked-out commit is mounted into the container when the stage runs, so source changes need no new image. An image is rebuilt only when the Dockerfile's contents, the platform or one of its [build arguments](#registries-and-build-arguments) change, and repositories never share images.

### Settings

All are optional.

| To | Set | Where |
| --- | --- | --- |
| Put images under your registry or team path | `images.prefix` | `repositories.yaml` |
| Fit a registry that limits path depth or repository count | `images.layout` | `repositories.yaml` |
| Rename one repository's part, for a clearer name or to separate two with the same `owner/repo` | `image_path` | its entry in `repositories.yaml` |
| Name an image for its purpose, such as `toolchain` | `container.name` | a stage in `.cicd/pipeline.yaml` |
| Pull base images through your own registry | `images.base_registries` | `repositories.yaml` |
| Give Dockerfiles other values | `images.build_args` | `repositories.yaml` |
| Build images behind a proxy | `images.proxy` | `repositories.yaml` |

```yaml
# repositories.yaml in the control repo
images:
  prefix: ghcr.io/acme/ci
repositories:
  - url: https://github.com/owner/repo
    image_path: tools/greet
```

Images stay in the local Docker engine unless the control repo asks for them to be pushed, which a Kubernetes cluster needs because its nodes pull from a registry. The destination is the registry host that `images.prefix` starts with; there is no default, and a prefix without a host is an error when pushing is on (write Docker Hub as `docker.io/<namespace>`):

```yaml
images:
  prefix: registry.example.com/acme/ci
  push:
    store: internal             # optional with credential: a basic credential in an internal store;
    credential: registry-push   # omit both for a registry that needs no login
credential_stores:
  internal:
    type: builtin
    use: internal
    credentials:
      registry-push: {type: basic}   # then: secret set internal/registry-push/username and .../password
```

Each build pushes the stage image, and the `latest-<os>-<arch>` tag when a default-branch build moves it. A push failure fails the stage. The login is written to a private temporary Docker config directory for the one push and deleted, so it never reaches `~/.docker/config.json`, a command line or the build log. With no `store` and `credential`, the push uses whatever `docker login` the host already has. For a local test registry, `docker run -d -p 5000:5000 registry:2` with `prefix: localhost:5000/ci` and `push: {}` works for the Docker backend. A Kubernetes cluster must also be able to reach the registry, which is a cluster setting this tool does not change.

```yaml
# .cicd/pipeline.yaml in the target repo
stages:
  build:
    container:
      dockerfile: Dockerfile.linux
      platform: linux/amd64
      name: toolchain
```

Together these give `ghcr.io/acme/ci/tools/greet/toolchain:linux-amd64-6f02c1e39a12`. Stages with different Dockerfiles on one platform must have different names.

### Layouts

| `layout` | Use it when | `prefix` is | Image |
| --- | --- | --- | --- |
| `nested` | the registry allows nested paths (the default, except for Docker Hub) | the start of the path | `<prefix>/owner/repo/linux:linux-amd64-<hash>` |
| `flat` | it allows one level under your namespace (the default for Docker Hub) | the start of the path | `<prefix>/owner_repo_linux:linux-amd64-<hash>` |
| `single` | you want every image in one repository, such as your only private one on Docker Hub | that repository | `<prefix>:owner_repo_linux-linux-amd64-<hash>` |

- **Docker Hub:** use `prefix: docker.io/<namespace>`, or `prefix: docker.io/<namespace>/<repository>` with `layout: single`. Always write `docker.io/`; without it the layout defaults to `nested`, which Hub does not accept. Local listings omit it.
- **Separators:** `flat` and `single` use `_` between parts. A `_` in a repository or Dockerfile name is written `-`, and `image_path` and `container.name` must not contain `_` or `--`.
- **Changing** `prefix`, `layout`, or a name renames images, so each is built once more.

Without `images.push`, a host in `prefix` only affects the name, and images stay in the local Docker engine. [Local mode](#local-mode) leaves the host out of the name. Before pushing any to Docker Hub, check your account's default repository privacy.

`cicd run` and the build worker need the control repo configured in order to name images.

### Registries and build arguments

The control repo can give values to Dockerfiles, for example the address of an internal registry that caches public images. A Dockerfile opts in by declaring an `ARG` with the same name. One that does not is built as before.

```yaml
# repositories.yaml in the control repo
images:
  base_registries:
    BASE_REGISTRY: registry.example.com/docker-hub
    MCR_BASE_REGISTRY: registry.example.com/mcr
  build_args:
    PIP_INDEX_URL: https://registry.example.com/pypi/simple
```

```dockerfile
# In a target repo. Docker Hub images: empty by default.
ARG BASE_REGISTRY=
FROM ${BASE_REGISTRY}library/python:3.13
ARG PIP_INDEX_URL=https://pypi.org/simple
RUN pip install --index-url "$PIP_INDEX_URL" build
```

```dockerfile
# Images from another registry: that registry is the default, with the slash.
ARG MCR_BASE_REGISTRY=mcr.microsoft.com/
FROM ${MCR_BASE_REGISTRY}windows/servercore:ltsc2022
```

`BASE_REGISTRY` and `MCR_BASE_REGISTRY` are the names we suggest; you may use any others. Without a value from the control repo, or in a plain `docker build`, the default in the Dockerfile applies.

| | `base_registries` | `build_args` |
| --- | --- | --- |
| For | where base images come from | anything else a Dockerfile needs |
| Given to an `ARG` | before the first `FROM` | anywhere in the Dockerfile |
| The value | a registry address without `https://`; a slash is added at the end | passed exactly as written |
| When it changes | nothing is rebuilt; the next image build uses the new address | images whose Dockerfile declares it are rebuilt the next time a build needs them, and a signer that declares it signs again |

- **A registry in `build_args` works too,** if you want images to be rebuilt when it changes. Write the slash at the end yourself. One name cannot be in both sections.
- **Never put a secret here.** Build arguments are in Git, in the build log and in the image's history.
- **Check that they are used:** the container setup log of a stage that builds its image lists each value it was given. A Dockerfile that does not declare the argument still pulls from the public registry, without a warning.
- **Write `library/` for Docker Hub's official images,** as above. Some caches need it, and Docker Hub accepts it.
- **Logins:** a registry that needs a login to pull uses the `docker login` of the machine that builds the images. The credential of `images.push` is not used for it.
- **Signers** built from the control repo get the same values. A signer image pinned by digest has no Dockerfile, so write the full address there.
- **For a proxy,** use `images.proxy` below, which needs no `ARG`.

### Build images behind a proxy

Set the proxy in the control repo. Target repos and their Dockerfiles need no change:

```yaml
# repositories.yaml in the control repo
images:
  proxy:
    http: http://proxy.example.com:3128
    https: http://proxy.example.com:3128
    no_proxy: [localhost, 127.0.0.1, .example.com]
```

Every image build, signers included, then has `HTTP_PROXY`, `HTTPS_PROXY` and `NO_PROXY` set in its `RUN` steps, in upper and lower case. All three settings are optional. The container setup log lists them.

- **Only image builds get it.** The containers that run stages do not.
- **Base images are not covered.** The Docker engine pulls them itself, so give the engine its own proxy, or use `base_registries` with a registry it can reach directly.
- **Changing it rebuilds nothing.** The next image build uses the new proxy.
- **No user name or password:** an address that has one is rejected. Proxies that need a login are not supported.
- **Do not use `localhost` as the proxy's address:** in a build, that is the build container itself.
- **Do not declare `ARG HTTP_PROXY`** in a Dockerfile: Docker does not need it, and then records the address in the image's history.
- **Some programs ignore these variables,** such as `Invoke-WebRequest` in Windows PowerShell 5.1. Configure those in the Dockerfile.
- **The build machine's own Docker configuration** (`proxies` in `~/.docker/config.json`) still applies to variables not set here.

## Run components

`cicd serve` runs a set of components in one process:

| Component | Purpose |
| --- | --- |
| `ui` | The Builds web UI and its API. |
| `packages` | The Packages pages, their API, and downloads. |
| `status` | The Status page (`/status`): how the server is doing. The Activity page (`/activity`): what it is doing. And their APIs (`/api/status`, `/api/activity`). |
| `webhook` | GitHub push webhook listener. |
| `poll` | Checks the registered repositories for changes regularly. `webhook` does so too, less often. |
| `worker` | Claims queued jobs and runs pipelines. |
| `maintenance` | Cleans up data past its retention at start and every `maintenance.interval` (see [Data cleanup](#data-cleanup)). |

With no component names, `serve` starts everything available. Naming one or more starts exactly those, for example `.\dev.ps1 serve ui packages status`. Run `cicd serve --help` for every option.

- **Addresses:** all HTTP components share `--addr` (default `127.0.0.1:8080`). The UI is at `/`, packages at `/packages` and `/api/packages`, the Status page at `/status` (its API at `/api/status`), the Activity page at `/activity` (its API at `/api/activity`), the Reliability tab at `/reliability` (served by `ui`), and the webhook at `/github/webhook`. When both UIs run, each page has tabs linking to the other.
- **Packages on its own:** the other components' pages link to `/packages`, so name `packages` along with `ui` (`serve ui packages`) unless a proxy sends `/packages` and `/api/packages` to another process. `ui` alone answers 404 there.
- **A separate packages pod:** run `serve packages --addr 0.0.0.0:8080`, with `CICD_CONTROL_REPO` and the same workspace as the other processes, and probe `/healthz`. Listening beyond loopback publishes every package to whoever can reach it, so put it behind a proxy that provides TLS and authentication; if `CICD_AUTH_TOKEN` is set, the proxy and the probe must send it as a bearer token. It currently has to be on the same machine or node, sharing the workspace volume: the database is SQLite, which must not be shared over a network. It reads the control repo when it starts, so restart it after changing `package_storage` unless it shares the checkout. Set `package_storage.max_conversions` in its `config.yaml` for a pod with its own CPU limit if a quarter of it is too few.
- **Status variants:** `status` serves its page and API by default. `--status-surface api` serves only the API. `--status-surface page --status-api-url https://host/api/status` serves only the pages and proxies their API requests to that server. On its own, `status` also answers `/healthz`.
- **Protected upstream:** give `--status-api-token-env ENV_NAME`; the named environment variable supplies the server-side bearer token. The upstream must use HTTPS, and `CICD_AUTH_TOKEN` must be set to protect the proxy.
- **Webhook secret:** name the secret under `internal_credentials.webhook_secret` in the control repo (see Credentials) to enable webhooks in the default mode. Without it the default mode warns and skips the webhook while everything else continues. Naming `webhook` explicitly without a secret is an error.
- **Workspace:** pass `--workspace C:\cicd-data` to use a workspace other than `CICD_WORKSPACE`.

## Run in a container

The **standalone image** runs the whole server in one container: every `serve` component, the build worker, and a Docker engine of its own that runs the build stages. It suits a small project that wants a single container (on Kubernetes, one pod with one container). It is published to GitHub Container Registry as `ghcr.io/mrdalrymple/cicd-standalone` for `linux/amd64`.

- **It must run privileged.** The engine inside the container needs it (`--privileged`, or `securityContext.privileged: true`). Everything in the container runs as root, so a privileged container is as powerful as root on the host: run it only on a host or node you trust with the builds it runs.
- **Linux stages only.** A pipeline with a Windows stage fails with a message saying so.
- **Two volumes:** `/workspace` holds the database, packages, artifacts, credentials and the control repo checkout; `/var/lib/docker` holds the inner engine's images and build cache. Without the second one, every restart pulls and builds stage images again.
- **Port 8080, no login.** The server listens on `0.0.0.0:8080` and has no login of its own. Without `CICD_AUTH_TOKEN`, anyone who reaches the port can use it. With the token set, every request except the Status and Activity pages (pages, the setup page, assets and `/healthz` included) needs an `Authorization: Bearer` header, which a browser does not send by itself. Either way, put the container behind a proxy that provides TLS and authentication (and, with the token, adds the header) before exposing it. The image's health check calls `/healthz` and sends the token when one is set.
- **The control repo:** set `CICD_CONTROL_REPO_URL`, or start without it and open the server in a browser: the setup page asks for the URL and the setup code printed in the log (`docker logs` or `kubectl logs`). See [Control repo](#control-repo). Only public repositories work without further setup; for private ones, mount Git credentials (for example a `.git-credentials` file and a `.gitconfig` that names the `store` helper, under `/root`; not yet tried).
- **Stopping:** `docker stop` and pod termination stop the server cleanly; see [Stopping and upgrading](#stopping-and-upgrading) for what happens to running builds. If the server or the engine exits, the container exits (non-zero if the engine died), so the restart policy brings both back.

```text
docker run -d --name cicd --privileged --restart unless-stopped \
  -p 8080:8080 \
  -v cicd-workspace:/workspace -v cicd-docker:/var/lib/docker \
  -e CICD_CONTROL_REPO_URL=https://github.com/owner/control.git \
  ghcr.io/mrdalrymple/cicd-standalone:0.1.0
```

On Kubernetes, one Deployment with one replica (the database is SQLite, so never more than one), and a claim for each volume. [`examples/kubernetes/standalone.yaml`](examples/kubernetes/standalone.yaml) is a ready-to-apply version that adds a Service and the token settings. It was tried on a single-node minikube cluster (Kubernetes v1.37, containerd, 2026-12-26): the setup page through the Service, setup with a public control repo, a restart keeping the setup, and the token variant with its exec probe. Not tried: an Ingress, a multi-node cluster, and a cluster that pulls the image itself (the test cluster's DNS failed, so the image was loaded into the node). In short:

```yaml
apiVersion: apps/v1
kind: Deployment
metadata:
  name: cicd
spec:
  replicas: 1
  strategy:
    type: Recreate        # the old pod must release the volumes first
  selector:
    matchLabels: { app: cicd }
  template:
    metadata:
      labels: { app: cicd }
    spec:
      containers:
        - name: cicd
          image: ghcr.io/mrdalrymple/cicd-standalone:0.1.0
          securityContext:
            privileged: true
          env:
            - name: CICD_CONTROL_REPO_URL
              value: https://github.com/owner/control.git
          ports:
            - containerPort: 8080
          readinessProbe:
            httpGet: { path: /healthz, port: 8080 }
          volumeMounts:
            - { name: workspace, mountPath: /workspace }
            - { name: docker, mountPath: /var/lib/docker }
      volumes:
        - name: workspace
          persistentVolumeClaim: { claimName: cicd-workspace }
        - name: docker
          persistentVolumeClaim: { claimName: cicd-docker }
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: cicd-workspace
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests: { storage: 10Gi }
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: cicd-docker
spec:
  accessModes: [ReadWriteOnce]
  resources:
    requests: { storage: 50Gi }
```

Add a Service and an Ingress (or another proxy) with TLS and authentication in front of port 8080. With `CICD_AUTH_TOKEN` set, the probe must send it, so use an `exec` probe like the image's own health check instead.

To share one hostname between several applications, serve this one under a path: set `CICD_BASE_URL` (or `base_url` in the workspace `config.yaml`) to the address users open, such as `http://home.internal:8080/cicd`, and route `/cicd` to the server. Every link on the pages then starts with `/cicd`. The proxy may pass the path on or remove it; `/healthz` and the other paths also keep answering at the root, so probes do not change.

### Image tags

Each push to `main` builds the image with the version in the [`VERSION`](../VERSION) file and publishes three tags (when pushes arrive faster than builds finish, a waiting run is replaced by the newer one, so a commit in between can be skipped):

| Tag | Moves? | Use |
| --- | --- | --- |
| `0.1.0` | Yes: every build of that version replaces it | The newest build of a version |
| `0.1.0-a1b2c3d` | Never | One particular commit (the short SHA) |
| `latest` | Yes | The newest build |

Only the digest (`ghcr.io/mrdalrymple/cicd-standalone@sha256:…`) pins an image exactly. Each image carries the OCI labels `org.opencontainers.image.version`, `.revision` (the full commit), `.created` and `.source`, so `docker inspect` shows where it came from, and `cicd version` inside it prints the same.

`linux/arm64` is built only by a manual run of the **standalone image** workflow with **build_arm64** ticked, from `main`. The next push to `main` replaces `0.1.0` and `latest` with an amd64-only image again, so on arm64 pin the `0.1.0-<sha>` tag of that manual run. Pull requests build the image without publishing it.

**For maintainers:** the first publish (2026-12-26) created the package as public, matching the public repository. If a fork or a private repository publishes it as private, anonymous pulls fail with "denied"; change it under the package's **Package settings** → **Danger Zone** → **Change visibility** on GitHub.

To build it yourself, from the repository root:

```text
docker build -f docker/standalone/Dockerfile --build-arg VERSION=0.1.0 -t cicd-standalone .
```

### Updating

The server does not update itself: what runs it decides which version runs. Restarting it for an update is safe at any time (see [Stopping and upgrading](#stopping-and-upgrading)). Choose a strategy:

| Strategy | How | Suits |
| --- | --- | --- |
| None (pinned) | Set a `<version>-<sha7>` tag and change it to update | Choosing when to update, with the running version recorded in Git |
| Restart by hand | Set `latest` with `imagePullPolicy: Always`, then `kubectl rollout restart deploy/cicd` | Updating on demand without editing a file |
| External updater | The same image settings, and something outside the server that restarts it when `latest` changes: a small Kubernetes CronJob that compares image digests, or a ready-made tool such as Keel | Updating without any steps |

All three have been used on a single-node k3s cluster, the external updater as a CronJob; Keel has not been tried. With `latest` and `imagePullPolicy: Always`:

- Kubernetes asks the registry for the image every time the container starts, including when it restarts after exiting, so any restart picks up the newest build. If the registry cannot be reached, the server does not start until it can.
- A version that does not start leaves the server down. Kubernetes keeps retrying and asks for the image each time, so publishing a fix also repairs it. To go back instead, pin the previous `<version>-<sha7>` tag.
- The manifest no longer says which version runs; `cicd version` inside the container does.

## Webhooks and polling

To receive webhooks:

```text
.\dev.bat serve webhook worker
```

Name the webhook secret in the control repo and expose the printed `/github/webhook` address to GitHub through your network or a reverse proxy. The listener is loopback-only by default. A control-repo push syncs its local checkout and updates the list of repositories; a push to a target repo's branch is added to the database queue, and a pushed tag builds nothing but may [release a build](#promotion).

If webhooks are inconvenient, name `poll` instead. Both also check every repository regularly, `webhook` to catch pushes it was not told about:

| | `webhook`, with or without `poll` | `poll` alone |
| --- | --- | --- |
| Each repository is checked | Every hour | Every 5 minutes |

`--poll-interval` changes that, for example to `6h` with thousands of repositories. With webhooks, `0` turns the checks off; a lost webhook then goes unnoticed.

- **Cost:** a check is one request for the repository's branches and tags. It is fetched only when they changed. The checks are spread evenly over the interval, at most four at once: 500 repositories in an hour make one every 7 seconds.
- **After a start:** the server does not wait for the repositories. It checks all of them right away in the background, four at a time, and so finds what was pushed while it was down.
- **New repositories** are cloned in the background, one at a time, without holding up the checks of the others. Filling an empty workspace with many repositories can therefore take hours; until a repository is cloned, only a webhook reports its pushes. The log's round line says how many are still to clone. Set `clone_concurrency` in the workspace `config.yaml` (for example `clone_concurrency: 4`) and restart to clone more at once. There is no maximum, but one clone can already keep several processor cores and the disk busy, so raise it in small steps. A repository that a webhook or a build needs, or that someone opens, is cloned at once, on top of this limit. Finished clones survive a restart.
- **Changed branches** are built, unless a webhook already queued that push. Newly registered repositories are recorded as a baseline instead of building their existing history.
- **Queue failures:** a push that cannot be queued is tried again at the next check, with the branch's then-current head. Intermediate commits may be skipped if the branch moved in the meantime.
- **Unreachable repositories** are reported in the log and tried again in the next round.
- **"Checks are behind" in the log** means that a round takes longer than the interval. Use a longer one.
- **Control repo:** it is synced once per interval too. Its SHA is logged, and when it changes, the event log records both commits.
- **Several processes** on one database share the list, so no repository is checked twice at once. Each keeps its own pace and its own `clone_concurrency`, so give all but one `--poll-interval 0` if that is too often.
- **`ui` alone** checks nothing. It shows what other processes found, and fetches a repository only when it has no branches yet.

## Build queue and workers

Producers (the UI/API, webhook, and polling) add jobs to a queue in the workspace SQLite database. A worker claims and runs them; the default is two concurrent builds (set `build_concurrency` or pass `--worker-concurrency`). Start one alone with `.\dev.bat serve worker`, or combine it with producers.

- **Shared database:** the worker and producers must use the same workspace database.
- **One build per commit:** a commit has at most one queued, running or blocked build, however it was started. `cicd run` builds in your terminal rather than through a worker, but takes the same slot first: if the commit is already building (from the UI, a webhook, polling or another `cicd run`), it starts nothing and says what holds the slot. A `cicd run` that dies without finishing frees the slot when its lease runs out (about two minutes): the next request for the commit, from any path, finds it expired, marks the job failed rather than handing it to a worker, and goes ahead. Jobs are compared by the repository's normalized URL, so a webhook (which names the clone URL, ending in `.git`) and polling or the UI (the registered URL) share one slot.
- **Queue limit:** up to 1,000 waiting (queued or blocked) builds by default. Set `queue_size` in the workspace `config.yaml` (for example `queue_size: 5000`) to change it. Running jobs do not count.
- **When full:** webhook requests receive HTTP 503. GitHub does not redeliver failed deliveries automatically, so raise the limit or reconcile deliveries if a missed webhook build is unacceptable.
- **Crashes:** a worker crash leaves its claimed job leased, and a worker retries it after the lease expires (two minutes), keeping the stages that had finished (see [Stopping and upgrading](#stopping-and-upgrading)). The stage that was running runs again, or, in a Linux pod, is picked up where it is. Keep side effects safe to repeat all the same.
- **Failures:** a failed pipeline is recorded as a failed job and is not retried automatically.
- **Blocked builds:** if something the pipeline needs is not ready, the job is held as `blocked` instead: no run is recorded and no stage runs. The Builds page lists blocked builds with what is wrong, what to do, the full error, and **Retry** and **Dismiss** buttons. There are three kinds: this server cannot run a stage's platform (such as a Windows stage on a Linux server, where a retry alone does not help), a package dependency is not published, or something is not ready, such as a stopped Docker engine. Fix the cause, then retry; there is no need to restart the service. Blocked builds are never started automatically, including at startup. They count toward the queue limit. Ordinary queued jobs, and jobs interrupted by a shutdown, still resume at startup. An engine lost after stages have started is recorded as a failed run.

### Stopping and upgrading

The server can be stopped or upgraded at any time; nothing has to be drained first. Queued builds stay in the database. What happens to a running build depends on where its stage runs:

- **In a Linux pod** (`execution_backend: kubernetes`), the stage goes on without the server, and the next server continues the build. See [Stages that continue](#stages-that-continue).
- **In Docker, or in a Windows pod,** the stage stops with the server and runs again. The same happens in a Linux pod while its container is being set up and files are copied in, and whenever a pod cannot be picked up.

#### Stages that run again

How soon depends on how the server stopped:

| | Clean stop (Ctrl+C, `docker stop`, pod termination) | Killed or crashed |
| --- | --- | --- |
| The job | Goes back to the queue at once | Goes back to the queue when its two-minute lease expires |
| Starts again | As soon as a worker is running | After the lease expires |
| The interrupted run | Shows as `interrupted` | Shows as running until the commit is built again, then as `interrupted` |

- **The build continues.** The retry is a new run that keeps the stages that had finished and starts at the first one that had not. That stage runs again from its first step. The build page and `cicd runs` say which run a kept stage ran in; its logs stay there.
- **When a finished stage runs again:** if its stored outputs are missing or changed (the stage's log says so), together with every stage after it. A rebuild with a reason also runs everything, even if the rebuild itself was interrupted.
- **A `killed` build is continued in the same way** when you build it again: one that was cancelled, or whose step ran out of memory. It shows as failed. Interruptions recorded before the `interrupted` status existed also show as failed, kind `killed`.
- **Side effects can happen twice** in the stage that was interrupted. A stage that deploys or uploads something must be safe to repeat.
- **An interruption is not a failure.** It never makes the commit count as already failed, so the retry does build, and the reliability summary does not count it as a failure.
- **`cicd run` is different.** It builds in your terminal, so nothing retries it. Run it again and it continues; after a crash, wait two minutes for the lease to expire.
- **There is no drain mode** that finishes running builds and takes no new ones, and no page or API to ask for one.

#### Stages that continue

Once its steps have started, a stage in a Linux pod needs no server. The worker that claims the job again (at once after a clean stop, after the two-minute lease following a crash) finds the pod, reads all of its output, waits for the steps, collects the outbox and runs the remaining stages.

- **It is the same build.** The run keeps its ID and shows as running throughout. The stage's log says that it was picked up. Packages are the ones the build started with, even if a label has moved. Credentials for stages that start later are resolved then.
- **When the stage runs again after all:** it is a signing stage, what the build signs with was changed meanwhile, its pod was deleted or evicted, its container ended, its steps had not started, an incompatible version of the server started it, or `execution_backend`, the context or the namespace has changed. The old run then shows as `interrupted`, a new run keeps the finished stages, and the stage's log gives the reason.
- **A cluster that is out of reach** is retried for 10 minutes, during a build as well as after a restart, and then fails the build as an infrastructure failure. The stage is not started a second time, because its steps may still be running.
- **Steps can overlap in three cases,** because the server cannot reach the old pod to remove it: `execution_backend` was changed away from `kubernetes`, the settings name another cluster while the old one is out of reach, or an older version of the server that does not know about continued stages was started. The stage then runs again while the old pod may still be working. Before such a change, wait for running builds or delete the stage pods.
- **Upgrading to the first version with this feature** still runs the current stage again, because the version being replaced removes its pod.
- **Cancelling** a build removes its pod. A cancellation recorded while no worker was running takes effect within about 30 seconds of the next start; the run then shows as failed, kind `killed`.
- **`cicd run`** removes its pod when you stop it, because nothing would come back for it. If it is killed, a running server removes the pod once the lease has expired.
- **A pod that no server has contacted for 24 hours ends itself,** whether its steps are running or it is waiting to be collected. Any contact starts the time again, so this does not limit how long a build may take. A server that waits for Docker to come back does not contact pods. The ended pod stays listed until a server removes it; if the database was lost, delete it yourself (`kubectl get pods -l app.kubernetes.io/managed-by=cicd`).
- **The server's Docker engine must be ready** before a worker claims any job, so a continued stage waits for it too.

## Web UI

The UI and API bind to loopback by default. Set `CICD_AUTH_TOKEN` to require a bearer token for API access.

- The Builds page has searchable, scrollable columns: choose a repository, then a branch, then a commit. It shows 20 commits at a time (up to 100 loaded).
- Selecting a commit shows its newest build: the commit's message and SHA, the build's status and overall details, the packages it consumed, its stages in execution order, then the advice about a failure, the packages it published and the tags that release it. All stages are listed as soon as the build starts; one that was never reached stays **Not started**. A queued build has no stages yet.
- **Several builds of a commit** are tabs above the build, newest first. When they do not fit, the tabs become a wheel: spin it with the arrows beside it, by dragging or swiping, with the mouse wheel, or with the arrow, Home and End keys. A build that starts later is shown by itself unless you picked another build, or a stage or step in the one shown.
- Every build also has its own page at `/runs/<id>`, reached from the build's ID.
- **Package inbox** lists the packages the build consumed, each with the build and commit that produced it. **Package outbox** lists what the build published. Every package that the pipeline declares has its place there from the start, with a dashed border: **Not published yet** while the build runs, and **Not published** when it ended without publishing it. A producing build whose record has been deleted is shown without a link.
- Selecting a stage shows its four steps beside the list, each with its status and time, and one panel with the selected step: **Agent** (image selection or build output, and container start), **Inbox** (files received from upstream stages), **Logs** (build steps and their output), and **Outbox** (stored files and output hash). Errors appear with the step that failed.
- **Where a stage ran** is under **Agent**: the machine with the Docker context and container, or in Kubernetes the cluster, the namespace, the pod and the machine (node) it landed on. To leave this out of the build pages and the API, set `show_infrastructure: false` in `config.yaml` and restart the server. It is still recorded, so turning it on again also shows it for the builds in between. Stages recorded by earlier versions, and stages that never started, do not have it. If part of it cannot be found out, the Agent log says why and the build goes on. The setting is not for keeping secrets: errors and logs can still name a machine, context or pod. In the [standalone image](#run-in-a-container) the machine is the container's own host name, which Docker makes up; give it a name you recognize with `docker run --hostname <name>`. On Kubernetes it is the name of the server's pod.
- **Style**, on the line above a build, switches between **List** and **Flow**, two ways to draw its stages, and your browser remembers it. Flow draws them as a diagram in the order they depend on each other, between a start dot, which a curved arrow from the package inbox leads to, and an end dot, from which one leads to the package outbox. Each stage is a block with its inbox, its build steps and its outbox, and its agent below them, each colored by its own status. Select any box to see its details below the package outbox. Stages on top of each other do not wait for each other, but they still run one at a time. Builds recorded before the Flow style existed show as a list.
- **Following a build:** the page shows the running stage and moves from its image build (**Agent**) to its build steps (**Logs**) with the newest output in view. The short file transfers, **Inbox** and **Outbox**, show only in the row of steps. When a stage fails, the page goes to the step that failed; when the build succeeds, it stays on the last stage. Selecting a stage or step, or scrolling up in the output, stops this, and **Follow live** or, after scrolling, going back to the end resumes it.
- Build statuses update without a reload, from queued through each stage and phase, including builds started by polling or webhooks; newly fetched commits join the list within about 10 seconds. A page checks every 2 seconds while a build is queued or running and every 10 seconds otherwise, and not at all while its tab is hidden.
- Everyone watching the same build shares one copy of its status on the server, kept for a second, so more watchers do not mean more database reads.
- The output of an image build appears under **Agent**, and that of the build steps under **Logs**, while they run, a few seconds behind. If the server stops meanwhile, the output so far is kept, except that a stage in Kubernetes that runs on is read again from its start by the next server. Many programs hold back their output when it does not go to a terminal, so a quiet log does not prove that a step hangs; `PYTHONUNBUFFERED=1` or `stdbuf -oL` helps. All other logs appear once their phase finishes. Builds recorded by earlier versions have no logs.
- Pipeline commands and their output are stored as written, except that the values of the stage's credentials are replaced with `***`. A value that a step changes first, such as with base64, is not found, so steps must not print secrets.
- The URL follows the selection (for example `/builds/<repository>/branches/<branch>/commits/<sha>`), so refreshing or sharing a link keeps it, and Back and Forward work.
- **Build this commit**, beside the selected commit's message and SHA, builds the commit. Once it has built, or failed in its own steps, **Build again anyway** takes its place (see [Reused builds and repeated failures](#reused-builds-and-repeated-failures)). Neither can be pressed while a job for the commit is queued, running or blocked, and the API rejects another request for it then.
- Repository rows keep copy-URL and open-repository actions.
- The **Packages** tab is read-only. It lists all packages, then one package's versions newest first, then one version: digest, labels, signing profile, producing build and commit, files with downloads, and the builds that consumed it. Lists are searchable and show 50 at a time. Consuming builds are those recorded in this workspace, so builds from other workspaces sharing the store are not listed. Change labels and owners with the [package commands](#packages).

## Docker contexts

Local Docker stages support Linux and Windows containers when a compatible engine is available. Docker Desktop is optional.

| Host | Linux stages | Windows stages |
| --- | --- | --- |
| Windows | A Docker Engine inside WSL 2 | Docker Desktop's Windows engine, or a Docker Engine for Windows installed by `scripts\setup-docker.ps1` |
| Linux | The host's Docker Engine | Not possible, also with Kubernetes: this host builds the stage images, and cannot build Windows ones (see [Execution backend](#execution-backend)) |

A Windows host builds both OS types at once because each has its own engine; Docker Desktop alone serves one at a time. A Linux host can only run Linux containers, and a Windows stage routed to one fails with a message saying so.

**Installing is done by scripts; the application checks and uses.** `cicd -w <workspace> setup docker` never installs software and never elevates. For each container OS it uses the first of these:

1. **The context in your settings** (`docker.contexts`), which it keeps. If that engine does not work, setup says so instead of replacing it.
2. **A Docker context that works,** whatever its name: your current one, otherwise the first by name.
3. **An engine it knows,** described below. It reuses a context that already points there, and otherwise creates one named `linux` or `windows`. It never changes an existing context: if the name is taken by another endpoint, it stops and says what to do.

It then saves `docker.contexts`, `docker.wsl_distro` and `docker.engine` to the workspace config. When something is missing it fails and prints the exact command to run, so you can run `setup docker` first and follow what it says. The only system change setup still makes is switching Docker Desktop to Windows containers, behind a prompt (`--yes` skips it). It is safe to re-run. Options: `--engine`, `--linux-only`, `--distro`, `--port`, `--context`.

**Windows hosts.** When no Linux engine works, or when you pass `--distro`, `--port` or `--context`, Linux builds run on a Docker Engine inside a WSL 2 distro, listening on `127.0.0.1:2375` only, through a systemd drop-in. If that engine is not ready, setup prints `powershell -ExecutionPolicy Bypass -File scripts\setup-docker-wsl.ps1 -Distro <name> -Port <port>`. That script needs no Administrator rights: it turns on systemd in the distro if it is off (after asking, and restarting the distro), then runs `scripts/setup-docker.sh --listen-tcp <port>` inside it as root, which installs Docker Engine if missing and makes it listen. It refuses a distro with Docker Desktop's WSL integration. A listener you made yourself with `"hosts"` in `/etc/docker/daemon.json` is accepted by setup and left alone by the script when Docker answers on `127.0.0.1:<port>`; if `"hosts"` is set and Docker does not, both stop and say how to fix it, because the drop-in cannot be combined with that key. The script counts itself done only when `dockerd` is listening. WSL stops an idle distro even while Docker is running in it, so the runner keeps a `wsl.exe` process open in the distro for as long as a worker runs (see [Keeping the WSL engine running](#keeping-the-wsl-engine-running)). After a reboot, the runner restarts the distro's Docker service itself.

If Docker Desktop is what runs your Linux builds, it cannot run Windows containers at the same time. Setup then saves the Linux half, leaves Docker Desktop as it is, and explains how to add a second engine. Use `--linux-only` if you build no Windows stages.

Without a Windows engine that works, Windows builds use one of two engines, chosen with `--engine`:

- **`auto` (default):** a context that works, otherwise the `native` engine if it is installed (its `cicd-docker` service is registered, whether or not it is running), otherwise Docker Desktop if it is installed (all-users or per-user), otherwise the `native` flow, which prints the script command. Both can be installed at the same time; `native` wins. Setup and the runner share one Docker Desktop detector, so they agree.
- **`desktop`:** keep Windows builds on Docker Desktop. Setup prompts before switching Docker Desktop to Windows containers. Linux builds use the WSL engine, so this does not affect them. Fails if Docker Desktop is not installed.
- **`native`:** a Docker Engine for Windows with no Docker Desktop. It fails, with the script command, if the `cicd-docker` service is not installed; it never installs it. It runs as the `cicd-docker` service on its own named pipe, `\\.\pipe\cicd_engine`, with its own data directory under `ProgramData\cicd-docker`, so it is kept apart from Docker Desktop and from any other `docker` service, and setup creates the `windows` context for it. Installing it needs Administrator rights (Windows features, a service, a `docker-users` group), so setup never does it itself: it stops at that step, after the Linux half is ready, and prints the command to run in an Administrator PowerShell, `powershell -ExecutionPolicy Bypass -File scripts\setup-docker.ps1`. The Linux half is saved first, so Linux builds already work; `setup docker` then exits non-zero with "setup is incomplete" until you run the script, sign out and in (for the group), and run `setup docker` again. Run the script with `-DryRun` to preview it, or `-NoWindowsContainers` to install only `docker.exe`.
- **`--linux-only`:** skip Windows containers entirely. This needs no Administrator step on a machine with WSL and docker.exe already present.

If a stopped `native` engine needs starting, the runner runs `sc.exe start cicd-docker`, which needs an Administrator terminal. `dockerd --register-service` should register it to start at boot, so this normally only matters right after setup; that default is part of what is unverified below.

**Linux hosts:** `cicd -w <workspace> setup docker` checks that Docker Engine is running and says what to do if it is not installed, not running, or not reachable by your user. It never runs `sudo` itself. `scripts/setup-docker.sh` does the work (run it inside a WSL distro with `--listen-tcp` only through `setup-docker-wsl.ps1`): it installs Docker Engine with Docker's installer, starts the service, and adds you to the `docker` group (root-equivalent, so it asks first). It does nothing if Docker already works, and supports `--yes` and `--dry-run`.

Verification status, as of this writing: the setup logic and the runner's start and recovery messages are unit-tested with fakes. `status agent` and the WSL probe were run against a real Windows machine and its WSL distros, and `sc.exe query` behaviour for installed and missing services was checked. `scripts/setup-docker.sh` was dry-run in WSL distros as root and as a normal user, including `--listen-tcp`, and its drop-in is byte-identical to one written by an earlier setup; its install steps have not been run. `scripts\setup-docker.ps1` and `scripts\setup-docker-wsl.ps1` have been syntax-checked only. The native Windows engine is therefore **unverified end to end**: in particular that `dockerd --register-service --group docker-users` leaves the pipe usable by a non-administrator, that Windows containers run with the features the script enables, and that the static Docker build (which has no `buildx`) builds against both engines. Do not rely on it until it has been run on a clean Windows Pro machine.

Notes: Docker Desktop's WSL integration must be off for the chosen distro. The WSL engine's TCP port is unauthenticated, so any local process can control it; it is bound to loopback only. Windows containers need Windows Pro, Enterprise or Education, not Home. The Windows script needs Administrator rights even with `-NoWindowsContainers`, because it installs `docker.exe` under Program Files; a per-user install that avoids this is a possible follow-up.

### Keeping the WSL engine running

This applies to a Windows host whose Linux engine runs in a WSL distro, whether you named it (`docker.wsl_distro`) or the runner found it.

**What happens.** WSL stops a distro about 15 seconds after the last program started from Windows ends. Services inside it, such as Docker, do not count, so the engine disappears while nobody is building. A worker checks for a running engine before it takes a build from the queue, so without an engine, builds stay queued.

**What the runner does.**

- **Keeps it on:** as soon as a worker finds the engine running, or starts it, the runner keeps one small `wsl.exe` process open in that distro. It ends with the server, and WSL then stops the distro as usual.
- **Starts it again:** if the engine stops anyway (for example after `wsl --shutdown`), an idle worker tries to start it only once, so it does not work against someone repairing it. While a build is waiting, it tries again at most once a minute.

**The cost.** The distro, and so the WSL virtual machine, stays on and uses memory while a worker runs, even with nothing to build. To use the memory for something else, stop the server.

**Other ways to do this,** if that cost becomes a problem. None of them is built or tested here:

- Stop holding the distro after some idle time and start it when a build arrives. This saves the memory, but the first build waits for WSL and Docker to start, and a worker would have to count an engine it can start as ready.
- Turn off WSL's idle stop in `%UserProfile%\.wslconfig`: `instanceIdleTimeout=-1` under `[general]` for the distro, and `vmIdleTimeout=-1` under `[wsl2]` for the virtual machine. The second alone does not keep a distro running. This needs no process, but it changes every distro on the machine, needs a WSL version that has the first setting, takes effect only after `wsl --shutdown`, and uses the same memory.
- Run the Linux engine somewhere that has no idle stop, such as Docker Desktop or a Linux host.

**References** (read on 2026-12-30):

- [Microsoft: advanced settings configuration in WSL](https://learn.microsoft.com/windows/wsl/wsl-config): both settings and their defaults, 15 seconds for a distro and 60 seconds for the virtual machine.
- [WSL issue 13291](https://github.com/microsoft/WSL/issues/13291): services stop although `vmIdleTimeout=-1` is set; a WSL maintainer points to `instanceIdleTimeout`.
- [WSL issue 40363](https://github.com/microsoft/WSL/issues/40363): Docker Engine in an idle distro, as here. The reporter found that a long-running `wsl.exe` process, which is what the runner uses, keeps it stable.
- [WSL discussion 8659](https://github.com/microsoft/WSL/discussions/8659): explains the two separate timers. Its accepted answer is from 2022, before the distro's timer could be changed.
- [.wslconfig reference](https://greengorych-io.pages.dev/reference/wslconfig) (not from Microsoft): what the values `-1` and `0` mean for each setting.

### Status: `status`

`cicd [-w <workspace>] status [category]` shows what was detected on this machine and whether it is ready, and is the first thing to run when something is not behaving. With no category it reports every category in turn (a failure in one does not stop the others), and it exits 1 if any is not ready. Name a category, such as `status agent`, to see only that one and to pass it flags (`--port` for `agent`). `cicd status --help` lists them. There are two:

- **`agent`:** where stages run. The Docker engines are one backend of it, and a Kubernetes or other agent manager would be another, shown in the same category rather than as a new top-level name. It is the report below.
- **`agent-builder`:** how the images that agents run stages in are built. Today that is the local Docker engine the agent already uses, so it only says so, and whether the engine works is reported under `agent`. A builder service that someone implements, with a plugin here, would be reported by it. Images that a stage builds for itself are a different use case and are not covered.

`status agent` reports:

- the host and what it can build;
- the `docker` command line found, and its version;
- Docker Desktop, whether installed for all users or one, and whether its mode-switch tool is present;
- the native Windows engine service and its named pipe, and any configured service names;
- WSL distros with their state and version, the distro setup would use, and, when that distro is already running, its systemd, Docker, WSL-integration, `daemon.json` and listener state;
- every Docker context with its endpoint and whether it answers, and which OS it serves;
- with a workspace, the saved `execution_backend` and `docker.*` settings (or the error if the config cannot be read);
- which engine `setup docker --engine auto` would choose; and
- a verdict per container OS, with the command that fixes what is not ready.

It is strictly read-only: it never starts an engine, installs, configures, or creates the workspace, and it does not probe a stopped WSL distro, because looking inside would start it. Engine choice goes through the same code a build uses, so the report cannot disagree with what a build would do. Without a workspace it shows what it detects on its own and cannot show saved settings. It exits 0 when every container OS this host is meant to build is ready, and 1 otherwise: Linux always, and Windows only on a Windows host that has Docker Desktop, the native engine or a configured Windows context. Windows is also not expected when Docker Desktop runs the Linux stages and no other Windows engine is set up. When the workspace's saved settings configure a Linux context and no Windows one, which is what `setup docker --linux-only` leaves, Windows is not expected, even if Docker Desktop is installed.

To configure contexts by hand instead, route each OS to a named Docker context, set this in the workspace `config.yaml`:

```yaml
docker:
  contexts:
    linux: linux-engine
    windows: windows-engine
```

Environment overrides: `CICD_DOCKER_LINUX_CONTEXT` and `CICD_DOCKER_WINDOWS_CONTEXT`.

For a Linux engine inside a WSL distro, mount paths are translated with `wslpath` and the distro is kept running. The runner finds the distro itself by comparing the engine's ID with each running distro's own Docker. When no Linux engine runs and a build needs one, it looks for a stopped one: for each Docker context on a loopback TCP port that does not answer, it reads the Docker configuration (`daemon.json`, `/etc/default/docker` and the systemd unit) of each WSL 2 distro, the default one first, and starts Docker in the first that listens on that port. This comes before starting Docker Desktop. Looking starts a distro that is off, and WSL stops it again by itself; when none matches, the error says where it looked, and it looks again after a minute at the earliest. To skip the search, set `docker.contexts.linux` and `docker.wsl_distro` (or run `cicd setup docker`, which saves them); there is no environment override for the distro. Without a Docker context for the engine, run `cicd setup docker`, which creates one. To let the runner start your own engine when it is stopped, set `docker.services.linux` and/or `docker.services.windows` to the engine's systemd unit or Windows service. For the Windows engine the runner runs `sc.exe start <name>`; for the Linux engine it runs `systemctl start <name>` on a Linux host, or `systemctl --user start <name>` when the socket is under `/run/user/` (rootless Docker), or inside the WSL distro as root. A name is used only for its own OS, so a Windows host with two engines starts each one correctly. The name must start with a letter or digit and may contain letters, digits and `. _ - @`. Without it the runner starts only `docker`, or `cicd-docker` when `docker.engine` is `native`; set `docker.engine: native` only for the engine setup installs. `cicd setup docker` keeps contexts you named here, with their services, and saves what it found for the rest. With `--linux-only` it removes the Windows ones, and with `--distro`, `--port`, `--context` or `--engine` it replaces the ones those options describe.

- **BuildKit:** Linux images are built with it, without any setting. It needs Docker's Buildx plugin, which comes with Docker Desktop and with `scripts/setup-docker.sh`; without it, Docker uses its deprecated legacy builder and says so in the build's output. Windows images always use the legacy builder, because BuildKit for Windows containers is experimental. `DOCKER_BUILDKIT=1` does not change that.
- **No contexts configured:** the runner probes available Docker contexts and uses one that reports the requested OS: your current context if it does, otherwise the first by name. If that engine stops while another works, it changes to that one. The worker's log and `cicd status agent` say which one is used and why. Set `docker.contexts` to decide it yourself.
- **Never switches modes:** it does not switch Docker Desktop between Linux and Windows containers. Docker Desktop on Windows runs one container OS at a time, so concurrent mixed-platform builds need two independently running, addressable engines (or compatible workers).
- **Startup:** the runner makes a best-effort attempt to start Docker only for recognized local endpoints (Docker Desktop, the WSL distro's service, the native Windows service, or the Linux `docker` service): once while idle, and again while a build is waiting or needs the engine (at most once a minute). When it cannot, the console prints the host-specific fix, such as `cicd setup docker` or `scripts/setup-docker.sh`.
- **Docker Desktop's Windows engine:** it is a Windows service named `docker`, which can be stopped while Docker Desktop runs. Only an administrator can start it, so the runner cannot. A blocked build and `cicd status agent` then say that it is stopped: run `sc.exe start docker` in an Administrator terminal, or restart Docker Desktop if that does not help, then retry the build.
- **Startup time:** after starting an engine, the runner checks it every second and reports an error only when it has not answered within 60 seconds. For an engine in WSL that includes the start of the distro, and the start command is repeated while the distro is not ready for it. Builds that need the same engine wait together. To change the time, set `docker.start_timeout_seconds` in the workspace `config.yaml`, from 1 to 600. Docker Desktop can need most of a minute, so choose a shorter time only for other engines. An engine that cannot be started at all, for example because the runner lacks the rights, is reported at once.
- **Local engines only:** stage files are mounted from this machine, so a context pointing to a remote daemon is rejected.
- **Windows stages:** they use PowerShell.

### Execution backend

`execution_backend` in the workspace `config.yaml` (or `CICD_EXECUTION_BACKEND`) selects where stages run: `docker` (the default), an engine on this machine as described above, or `kubernetes`.

**Kubernetes (experimental).** Each stage runs in its own pod. The images are still built by the local Docker engine (the agent builder, see `status agent-builder`), because a cluster cannot build them and Windows containers cannot be built in one at all.

```yaml
execution_backend: kubernetes
kubernetes:
  context: my-cluster   # a context from `kubectl config get-contexts`
  namespace: builds     # must already exist
```

Both settings are required; `CICD_KUBERNETES_CONTEXT` and `CICD_KUBERNETES_NAMESPACE` override them. The program never uses whichever context is current, never changes the kubeconfig, and never creates the namespace. It needs `kubectl` on PATH (the standalone image includes it), and an identity that may create, get and delete pods and run commands in them (`pods/exec`) in that namespace. Run `cicd status agent` to check all of this without changing anything: it reports kubectl and the cluster's versions (and warns when they are more than one minor version apart), whether the context answers, whether the namespace exists, the permissions, and each node's platform.

**From a server inside the cluster.** [`examples/kubernetes/stage-pods.yaml`](examples/kubernetes/stage-pods.yaml) goes with `standalone.yaml`: a service account that may only manage pods in one builds namespace, a kubeconfig that uses that account's own token, and the settings to add to the server's Deployment. The server's inner Docker engine still builds the images, so its pod stays privileged; the stage pods are not.

**Limits.** Stage pods set no CPU or memory requests. To keep builds from starving other work on the node, put a `LimitRange` with default requests and limits on the builds namespace. (A CPU or memory `ResourceQuota` without one makes the cluster refuse the pods.)

How a stage runs:

- A pod labelled `app.kubernetes.io/managed-by=cicd` is created on a node matching the stage's platform (`kubernetes.io/os` and `kubernetes.io/arch`). It is not privileged, uses no host paths or network, and has no service account token. Pods are deleted once the stage's result is recorded, including after a failure.
- A Linux pod runs the steps itself and keeps their output and exit status in files of its own, outside the workspace. The server reads them every two seconds, so a lost connection does not fail the stage, and [the stage outlives a server restart](#stages-that-continue).
- A pod cannot see this machine's directories, so the stage's source and inbox are copied in with `tar` before the steps run, and after them only the files the stage declares in its `outbox` are copied back, never the rest of the workspace. **The stage image must contain `tar` and `find`, and for Linux pods also `sh`, `cat`, `head`, `mv`, `sleep` and `tail`,** which the usual base images have; a missing one is named in the error. The logs are the command output and need no copying. The inbox is not enforced as read-only. Files copied from a Windows host are marked executable, as a bind mount into a Linux container does.
- What comes back from the pod is treated as untrusted: names and links that leave the workspace are refused.
- Outbox patterns are matched against a listing of the pod's files with the same rules as on the host (`*` does not cross a `/`; a pattern naming a directory takes what is inside it). A stage that fails copies nothing back, so cleanup is quick however large the workspace is. The host source directory is left as `Start` copied it; the outbox arrives in a sibling directory.
- A symbolic link inside a declared outbox path is copied back as a link, which needs Developer Mode or an elevated process on a Windows controller. Without it the stage fails with a message naming the link, as it does on this development machine; there is no silent skip. Run the controller on Linux, or have the stage not leave links behind (for example `node_modules/.bin`).
- The image builder is checked before the cluster, because that check is what starts a stopped Docker engine and keeps a WSL distro running while images are built.
- Windows pods list their files with PowerShell, which has not been run against a real Windows node. This copying is a first implementation that works with how the build service prepares a stage on the controller. The longer-term design in [architecture.md](architecture.md), where the pod clones the exact commit itself and inbox and outbox files move through the artifact store, is still recommended and not built.

**Getting images to the cluster.** The cluster pulls images from a registry and cannot see the ones the local Docker engine built, so set `images.push` and an `images.prefix` that names the registry in the control repo (see [Image names](#image-names)). The same image name must work from both the engine that pushes and the nodes that pull. Without it, a stage whose image only exists locally fails with a pull error that says so. For a private registry, the cluster needs a login of its own: create a `docker-registry` secret in the builds namespace and add it to that namespace's `default` service account as an `imagePullSecrets` entry; stage pods then use it without any setting here. Which registry to recommend is not decided (open question 18 in `requirements.md`).

Verification status: unit-tested against a fake `kubectl`. Run for real on a single-node k3s cluster (v1.36.6, linux/amd64, 2026-12-27) with the standalone image running inside it as the restricted service account from the example: pipelines through the build service with dependent stages, a consumed package and a credential; stage images pushed to and pulled from a registry that requires a login; and stopping the server mid-stage (before stages could continue). Continuing a stage was run on a disposable single-node k3s (v1.34.2, linux/amd64, 2026-12-27) with the server as a separate process on Windows and an account holding only the example role: a clean stop, a kill, steps that ended while the server was down, and a cancellation while it was down, with Alpine and Debian images; each step ran once, the output was complete and the outbox arrived. A step that kills its own process group was checked there too. Those tests use the real worker, database and pods, with a public image in place of a built one. The live tests also ran there from Windows, with Alpine and Debian images, and earlier on minikube v1.28.3. **Not verified:** a full pipeline with the server outside the cluster, a public registry such as GHCR, Windows nodes and Windows stages, arm64 nodes, and more than one node. Treat Windows pods as untested. They are only checked against a fake.

The live tests (`go test ./internal/execution -run TestLiveKubernetes` and `go test ./internal/buildworker -run TestLiveRestart`) run against a real cluster when `CICD_TEST_KUBERNETES_CONTEXT` names a disposable one; they use the `default` namespace unless `CICD_TEST_KUBERNETES_NAMESPACE` says otherwise, and the cluster must be able to pull `alpine:3.19` and `debian:12-slim`.

Kubernetes, Windows physical-worker dispatch, hosted database and storage integrations, and remote secret stores remain optional deployment integrations.

## Packages

Everything a pipeline declares under `packages:` is published to the package store once all stages succeed, and other repositories consume it through `dependencies:` (see [examples.md](../examples.md)). The store is `<workspace>/packages`. To share it between workspaces, set `package_store` in the workspace `config.yaml`, or `CICD_PACKAGE_STORE`, to another directory.

A dependency's `version` is a label, `commit:<sha or unique prefix>`, or `sha256:<digest>`. A build of the default branch's head moves the version label (the build's version, or the package's own `version` in a repository without a version file); other builds publish without moving it. A build whose dependency is not published is listed as blocked until you retry or dismiss it.

Each package also shows its signing profile. Signing is not built yet, so it is always `none`.

```text
cicd -w <workspace> package list [name]                            # digests, commits, signing profiles and labels
cicd -w <workspace> package label <name>@<selector> <label>        # add or move a label
cicd -w <workspace> package transfer <name> <repository-url>       # let another repository publish it
```

### Versions

To version a repository, commit a file `VERSION` at the repository root holding its intended version, such as `1.4.12`. To keep it elsewhere, name it in the pipeline:

```yaml
versioning:
  file: build/VERSION
```

Each build's version adds a build number: the commits along the first-parent line since the version last changed, starting at `.0` on the commit that changes it. So the seventh commit after a bump to `1.4.12` builds as `1.4.12.7`. The number follows the version's value, so moving the file (and updating `versioning.file` in the same commit) or reformatting it does not restart the count; changing the version does. A commit has the same version on every branch, but two branches can reach the same number, so steps that need a unique string should use the full form, which adds 12 digits of the commit:

```yaml
steps:
  - ./build.sh --version "${{ build.version }}" --informational "${{ build.version_full }}"
```

Every package the build publishes takes its version, so leave `version` out of `packages:`; a package that still sets it fails validation. The version is shown on the build page, in `cicd runs`, and is part of the build's identity. A repository without a version file builds as before, with packages labelled by their own `version`.

### Reused builds and repeated failures

A build of inputs that already built successfully is not built again. When a trigger's effective identity (the commit, its version and the digests of the packages it consumes) matches an earlier succeeded build, the new run reuses that build's packages: it runs no stages and finishes at once, and if the commit is now the default branch's head it moves the version labels to the earlier packages. The build page and `cicd runs` show which run was reused. A build whose packages are no longer in the package store is not reused; the commit builds again. A changed dependency makes a new identity, so the commit builds again. The bottom of the build page lists everything that went into the identity.

Every failed or interrupted build records what kind of end it had:

| Kind | What failed | A new trigger of the same inputs |
| --- | --- | --- |
| `build` | the pipeline's own work: a step exited non-zero, a declared output or package file is missing, the pipeline is invalid | records the same failure again without running (`repeated` in `cicd runs`) |
| `infrastructure` | the tool or what it runs on: the engine, an image build or pull, copying files, the package store, Git | builds again |
| `killed` | a step ended by a signal (exit status above 128, such as 137 out of memory), or the build was cancelled | builds again |
| `interrupted` | nothing: the server or the `cicd run` command stopped before the build finished, so its status is `interrupted`, not `failed` | continues (see [Stopping and upgrading](#stopping-and-upgrading)) |

A failure records the stage, the phase, the step number and command, the exit status and the end of the output. Linux stages locate the failed step; a Windows stage's failure is not located to a step, so it counts as `infrastructure`. A step that sets its own `EXIT` trap hides which step failed. A build failure that a later build of the same inputs passed is marked **passed on retry**, with a link to that build.

To build the same inputs again anyway, for example after a base image or tool changed in a way the identity does not track, give a reason. It is required, recorded on the build and shown with it:

```text
cicd -w <workspace> run <repository-url> <ref> --rebuild "base image patched"
```

On the build page, use **Build again anyway** on a commit whose newest counted build succeeded or failed in its own steps (a commit whose builds only failed in infrastructure keeps the ordinary **Build this commit**); the API takes `rebuild_reason` in `POST /api/builds`. Later ordinary triggers reuse the newest build, so after a rebuild they reuse the rebuild. After a `build` failure, the CLI prints the exact rebuild command for that commit, and the commit's page offers **Build again anyway**, asking why. Give the actual cause, such as "flaky test" or "download timed out": the reasons, with the failures marked passed on retry, show which steps depend on the outside world and how often that costs a rebuild.

### Reliability summary

Failure details live on each run and go when build history is deleted. So that the evidence for a flaky step outlasts that history, every run that actually ran (reuses and repeated failures did not) is also added to the reliability summary in `data.db`: one row per day (UTC), repository, stage and step, counting how often it ran, how often it failed, and how many of those failures a later build of the same inputs overturned. Infrastructure failures are counted by stage and phase. The summary holds no output and no secrets, and identifies a step by the pipeline's own text for it, before `${{ build.version }}` and inbox paths are filled in, so a step keeps its counts across builds and when steps are added before it. Steps of a Windows stage that fails are not counted one by one, because which step failed is not known there.

The **Reliability** tab shows it: **Build failures** lists build and killed failures by step, with passes on retry first, each step's failure rate, and the latest failure's output and rebuild reason while its build history lasts; **Infrastructure failures** groups those by stage and phase. Choose the period and, for build failures, a repository and kind; the filters stay in the address, so a link shows the same view. The tab is hidden while the summary is switched off. Settings:

```yaml
# config.yaml (the deployment's; see "Who owns which setting")
reliability:
  enabled: true        # false stops counting; the data is kept and still ages out
  retention_days: 180  # or never
```

The control repo's `repositories.yaml` takes the same `reliability` section but can only narrow it: switch it off or keep it for less time. Clear days by hand with `cicd -w <workspace> reliability clear [--before YYYY-MM-DD] [--repository URL] [--yes]`; the `maintenance` component deletes days past `retention_days`.

### Storage and downloads

The control repo's `repositories.yaml` sets how package files are stored and downloaded, to trade compute against storage space. Without it, files are stored loose.

```yaml
package_storage:
  max_conversions: 4  # at most the deployment's ceiling (see below)
  default:
    method: none      # none, zip, or tar.zst
    download: raw     # raw, zip, or zip-cached
  overrides:          # the first match wins; unset fields keep the default
    - match: "namespace/*"
      method: tar.zst
      level: 3
      download: zip-cached
```

| `method` | Stored as | Trade-off |
| --- | --- | --- |
| `none` | loose files | No compute, most space |
| `zip` | one zip; `level` 1-9 | Opens anywhere; one file can be read on its own |
| `tar.zst` | one archive; `level` 1-22 | Usually faster than zip for its size; reading one file means decompressing up to it. The levels map onto four encoder speeds |

`method` and `level` apply when a version is published, so existing versions are not rewritten. Changing them never changes a digest, and builds consume every form. A store shared with an older release needs that release updated before it can read `zip` or `tar.zst` versions.

`download` applies to **Download all files** on a version's page, including for existing versions:

- `raw`: the stored archive as it is. Loose files are zipped on each download.
- `zip`: always a zip, made on each download and not kept.
- `zip-cached`: a zip made on the first download and kept beside the version as `download.zip`, which may be deleted. The `packages` component needs write access to the store.

`max_conversions` limits how many of these zips one `packages` process compresses at the same moment, each using about one core; the rest wait their turn. It protects the website and other work on the machine at the cost of slower downloads during a rush. A download on a slow connection does not count while it is sending. Sending a stored archive or cached zip is not limited, and neither is downloading a single file. The deployment sets the ceiling, by default a quarter of the cores, and the control repo can only lower it; to allow more, set it in the workspace `config.yaml`:

```yaml
# config.yaml
package_storage:
  max_conversions: 8
```

The first repository to publish a name owns it, so `transfer` is needed after a repository is renamed or moved. There is no command to remove packages yet.

## Credentials

The control repo declares credential stores and the credentials each holds; values live in the stores. Stages ask for `<store>/<id>`; the controller resolves them and injects them into that stage only. The design is in [requirements.md](../requirements.md) and what is built in [implementation-status.md](implementation-status.md#credentials).

**Declare** stores in the control repo's `repositories.yaml`. Only declarations go here; an unknown key such as `value` is rejected.

```yaml
credential_stores:
  internal:
    type: builtin               # builtin = an encrypted file in the workspace; env = the controller's environment
    use: internal               # internal = only the controller's own flows; pipelines = stages
    credentials:
      webhook-secret: {type: token}      # token (field "token"), basic ("username", "password") or file
  team:
    type: builtin
    use: pipelines
    credentials:
      artifactory-publish: {type: basic}
  vars:
    type: env
    use: pipelines
    prefix: CI_                          # required for a pipelines env store
    credentials:
      deploy-token:
        type: token                      # the controller reads CICD_CRED_CI_DEPLOY_TOKEN
        env: {token: DEPLOY_KEY}         # optional name injected into the stage; default <ID> for a token, <ID>_<FIELD> otherwise
internal_credentials:
  webhook_secret: {store: internal, credential: webhook-secret}
repositories:
  - url: https://github.com/acme/tool
    credential_stores: [team, vars]     # the stores this repository's pipelines may read
```

A repository that names no store can use no credentials, and no repository can name an internal store. This keeps a store definition small however many repositories use it. There is no aliasing between stores; a value two stores need is set in both.

**Use** them from a target repo's pipeline with `credentials: [team/artifactory-publish]` on a stage. The stage fails during container setup if a credential is undefined, denied or unresolved. Values are masked in captured step output on a best-effort basis; a value a step transforms (base64, for example) is not caught, and steps must still not print secrets. Stages that request credentials run on the local Docker backend and in Linux Kubernetes pods; a Windows pod refuses them. In a pod the values go over `kubectl exec` standard input into a memory-backed volume (`/run/stage-credentials`), which the shell of your steps reads. They stay there until the pod is removed, so that a server picking the stage up after a restart can still mask them. They never appear in a pod spec, a Kubernetes Secret or a kubectl argument. The cluster identity needs no extra permission. This has been run on a real cluster.

**Env stores.** An `env` store reads the controller's own environment. Its `prefix` goes in front of each variable name, and a credential's variable is derived: `<prefix><ID>` for a token, `<prefix><ID>_<FIELD>` for others (`artifactory` as `basic` under `CI_` reads `CICD_CRED_CI_ARTIFACTORY_USERNAME` and `..._PASSWORD`). `refs` can name a different variable; the prefix still applies. A **pipelines** env store must set a prefix and can only read variables that start with `CICD_CRED_`, whatever the prefix, ids and refs say, so a store can never be pointed at `CICD_MASTER_KEY`, a cloud credential or anything else on the host. To expose an existing variable such as `ARTIFACTORY_TOKEN`, re-export it as `CICD_CRED_<prefix>...`. An **internal** env store reads `<prefix><name>` as written; with no prefix it needs `refs` for every field. A builtin store's `key.env` may not be inside `CICD_CRED_`.

**Set values** with `secret set <store>/<id>[/<field>]`, which writes to that store's encrypted file (`credentials-<store>.json`, AES-GCM) from a hidden prompt, or from standard input when piped (`echo -n "$TOKEN" | cicd -w <workspace> secret set team/artifactory-publish/password`), never from the command line. The field may be left out for a token. The command reads the control repo's local checkout as it is, so only declared credentials in `builtin` stores can be set. `secret list` shows which fields have a value and when each credential was last used, never the values; `secret delete` removes one.

**Master key.** The `builtin` stores share one key. It comes from `CICD_MASTER_KEY` (base64, 32 bytes), else from the file named by `CICD_MASTER_KEY_FILE`, else from `master.key` in the workspace. The first `secret set` creates `master.key` when no key and no store exist; reading never creates one. If the store exists and no key can be found, the command fails and says the values cannot be recovered; it never generates a new key over an existing store. A store may instead set its own key (`key: {env: VAR}` or `key: {file: PATH}`), which it then uses exclusively: it never reads or creates `master.key`, so one store can be backed up and rotated apart from the rest. Back up the key separately from the workspace, and keep `credentials-*.json` and `master.key` out of Git. Go's file mode does not restrict access on Windows, so rely on the workspace directory's ACLs there. `secret rotate-key` is not built yet.

**Git read credential.** Name a token or basic credential in an internal store under `internal_credentials.git_read` and the controller uses it whenever it clones or fetches a target repository over `http(s)`. Git receives it as an `Authorization` header in its environment, scoped to that repository's host, so it is in no URL, command line or mirror config; a token is sent with the username `x-access-token`. Every use is audited like any other resolve. Without `internal_credentials.git_read`, nothing changes: Git uses the host's own credential helpers and `~/.gitconfig`. SSH remotes always use your SSH keys, and the control repo's own checkout still uses the host's Git configuration. One credential serves every repository, so it must be able to read them all.

**Web UI.** The read-only **Credentials** tab (on the `ui` component) shows each credential with its store, whether each field has a value, when it was last used and the recent audit events. It cannot set, change or reveal a value; use `secret set`. An `env` store's state is checked against the web server's own environment, so a variable set only for another component reads as `not set` there.

**Webhook secret.** Name it under `internal_credentials.webhook_secret` (a token in an internal store). There is no environment-variable default and no `CICD_WEBHOOK_SECRET`: without this setting the webhook listener is skipped with a warning that says so (and is an error if you named the webhook component). To keep the secret in the environment, use an `env` store that reads it. A leftover `webhook_secret_ref` in `config.yaml` is ignored. The startup warning or error names what was consulted.

**Audit.** Each resolve, `set` and `delete`, denial and failure is recorded in `data.db` with the credential name, who asked and the outcome, never a value. Because the database is a rebuildable cache, the trail is operational and not tamper-proof. Retention is set in `config.yaml` and applied by the `maintenance` component (see [Data cleanup](#data-cleanup)):

```yaml
credential_audit:
  change_days: 365          # set, delete, denials and failures; and daily rollups
  resolve_days: 30          # detailed successful resolves
  max_resolve_rows: 100000  # oldest detailed resolves go first
```

Each value is a positive number or `never`; zero or less is an error. Before detailed resolves are removed, they are rolled up into one row per credential per day (count, last consumer, last use), which is what `secret list` uses for "last used".

## Signing

A pipeline signs files with a stage of its own, naming a certificate by an ID:

```yaml
# Target repo: .cicd/pipeline.yaml
stages:
  sign:
    sign:
      certificate: release        # an ID; the control repo says what it means
      from: build                 # the stage whose outputs are signed
      files: [dist/*.exe]         # which of them; the others are passed on unchanged
```

The control repo's `repositories.yaml` says how that is done. A signer is a container you define, with whatever your signing tool or service needs:

```yaml
signing:
  signers:
    windows:
      container: {dockerfile: signers/windows/Dockerfile}   # or image: name@sha256:<digest>
      platform: windows/amd64
      directory: C:\files        # where the files are placed; optional
      command: C:\signer\sign.ps1
      adds: []                    # file names it may add, such as "*.sig"
      credentials:
        preprod: [signing/service-token]    # from a store with use: internal
  profiles: [preprod]
  default_profile: preprod        # what every build signs with
  certificates:                   # shared; a repository lists the ones it uses
    acme-tools: {signer: windows, profiles: {preprod: {name: Acme Preprod}}}
repositories:
  - url: https://github.com/acme/mytool
    signing:
      certificates:               # this repository's own
        release: {signer: windows, profiles: {preprod: {name: MyTool Preprod}}}
  - url: https://github.com/acme/scripts
    signing:
      use: [acme-tools]
```

**Upgrade the server first.** A server older than this feature rejects the whole `repositories.yaml` when it has a `signing` section, and any pipeline with a `sign` stage.

**The command** runs once per signing stage, in the directory with the files, using `sh` or Windows PowerShell, which the image must have. It signs the files in place and gets:

| Variable | Contents |
| --- | --- |
| `SIGN_FILES` | Path of a UTF-8 file listing the files to sign, one per line, relative to the starting directory |
| `SIGN_CERTIFICATE` | The certificate's `name` |
| `SIGN_PROFILE` | The profile, such as `preprod` |
| `SIGN_VERSION` | The build's version; empty without a version file |

Credentials arrive as variables too, named as described under [Credentials](#credentials).

- **It must exit non-zero when signing fails.** The tool does not check signatures. In PowerShell set `$ErrorActionPreference = 'Stop'`, and check `$LASTEXITCODE` after each program: only the last one's is checked for you.
- **It may change only the listed files** and add only names that `adds` allows. Anything else, such as a log left behind, fails the stage; write temporary files elsewhere.
- **Keep the signer's Dockerfile in a folder of its own.** All files in it are the build context, and changing one makes a new signer, so builds sign again. Use `eol=lf` in `.gitattributes` for shell scripts, and start them with `sh`, because a Windows checkout has no executable bit.
- **`directory` hides what the image has there,** so do not install the signer in it.
- **Read the list as UTF-8.** Windows PowerShell needs `Get-Content $env:SIGN_FILES -Encoding UTF8`.

**When something is missing,** such as an undefined ID, the build is held as blocked with the reason; fix the control repo and retry it. A signer that fails counts as an infrastructure failure, so triggering the commit again tries again.

**Renewals.** Add `public_certificate: certs/preprod.cer` beside a certificate's `name` to make a renewed certificate a new build. Leave it out for a service that issues short-lived certificates.

**On Kubernetes** a signer runs in a pod of its own, with these differences:

- **Linux signers only.** A build that needs a Windows signer is held with that reason. A Linux signer can sign Windows executables if its tool can.
- **The image needs the same tools as a stage image:** `sh`, `tar`, `find`, `cat`, `head`, `mv`, `sleep` and `tail`.
- **`images.push` sends signer images to the registry too,** under `<prefix>/signers/<name>`, because the cluster has to pull them. Anyone who can read the registry can read them, so never put a secret in a signer's folder. A signer image pinned by digest is not pushed.
- **`directory` may not contain or be inside `/run/stage-control` or `/run/stage-credentials`,** which the pod uses itself.
- **A server that stops while files are being signed** removes the signer's pod, and the files are signed again when the build resumes. After a crash the pod is removed once the job is claimed again. The stages before it are kept. A crash in the moment before the signer starts, as with any stage, can leave an idle pod that has not been given its credentials; it ends itself after 24 hours.

## Promotion

Promoting releases a finished build without building it again. You release by pushing a Git tag. The control repo's `repositories.yaml` defines each promotion next to the [signing](#signing) settings:

```yaml
signing:
  profiles: [preprod, production]
  default_profile: preprod
  promotions:
    production:
      profile: production                             # any profile but the default
      eligible: {reachable_from: [main, "release/*"]} # required
      tag: "v{version}"                               # the tag that starts it; optional
repositories:
  - url: https://github.com/acme/scripts
    signing:
      promotions:
        production: {tag: "scripts-{version}"}        # this repository's own; "" for none
```

Each certificate an eligible pipeline uses needs an entry for the promotion's profile, and signers need that profile's credentials.

**Upgrade every server and CLI first.** An older one rejects the whole `repositories.yaml` when it has `promotions`.

**Protect the release tags.** Whoever can push one can release. On GitHub everyone with write access can push tags unless a tag ruleset covers them. Protect the eligible branches and the control repo as well.

### Release a build

The build's page shows the tag under **Release this build**:

```powershell
git tag v1.4.12.7 <commit>
git push origin v1.4.12.7
```

The tag needs the full version with its build number, so the repository needs a [version file](#versions). The server notices the tag with the webhook or the next [check](#webhooks-and-polling). If the commit has no build yet, it is built first.

- **What runs:** Signing stages, stages that take a dependency whose released package differs, and the stages that depend on either. The rest is taken from the build. A pipeline that signs nothing runs nothing.
- **Dependencies:** Each package the build consumed must be released to the same profile. Until then the release waits, names the ones that are missing, and goes on once they are released.
- **The version is locked:** A released version label never moves to another commit, and `cicd package label` refuses released packages.
- **Consumers do not see releases:** Ordinary builds keep getting the packages of ordinary builds. To consume a released one, pin its `sha256:` digest.
- **Builds can be promoted while their outputs exist.** `artifact_retention_days` limits that; see [Data cleanup](#data-cleanup).

### When a tag does not release

The main page lists tags that are waiting, were refused or failed, with the reason. After fixing the cause, press **Retry**, or delete the tag to dismiss it. A branch pushed after its tag is one such cause: the commit was not on an eligible branch yet.

A tag can also wait for a build that is blocked, for example on a package that is not published. Retry that build on the same page; the release then goes on by itself. Dismissing the build stops the release as well.

| Case | What happens |
| --- | --- |
| The tag was pushed while the server was down | It is released once the server is back: every start checks all repositories |
| A webhook was lost while the server ran | The tag is noticed by the next regular check, within the hour unless `--poll-interval` says otherwise. To be quicker, redeliver the webhook |
| The tag existed before `tag` was set or changed | Nothing; delete it, wait for a check, and push it again |
| The database was lost | All present tags count as existing, as above |
| The tag names another version than its commit has | It is refused, with the right tag |
| The tag is moved or deleted after a release | The release stays; its package page says so |

Without a webhook, wait for a check between deleting a tag and pushing it again. Otherwise the same tag on the same commit looks unchanged.

Whoever runs the server can also release without a tag, for example again after renewing a certificate. The run ID is on the build's page and in `cicd runs`:

```powershell
cicd -w <workspace> promote <run-id> production
```

## Data cleanup

Data past its retention is cleaned up only by the `maintenance` component, which `cicd serve` with no component names includes, so a single-user setup needs nothing more. It cleans up when it starts and then every `maintenance.interval` (default `24h`), and logs one `[maintenance]` line per kind of data. Activity is also cleaned up every hour in between, without a line. A failed kind is logged and tried again next time. Other commands, including startup, never clean up.

| Kind | Retention setting | Default |
| --- | --- | --- |
| `build_history`: completed runs, their stages and stored outputs | `artifact_retention_days` | kept forever |
| `credential_audit`: change events, routine resolves and their daily rollups | `credential_audit` (see [Credentials](#credentials)) | 365 / 30 days |
| `reliability`: the daily counts of the [reliability summary](#reliability-summary) | `reliability.retention_days` | 180 days |
| `operational`: control-repo update events; health rows of workers and components that are no longer checked; finished queue jobs and webhook delivery IDs | `operational.events_days`, `worker_days`, `queue_days` | 90 / 7 / 30 days |
| `activity`: the events on the [Activity page](#activity) | `activity_retention` | 6 hours |
| `stage_images`: stage images in the local Docker engine that no build has used for a while | `docker.unused_image_days` | 30 days |

**Stage images.** Every build records the images it uses, and cleanup removes the names no build has used for `docker.unused_image_days`; a build that needs one again builds it again. Only names recorded in this workspace are ever removed, so your other images are safe, and so are stage images from before this was recorded: remove those yourself with `docker image rm`. Cleanup never starts Docker and never forces a removal. Images whose engine is not running, or that a container still uses, are tried again next time. Copies in a registry are not touched; set retention there. Run maintenance on the machine whose engine builds the images: elsewhere there is nothing for it to remove.

**Build cache.** Docker cleans up its own build cache. The standalone image limits that cache to about 10 GB through `/etc/docker/daemon.json`; mount your own file there to change it. Without a limit, Docker lets the cache use most of the disk. On your own Docker engine, set the same `builder.gc` options yourself.

For a larger deployment, run maintenance on its own instead: `serve maintenance` as a separate process with the same workspace, or `cicd -w <workspace> maintenance run` from a scheduler (cron, a Kubernetes CronJob), which cleans up once and exits non-zero if any kind failed. Then start the other processes with their components named, so they leave maintenance out. Running it in more than one place is harmless but redundant.

An organization that cleans up data with its own tooling can turn off any kind here:

```yaml
# config.yaml
maintenance:
  interval: 24h                     # a Go duration, at least 1m
  external: [build_history]         # build_history, credential_audit, reliability, operational, activity, stage_images
operational:                        # each a positive number of days, or never
  events_days: 90
  worker_days: 7
  queue_days: 30
activity_retention: 6h              # hours or days, such as 12h or 7d, or never
docker:
  unused_image_days: 30             # a positive number of days, or never
```

A kind listed in `external` is never deleted by this application; each run logs that it was skipped. What external tooling may delete from `<workspace>/data.db`:

| Kind | Rows | Age column |
| --- | --- | --- |
| `build_history` | `runs` whose `finished_at` is not 0, and the `stage_runs` and `run_packages` rows with the same `run_id` | `runs.started_at` |
| `credential_audit` | `credential_events`; `credential_usage` | `occurred_at`; `day` (`YYYY-MM-DD`) |
| `reliability` | `reliability_daily` | `day` (`YYYY-MM-DD`) |
| `build_history` (files) | `<workspace>/artifacts/<run-id>/`, each run's stored stage outputs | the `runs` row's `started_at`; delete the directory with its run |
| `operational` | `events`; `worker_health`; `build_queue` rows with status `succeeded`, `failed` or `cancelled`; `webhook_deliveries` | `occurred_at`; `last_seen_at`; `finished_at`; `received_at` |
| `activity` | `activity` | `occurred_at` |

Columns whose names end in `_at` are whole numbers: milliseconds since 1970 in UTC, or 0 for none.

Tooling that deletes `runs` rows should delete the run's artifacts directory too, or it stays on disk. Never delete a `runs` row whose `finished_at` is 0, or a queued, running or blocked `build_queue` row: those are builds in progress. Deleting runs also deletes the failure details on them; the reliability summary keeps its counts. Published packages live in the package store, not the database, and are not part of any kind.

### Deleting build history by hand

Cleanup is an administrator CLI operation. The UI has no delete action or role-based permissions. The workspace defaults to `CICD_WORKSPACE`; run `cicd runs --help` for syntax and examples.

```text
cicd -w <workspace> runs delete <run-id>     # one completed run and its stage outputs; packages are kept
cicd -w <workspace> runs clear               # all completed runs; asks for confirmation
cicd -w <workspace> runs clear --yes         # same, without the prompt
```

Active runs are preserved and cannot be deleted individually.

For local development, stop the server and run `.\clean.ps1`. It deletes the database and all stage outputs of the local dev workspace (`.dev\local`) with no prompt, or with `-Kubernetes` those of the other one (`.dev\kubernetes`). Packages, credentials, clones and `config.yaml` stay. `-Prompt` asks for confirmation first.

### When the database is from another version

Until the first release, a new version may not be able to use an existing `data.db`. Every command that needs it then stops with an error that says so, and leaves the file alone. Stop everything that uses the workspace, delete `<workspace>/data.db`, and start again. Build history, the queue, the reliability summary and the audit trail start empty. Packages, credentials and settings are stored elsewhere and stay; the package index is filled again. Stage outputs of the forgotten runs stay in `<workspace>/artifacts/`, where nothing will clean them up, so delete what is in that directory too. In a dev workspace, `.\clean.ps1` does both.

## Operational information

The Status tab (`serve status`, at `/status`) gives an out-of-the-box view of the running server:

- the control repository in use, at the top, with links to it and to the commit in use,
- which components are online,
- queue state, queue wait time, and build start patterns,
- the ten most recent control-repo update events.

| Component | Online means | Checked |
| --- | --- | --- |
| Control repository | The last sync worked. Shown in its own section above the component table. | At startup, once per `--poll-interval` and on a webhook for it |
| Build workers | At least one worker is ready to take builds | Every 15 seconds |
| Build agents (Kubernetes) | The cluster answers and the server may create, get, delete and exec into pods in the builds namespace. It does not check that a node exists for a platform. | Every minute |
| Image builder, Linux and Windows (Kubernetes), or Build agents, Linux and Windows (Docker) | The Docker engine for that container OS answers | Every minute |

**Offline** is a fault, with the error beside it. **Not available** is something this installation does not have, such as Windows containers on a Linux server; builds that need it are blocked. **No recent check** means that whatever checks the component has stopped. The checks never start or change anything. The registry that stage images are pushed to is not checked.

The checks are shared through the workspace database, so separately running worker and status components report the same thing. When several machines run workers, each one's checks are shown. A worker counts as gone after 45 seconds without a check-in. `/api/status` also lists the individual workers.

### Activity

The Activity tab (`/activity`, part of the `status` component) shows what the system is doing as it happens:

| Component | Events |
| --- | --- |
| `server` | An instance started, with its version and components, or stopped |
| `webhook` | Each push that arrived, and why one was not handled |
| `queue` | Builds and releases that were queued, or already were; blocked builds retried or dismissed; builds cancelled |
| `git` | Clones and fetches: what for, how long they took, and failures |
| `poll` | One line per round of checks, repositories that could not be checked, and control-repo updates |
| `worker` | Builds started and how they ended, with a link to the build; workers that can or cannot run builds |

Above the events, **Right now** lists what is going on in all servers, the oldest first, with where it runs and for how long: builds (with the worker that has them, and a link to the build page) and clones and fetches that take longer than about a second. Beside the heading is how many builds wait for a worker. The filters do not apply to it. When a server is killed, its clones and fetches disappear after 30 seconds, and its builds when their lease ends. Servers on several machines need clocks that agree within a few seconds. Work that only waits, such as repositories still to be cloned, is not listed; the line of each round of checks counts those.

- **Live:** the page asks for new events every two seconds while its tab is visible. The newest events are at the top, and the page stays there unless you scroll down; **Pause** holds it still.
- **Links:** a repository's name opens its entry in the control repo's `repositories.yaml`, at the last commit fetched from the control repo's host. A commit opens on the service that hosts the repository. What a finished build says opens the build's page, where a failed stage and its logs are open already; a job that failed before a build was recorded has no page, and a server without the `ui` component has no build pages to link to. An update of the control repo opens its changes. For hosts whose links do not work, see `source_links` above. A `status` process of its own needs a checkout of the control repo in its workspace for the first kind, and does not update that checkout itself.
- **Filters:** component, instance (the host name; on Kubernetes, the pod), a part of the repository's address, and only problems. The page's address keeps them, so a filtered view can be bookmarked. **Load older**, below the events, goes back in time.
- **Who can see it:** everyone who can open the Status page. There are no roles yet, and it shows every repository. To restrict it, run `status` as its own process and limit who can reach that address, or set `CICD_AUTH_TOKEN`.
- **How long:** events are kept for `activity_retention` in `config.yaml`, 6 hours by default. Raise it before you need it (for example `activity_retention: 7d`): what was removed does not come back. The `maintenance` component removes older events every hour, so without that component they stay.
- **Same as the console:** each event is also a line of the server's log, except that the log shows the rounds of checks and the workers' readiness in its own form. Other log lines, such as releases and cleanup, are not on the page yet.
- **If saving fails,** builds and webhooks go on, and the log says that events are missing on the page.
- **No secrets:** credentials are removed from error texts. A failed build shows only its stage, step and exit status; its page has the output. Requests with a wrong webhook signature are recorded at most once a minute, with a count.
- **From the command line:** builds and refreshes started with commands such as `cicd run` are not recorded.

The design favors useful built-in views with clean reporting boundaries. Future integrations, such as exporting operational data to Splunk, can build on these without delaying current features or requiring users to assemble a monitoring stack.

## API reference

The UI component serves an OpenAPI 3 description of the HTTP APIs the web UI uses at `/api/openapi.json`, and a Swagger-style browser at `/api/docs` (the **API** tab). The page lists each endpoint, marks the ones the shipped pages call, shows parameters, request bodies, and responses, and can send requests with an optional bearer token. It is self-contained and loads no external assets. The description is maintained by hand in `internal/web/assets/openapi.json`; update it when changing routes in `internal/web`.
