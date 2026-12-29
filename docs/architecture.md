# Architecture and delivery plan

This is the working plan for the CI/CD tool. It records intended boundaries and an implementation sequence, not a promise that every optional capability belongs in the first release. See [requirements.md](../requirements.md) for confirmed requirements and unresolved decisions.

## Direction

Use Go and a modular monolith for the first release. Keep a single core application and expose it through a CLI and a web UI/API. In local mode, the CLI starts or operates the local service; hosted mode runs the same application services behind a web endpoint. Avoid splitting services until scale or deployment needs justify it.

Use a Git-backed **control repo** as the source of truth for platform, infrastructure (when colocated), and reusable pipeline configuration. The database is a rebuildable index/cache. External edits are synchronized into the local checkout at startup and on control-repo push webhooks, using fast-forward-only updates. Tool-authored changes are committed and pushed to the remote; failed pushes are reported without discarding the local commit.

Prefer interfaces at boundaries with independent lifecycles or external dependencies:

- Source control and webhook providers.
- Configuration loading, validation, and Git write-back.
- Persistence/cache.
- Build execution/scheduling backends (local Docker, Kubernetes, and registered worker agents).
- Container image builders (local Docker, remote service, and worker-pool implementations).
- Container image building and registry access.
- Artifact packaging and storage.
- Secret resolution.

Keep the stage graph, pipeline validation, build/run state transitions, and configuration rules independent of Docker, Kubernetes, and provider SDKs. CLI and web endpoints should call the same application services.

Keep repository operations Git-centered and hosting-provider-neutral. A Git adapter owns local clones or mirrors, remote fetches, ref enumeration, and commit availability. A hosting adapter (GitHub first) is limited to provider-specific webhook authentication, validation, delivery metadata, and translation into a neutral trigger request; it must not become the source of branch/head metadata or implement build orchestration. It also supplies the host's commit-page URL format, which `internal/sourcelink` combines with any `source_links` patterns from the control repo.

## Product name

The product will be renamed. `internal/product` is the only Go source of the name, the display name, the environment variable prefix, and what derives from them (pipeline path, default image prefix, Docker context); a test fails if the name is typed elsewhere in `cmd/` or `internal/`. Internal identifiers do not carry the name, so a rename leaves them alone: the database (`data.db`), the container inbox (`/inbox`, `C:\inbox`), image labels, and the Go module (`app`). Scripts, the release workflow, `cmd/`'s directory, and documentation still spell the name and are changed by hand at rename time.

## Local service composition and UI roles

Keep the regular UI focused on the user-facing build and repository experience, and keep administrator operational reporting as a distinct Status interface. `serve status` includes the page and its API by default; `--status-surface api` and `--status-surface page` allow either surface to run separately. Page-only mode requires the URL of another server's status API (`--status-api-url`) and proxies requests server-side; an upstream bearer token is supplied through an environment-variable reference, not exposed to browser code, and requires HTTPS plus local proxy authentication. The `serve` command supervises the UI, packages, status, webhook, polling, worker, and maintenance components: with no component names it starts all available components, skipping only the webhook listener with a warning when the control repo names no `internal_credentials.webhook_secret`. Explicitly selecting `webhook` without a secret is an error; do not start an unauthenticated listener. With one or more names, `serve` starts exactly that selection. HTTP components share one listener; the regular UI and its API use `/` and `/api`, the packages component takes `/packages` and `/api/packages` from it, status uses `/status` and `/api/status`, and the webhook uses `/github/webhook`. When both UI surfaces are active, both pages provide navigation between them. The components remain independently selectable so users can run only the processes they need.

Keep destructive build-history cleanup in the administrator CLI rather than the UI while authorization remains a shared bearer token without roles. Individual deletion and bulk cleanup remove only completed run records, their stage records, and artifact directories scoped to each run ID, never published packages; bulk cleanup requires confirmation unless explicitly bypassed for automation. Active runs are preserved.

## Live page updates

Pages poll; the server does not push. The UI and the workers may be separate processes that share only the database, so a push channel would have to poll it too. `web.ResponseCache` answers every watcher of an address from one copy for a second, with an ETag so that an unchanged copy costs a 304. Database reads therefore grow with the number of builds being watched, not with the number of watchers. Live log streaming is deferred; it should fetch appended output rather than rewrite or resend whole logs.

## Package pages

The package pages read the package store, not the database index, because other workspaces may publish to a shared store. Listing packages reads owners and labels only. A package's page reads every version's manifest to order them by publish time; a store with very many versions of one package would need that order indexed. Consuming builds come from this workspace's run records. Downloads serve only files listed in a version's manifest. A version is stored as loose files or one archive, recorded in its manifest; `Entry.walk` is the one reader of every form and checks each file it reads against the manifest; a download of a damaged file fails before it completes. A stored archive or cached zip sent whole is not rechecked. `packagestore.Limiter` bounds the zips compressed at once; a streamed zip holds its turn only while compressing.

## Web page layout

All top-level web pages (Builds, Packages, Reliability, Credentials, API, Status) and the repository page share one layout defined in `writeNavigation` in `internal/web/pages.go`: content width, margins, and reserved scrollbar space, emitted together with the tab bar. Individual pages style only their own content and must not set `body` width or margins; otherwise the content visibly jumps when switching tabs. `TestPagesShareLayoutSoTabSwitchesDoNotJump` guards this.

## Built-in operations information and future observers

Provide a useful out-of-the-box operations view for administrators, separate in purpose from host CPU/memory monitoring. The first view reports application-instance state from persisted operational data: queue depth and status, queue wait time, and build start patterns. Persisted run start times provide day/hour trends across builds; queue enqueue and first-start timestamps provide queue-time samples. Presentation uses UTC and currently covers the most recent 30 days.

Keep collected operational facts in the application and expose them through a small reporting interface so later observers can consume the same data (for example, a Splunk exporter) without coupling storage or build execution to a particular monitoring product. Do not build a generic plugin framework or delay built-in usability before concrete observer requirements exist. Prefer simple built-in experiences for current needs, and add extension points only as integrations become specific.

## Initial setup and runtime configuration

Launch the compiled executable with `-w`/`--workspace <path>` or `CICD_WORKSPACE` (`cicd -w <workspace>`); the option takes precedence. Every command takes the workspace the same way; there is no positional workspace. This workspace is the single root for local runtime persistence and can be a mounted volume in a container deployment. The first launch prompts for the Git-backed control repo (existing checkout or new local repo) only when the workspace config does not already select one. There is no separate `init` command. Public repos need no Git credentials; private repos use the configured Git credential helper or a secure credential reference. Avoid requiring users to configure infrastructure before they use local mode.

Support settings from CLI flags, environment variables, and `config.yaml` under the workspace. Recommended precedence is CLI > environment > workspace config file. Prompt only when a required value is still missing at the point it is needed. Save non-secret choices in the workspace config so subsequent launches can proceed without repeating setup. Keep machine-specific connection settings outside the control repo; only product/workflow configuration belongs in that versioned repo. Tool-authored control-repo edits require Git commit identity and remote write access. Never save raw tokens, passwords, or other secret values in ordinary configuration. Use environment/secret references or a secure credential store; the initial secure interactive credential-store integration remains an open choice.

Settings have two owners (see "Settings ownership" in the requirements). The deployment, through flags, the environment and the workspace `config.yaml`, owns the server's resources and how long data is kept; the control repo owns what is built and how. Where the control repo may also set a deployment setting it can only narrow it, and `config.Narrow` is the single place that rule is applied: it takes the deployment's value and source, the control repo's value if any, whether the deployment locked the setting, and how to compare two values, and returns the effective value, its source and a note explaining an unused control-repo value. Callers log the note once rather than on every use.

Retention is applied in one place, the `maintenance` serve component (`internal/cli/maintenance.go`), never as a side effect of startup or other commands. It runs a list of cleanup tasks, one per kind of data, each skippable through `maintenance.external` for organizations whose own tooling cleans up. It is part of an all-components `serve`, can run as its own process, and has a one-shot form (`maintenance run`) for external schedulers. Every task is idempotent, so running it in two places at once costs time but does no harm.

Docker does not record when an image was last used, so the build service records each image reference in `stage_images` before it looks the image up. Cleanup deletes an expired record first, in a statement that fails to match if a build has just renewed it, and only then removes the image; a failed removal puts the record back. It trusts only these records, not image labels, because an image built `FROM` a stage image inherits its labels. The build cache is left to the engine's own garbage collection, limited in the standalone image, because a shared engine's cache also serves other projects.

Distribute Go release builds as platform-specific compiled executables; running the application must not require Go to be installed. Building from source requires the Go toolchain.

Container images are published per deployment shape, each under its own name. The first, `cicd-standalone` (`docker/standalone/`), is the server and a Docker engine in one privileged container. Its entrypoint starts `dockerd` on the container's unix socket only, waits for it, then runs `cicd serve`, and stops both when either exits. Running the engine inside the container (rather than mounting the host's socket) keeps local Docker execution unchanged: stage workspaces are bind-mounted from paths the engine can see, which a host socket would not, and Kubernetes nodes no longer offer a Docker socket anyway. The version comes from `VERSION` and is embedded with `-ldflags`, so a running server reports what it is.

For target repos, request read access only as needed for private source. Request remote write permission only if the high-level workflow controller is configured to create Git tags; ordinary build execution does not need it. Keep tag creation behind an explicit workflow capability and use the narrowest available permission.

Workspace-local defaults:

- Config: `<workspace>/config.yaml`.
- Artifact storage: `<workspace>/artifacts`.
- Metadata/cache database: `<workspace>/data.db`, created on first launch. PostgreSQL may be selected for shared or hosted installations.
- Build execution and image building: detect Docker and use its local daemon/image store by default. Check both executable and daemon availability and report actionable errors only when a requested operation needs Docker.
- Webhook endpoint: construct and print `<base-url>:<port>/WEBHOOK_PATH` at startup, where the base URL and port come from infrastructure configuration. Do not ask the user to invent or enter the URL during application setup. A loopback URL is not reachable by a remote Git host; explain that infrastructure must expose it through routing, a reverse proxy, or a tunnel.
- Webhook authentication: support an optional provider webhook secret where required. Generate or accept it through a secure input path, retain only a secure reference, and resolve it at runtime; never write it to ordinary config or logs.
- Local UI/API: bind to loopback by default. Require explicit configuration and appropriate authentication/TLS protections before exposing it beyond the local machine.
- Local capacity: use conservative default build concurrency and make disk usage/retention visible. Do not silently delete artifacts.
- Conditional integrations: prompt for registry credentials, proxy/custom CA settings, PostgreSQL, Kubernetes, or worker registration only when the chosen workflow requires them.
- Kubernetes and remote worker pools: optional advanced configuration, requested only when the user selects those backends.

A server that starts with no control repo (no path and no URL) and runs the `ui` component serves a setup page in place of everything else: the HTTP server keeps its port while its handler is swapped from the setup handler to the full one, once the submitted URL is cloned, validated and saved to `config.yaml`. The components that need the control repo are built only then. This keeps a container deployment headless: it can start with nothing but a workspace volume, or with `CICD_CONTROL_REPO_URL` set.

The workspace path is provided with `-w`/`--workspace` or through `CICD_WORKSPACE`. The setup flow should be resumable: gather settings incrementally, persist safe selections in the workspace, and validate a configured backend when it is first selected or used. Do not silently substitute a backend when configuration is invalid.

## Main runtime flow

1. On startup, open the workspace selected by `-w`/`--workspace` or `CICD_WORKSPACE`, load its local settings, and prompt for a local control-repo location only when not configured. If that location is not a Git checkout, request a remote URL and clone it there.
2. Load and validate control-repo configuration. Report path-qualified errors before enabling builds.
3. Register a target Git repo through the provider-neutral Git adapter. Fetch remote refs into its local repository and refresh the rebuildable branch/head cache.
4. Receive a manual or provider webhook trigger. For a control-repo push, synchronize the local control checkout fast-forward-only. For a target-repo push, authenticate and validate the event, translate it to a neutral request, refresh local Git refs, ensure the event commit is available, and trigger the build. Deduplicate deliveries where possible.
5. Resolve the target pipeline and any control-repo business-logic pipeline; construct a validated dependency graph, including cross-repository build/artifact dependencies.
6. Resolve all immutable inputs into a build-input manifest, including source revisions, all non-secret declared input parameters, and upstream artifact digests with producer provenance. If a version string is injected into build steps or binaries, include its resolved value. Derive build uniqueness from this complete input set, while assigning each execution its own run identity. Never include secret values in manifests or fingerprints.
7. Record and enqueue the request, then return promptly to the UI/API caller; do not wait for image preparation or pipeline execution.
8. A resource-aware scheduler dispatches eligible work at a pace supported by available capacity. Workers observe execution and report progress/results asynchronously.
9. Ensure required stage images exist or request a rebuild through the selected image-builder backend.
10. Run each stage in an isolated container through the selected execution backend (local Docker by default, Kubernetes or registered workers when configured) after its dependencies complete. Transfer only declared inputs and outputs.
11. Publish declared packages to the package store, then move version labels. Keep the local filesystem store available for local use.
12. Persist state and searchable metadata in the cache; present logs, stage outcomes, artifacts, and run details in CLI/UI without tying request latency to job progress.

## Configuration and pipeline design

Keep target-repo pipeline files small: stages, dependencies, execution environment, steps, declared files, and artifact selection. Put infrastructure, artifact destinations, container build mechanics, credential references, and organization-specific reusable logic in the control repo or external services.

See the root [examples.md](../examples.md) for the working pipeline example. Keep the example's semantics aligned with this architecture and [requirements.md](../requirements.md); mark unresolved syntax as provisional and update these documents together when the model changes.

The pipeline schema version is optional: omission means version 1. Require an explicit version only for a later breaking schema when it cannot be inferred automatically.

Model the pipeline as a directed acyclic graph. Validate missing dependencies, cycles, invalid paths, and incompatible artifact declarations before scheduling. Execute one stage per isolated container. A stage receives a fresh checkout plus only its declared inputs; it exports only declared outputs. Use a workspace outside the repository checkout, with a proposed structure of `source/`, `inbox/`, `outbox/`, and `scratch/`.

Record each stage as four ordered phases: **container setup** prepares the isolated source, looks for the image by its name, builds only when it is absent, and starts the container; **inbox transfer** copies declared upstream artifacts into the running container as read-only inputs; **stage run** executes user-configured steps in that container; and **output stashing** collects and stores declared outbox files before removing the container. Persist phase status, timing, useful detail, and any error with the stage result. Present failures under their owning phase so image lookup/build errors (including invalid Dockerfiles) are not confused with user build-step failures. Final pipeline artifact/package collection is reported separately as artifact stashing.

Collected output is stored per phase on the stage row: image build output, inbox and outbox file listings, and build-step output. It is written when its phase finishes (there is no live streaming yet), keeps at most the last 1 MiB of each phase with a visible truncation notice, and is removed with its run. Run listings omit it; clients read one stage's logs at a time.

## Version resolution

Built; the decisions are in [requirements.md](../requirements.md) under "Versioning, signing, promotion and storage policies".

The orchestrator resolves the version before any stage runs, from the commit alone: it reads the target repo's version file (major, minor, hotfix) at the commit and applies the repository's versioning type from the control repo (only the built-in type exists). The built-in type appends the version height, computed through the Git adapter (`Git.BuildVersion`) from the local mirror: it walks the first-parent line with one `git cat-file --batch` process, reads each commit's version the way a build would (its pipeline's `versioning.file`, or the default), and counts commits until the version differs. The pure counting lives in `internal/version`, tested with fakes. The resolver is a pure function of the commit's tree and ancestry: it never reads the branch, tags, the clock or the database, so the result can always be recomputed and a commit has one version on every branch. It returns several forms (numeric and full, names open), which are exposed to steps as expressions and recorded in the input manifest (`internal/build/manifest.go`).

## Signing, promotion and storage policies

Signing stages and the profile and label sets of the package store and promotion are built; storage policies are designed only. Each piece fits an existing boundary:

- **Signing stages:** A `sign` stage is a node in the stage graph like any other, so dependency ordering, inbox and outbox transfer, and failure attribution are unchanged. The build service executes it by starting the signer container that the control repo gives the stage's certificate ID, through the execution backend, with the files from the `from` stage, the list to sign, and the real certificate's name and the credentials for the profile, resolved by the existing credential resolver. Build-step containers never receive those credentials. After the signer exits, the service checks that only the listed files changed and only allowed files were added, then stores the outbox as for any stage. Built in `internal/build/signing.go`, apart from the code of ordinary stages, because a signer holds credentials, sees no source and has its result checked. The settings and their lookup are in `internal/signing`. A backend takes part by implementing `build.WorkspacePlacer`, which puts the files where the signer wants them, or says why it cannot run that signer, which holds the build. Docker and Linux pods do; Windows pods do not. The signer's whole directory comes back through `CollectOutbox`, because a pod changes its own copy. In a pod the command runs as any stage's steps do, and the pod is recorded as a detached stage so that it is removed after a crash, but it is never continued: signing is short and runs again, with the finished stages kept. A run whose earlier stage is continued looks its certificates up again and goes on only if its build identity is still the same.
- **Profile resolution:** The signing profile and each certificate ID the pipeline uses are resolved once per run, before any stage, alongside package dependencies. An ID is looked up in the repository's registration: its own certificates, then the shared ones it lists. For each, the signer image digest and any public certificate fingerprint go into the input manifest. The signer's build context is copied into the run under the control checkout's lock, so a sync cannot change it halfway. An ID that is not defined there, or has no entry for the profile, blocks the job like an unresolvable dependency.
- **Promotion:** A promotion is a run of its own that names the original run (`internal/build/promote.go`). Planning picks the stages to run again: signing stages, stages that take a dependency whose released digest differs, and everything that depends on either. The others are recorded as kept, with their outputs copied from the original run's stored stage outputs. The set is closed downstream, so the kept stages always come first and the run continues from them the way an interrupted one does. Dependencies are found through the store's lineage, never by label: the released package is the one promoted from the exact entry the original run consumed. `CheckPromotion` makes the same preparation without starting anything; the CLI and the release tags call it first, so a refusal (`ErrPromotionRefused`) reaches whoever asked. The run identity is a manifest with the original identity, the profile's signing inputs and the released dependency digests; a promotion only ever reuses or continues runs that promoted the same build. A promotion takes the commit's slot in the queue, but is left out of the commit's status.
- **Release tags:** `internal/release` starts promotions from Git tags. Whenever a regular check or a webhook has brought a local mirror up to date, its tags are compared with the ones recorded in the database (`release_tags`), so it depends on no event being delivered; a webhook only makes it sooner. A loop then moves the waiting tags on, using the database alone, so its cost does not grow with a Git process per repository. Each tag is a small state machine: waiting, promoting, released, refused, failed, deleted, or existing for tags that were there before the pattern. Every change is saved only if the record is still as it was read, so two servers do not both release. A changed pattern forgets the tags and starts from the present ones. If the database is lost, all present tags count as existing: nothing is released twice, and a tag missed meanwhile has to be pushed again.
- **Package store:** Each version's manifest records its signing profile and label set (built, see "Execution backends" below) and, for a promotion, every package it was promoted from with the runs, tag, trigger and time (`promoted_from`). The store is the source of truth for this, so it survives a rebuilt database. `ReleaseLabel` sets a release's version label, moving it only within the same commit; `SetLabel`, behind the label command, refuses promoted packages.
- **Storage policies:** A storage policy selects a package store and a retention. Because placement is not a build input, a policy change never changes an identity. When ref refresh finds that a commit is now reachable from a branch with a more durable policy, a placement job moves or copies its packages and extends their retention; if they are gone, it queues a build. Retention removes packages through the same path as the planned explicit removal command, so labels and consumers see one removal behavior.

Suggested build order now that versioning, signing stages and promotion are built: storage policies, which depend on the remote store design (requirements open question 5).

## Container image building

Keep image construction behind an `ImageBuilder` boundary, distinct from the stage execution scheduler. The first implementation should detect the Docker executable and use the Docker CLI to build into the local Docker image store. Finding the executable is not enough: verify that the Docker daemon is reachable, make one bounded best-effort attempt to start Docker Desktop or the relevant Docker service, then report a clear, actionable error with platform-specific recovery steps if it remains unavailable. Do not silently switch to another builder or container mode. Future adapters can submit work to a worker pool, remote build service, or another compatible technique without changing pipeline planning or image identity.

Image identity is a SHA-256 of the Dockerfile contents and the target platform; the build context is deliberately excluded (see requirements.md). Images are reused within one repository. The reference is both the human-readable name and the lookup key, so the same scheme works against a remote registry, which cannot search by label:

```text
nested  cicd/mrdalrymple/cicd.project-app/linux:linux-amd64-6f02c1e39a12
flat    acme/mrdalrymple_cicd.project-app_linux:linux-amd64-6f02c1e39a12
single  acme/ci:mrdalrymple_cicd.project-app_linux-linux-amd64-6f02c1e39a12
```

The layout (`images.layout`) describes what a registry allows rather than which registry it is, so new registries need no code. Only the default looks at the host: a Docker Hub prefix is `flat`. Docker Hub references are written without `docker.io/`, the only form the local image store matches.

`internal/imagename` derives and validates the parts. The build service gets the prefix, layout, and repository path through its `ImageNamer` boundary, which the control-repo checkout implements from `repositories.yaml`, so naming policy stays out of target repositories apart from the optional `container.name`. A build fails at container setup when no control repo is configured. The local Docker adapter checks with `docker image ls --quiet <reference>`.

When the built commit is the current head of the remote's default branch, the image is also tagged `latest-<os>-<arch>`, whether it was built or reused. The Git adapter reads the default branch from the remote on each refresh.

Each build applies `org.opencontainers.image.source`, `org.opencontainers.image.revision`, `pipeline.dockerfile-path`, and `pipeline.dockerfile-hash` labels. Never put credentials or secret values in image names, tags, or labels.

The local Docker backend produces images only in the local daemon's store. A remote/worker-pool backend must define how images become available to stage execution (for example, publishing to a configured registry); do not assume one worker's local image store is visible to another.

The local Docker adapter supports separate Linux and Windows contexts. Configure context names in workspace `config.yaml` as `docker.contexts.linux` and `docker.contexts.windows`, or override them with `CICD_DOCKER_LINUX_CONTEXT` and `CICD_DOCKER_WINDOWS_CONTEXT`. Without explicit names, probe Docker contexts for a reachable daemon whose reported server OS matches the stage; prefer the current context if it matches, and report ambiguity rather than guessing. Route every operation through `docker --context`; never use `docker context use` or switch Docker Desktop modes. Startup is best-effort only for recognized local endpoints. A generic worker readiness check succeeds when at least one configured/discovered engine is ready; each stage independently checks its selected OS engine. Windows stages run PowerShell commands. Each stage gets its own source copy and inbox directory on the host, bind-mounted into its container (the inbox read-only), so nothing is shared between stages. Mount paths are resolved by the daemon, so only engines on the service machine are accepted (`unix`, `npipe`, or loopback `tcp` endpoints); paths are translated with `wslpath` for the WSL-hosted engine. On Linux hosts, files written by the container are given back to the owner of the workspace before they are read or removed.

All queued build producers share a pipeline-validation queue wrapper. Before inserting a manual, webhook, or polling request, it ensures the exact commit is available, checks out that commit, parses `.cicd/pipeline.yaml`, and verifies each stage's Dockerfile and build-context path. Missing or invalid definitions are returned to the caller as validation errors instead of becoming failed worker jobs. Polling records an invalid immutable head in its snapshot after reporting the error, avoiding repeated validation on every interval; a later commit is still checked.

## Target operating system and architecture

Represent a stage's target platform (at least OS and CPU architecture) separately from the controller's host OS. The resolved platform is an input to image building and a scheduling constraint for the selected execution backend. Local Docker is the default and should build/run Linux containers on supported Windows or Linux hosts. Windows container builds require a Windows-capable Docker host; a Linux-hosted controller or Linux Kubernetes worker cannot build Windows container images.

Docker Desktop for Windows switches its active daemon between Linux and Windows containers; it does not provide both engines concurrently. Never switch modes automatically while scheduling work. Concurrent mixed-platform execution on one Windows machine requires two independently running, addressable engines or another compatible worker/backend for each platform. `setup docker` provides them: Linux on a Docker Engine in WSL 2, Windows on Docker Desktop's engine when Desktop is installed, otherwise on a Docker Engine for Windows (the `cicd-docker` service with its own named pipe and data directory, kept apart from Desktop and from any other `docker` service). The choice is saved as `docker.engine` so the runner starts and describes the right engine. The Windows engine is unverified end to end. The local Docker runner can route to two named contexts, but users must provide independently running engines; configuring two context names that point to the same Docker Desktop daemon does not make both operating systems available at once.

Installation stays outside the program. `internal/dockersetup` checks (WSL distro state, Docker contexts, installed services, probing) and does only what leaves software alone: it creates Docker contexts, saves the settings, and switches Docker Desktop to Windows containers behind a prompt. Everything that installs or configures an engine is in `scripts/`: `setup-docker.sh` (a Linux host, or with `--listen-tcp` the engine inside a WSL distro), `setup-docker-wsl.ps1` (runs it in the distro, no Administrator needed) and `setup-docker.ps1` (Administrator: WSL, `docker.exe`, the native Windows engine). When something is missing, setup returns an error that carries the exact script command instead of acting. A partly finished native setup returns what is ready (`Result.Pending` carries the remaining step) so the ready engines are saved and the exit status still reports it as unfinished. Docker Desktop detection is one function shared by setup and the runner.

Diagnostics are a separate, read-only path: `Diagnose` (shown by `status agent`, one category of the top-level `status` command, which reports every category when none is named) reports installed software, WSL state, Docker contexts and saved settings. It asks the runner's own engine selection (`DockerCLI.ResolveEngine` and `InspectContexts`) which engine a build would use, so a report cannot disagree with a build, and those methods never start an engine or hold a WSL distro. It also does not probe a stopped WSL distro, because looking inside would start it.

### Execution backends

`build.Docker` and `DockerCLI.ForPlatform` are the boundary between scheduling and where a stage runs: the build service asks for readiness, an image, a container, an exec and a removal for a target platform, and does not know it is talking to a local engine. The interface is split into `ImageBuilder` (`ImageExists`, `Build`, `Tag`: the agent builder) and `StageRunner` (readiness, `Start`, `Exec`, `ReleaseWorkspace`, `CollectOutbox`, `Remove`: the agent), and the local Docker engine provides both. A Kubernetes backend is a second `StageRunner`, selected by `execution_backend: kubernetes` and paired with Docker for the images by `execution.Cluster`, because a cluster cannot build images and Windows container images cannot be built in one. It is the intended route to a Linux-hosted service that also runs Windows stages (Windows nodes), and to larger deployments. A Linux host with the Docker backend runs Linux containers only. It uses `kubectl` like the Docker backend uses `docker`, pins `--context` and `--namespace` on every call, and never creates a namespace or changes the kubeconfig.

The first Kubernetes implementation does not follow the clone-in-pod recommendation under Phase 3 below. The build service prepares each stage's source and inbox on the controller, so `Start` copies them into the pod with tar and `CollectOutbox` copies back only the files the stage declared as outputs; the logs are read from a file in the pod, and a failed stage copies nothing back. That needs no Git credential in a pod and fits the existing service, but it requires the controller to hold the source and does not suit a hosted controller, where the recommended design is still the one to build. Treat it as a stopgap. It is an implementation choice, not a confirmed requirement. The cluster pulls stage images from the registry that `images.push` sends them to; which registry to recommend is undecided.

The local flow is one implementation of the same interfaces, not a special case. For every backend the build service gives `Start` a source directory and an empty inbox, fills the inbox, runs commands with `Exec`, and takes the declared outputs from `CollectOutbox`; it never reads a stage's workspace itself. Only the technique differs:

| Step | Local Docker | Kubernetes now (stopgap) | Kubernetes recommended |
| --- | --- | --- | --- |
| Source in | bind-mount the prepared copy | tar the copy into the pod | init container clones the commit |
| Inbox in | bind-mount, read-only | tar into the pod before the first `Exec` | helper container receives it |
| Outbox out | match patterns on the mounted copy | tar only the matches out | helper container exports only the matches |
| Logs | `Exec` output | `Exec` output | `Exec` output |

In every case the controller moves files between the package store and the stage, so the package-store credential never reaches a stage. Jenkins is the comparison: its agent process receives the checkout credential and its stash and archive steps route files through the controller, while its Kubernetes plugin runs the agent in its own container beside the build containers, so a build image needs only a shell. The recommended design for this project is the same split with a stricter credential rule: a helper container that this project owns (see the recommendations in `requirements.md`), an init container as the only holder of the Git read credential, and no infrastructure credential in any container that runs repository code. The helper would replace the requirement for `tar` in stage images and give one tested implementation of pattern matching and safe extraction. It is not built, and it depends on settling how images reach a cluster (open question 18).

Recommend an optional explicit pipeline field such as `platform: linux/amd64`. If omitted, autodetect only when Dockerfile parsing and resolved base-image metadata establish exactly one compatible target. Do not infer solely from the controller OS or assume a base-image tag names a single platform: `ARG`-based `FROM`, mutable tags, multi-stage builds, and multi-platform manifests can make static text ambiguous. Fail validation with a clear request for an explicit platform when resolution is ambiguous. Verify the selected builder and execution backend support the platform; include the resolved platform in image cache identity and provenance.

For advanced mixed-platform installations, schedule Linux jobs to a configured Kubernetes/Linux pool and Windows container builds to registered physical Windows agents. Agent capabilities must be registered and checked before dispatch. The execution backend abstracts transfer of source and declared inputs/outputs; never assume the controller and agent share a local filesystem or Docker image store.

Image references are derived from the image build inputs as described under "Container image building". Registry selection, builder implementation, and rebuild policy belong in control-repo configuration.

Cross-repository build dependencies extend the DAG across repositories. Expose upstream outputs as logical packages (for example, `namespace/name`) rather than coupling consumers to producer repository URLs. Resolve selected package versions to immutable completed artifacts before downstream execution. Store a content digest and provenance for each artifact, including producer repository, source commit, run, and artifact manifest. Record which artifact digests populate each downstream inbox. Derive the downstream build's effective input fingerprint from a canonical manifest of source revisions, relevant configuration revisions, all resolved non-secret input parameters, and upstream artifact digests, so changed inputs produce a distinct build identity even when the downstream commit is unchanged. If a version string is injected into build steps or binaries, its resolved value is an input and must affect identity. Never include secret values in the manifest or fingerprint.

Target pipelines declare packages (`packages:`, keyed by `namespace/name`) with a version label and contents; the declaration publishes them, with no separate step. A dependency selects a label, `commit:<sha>` or `sha256:<digest>`. The worker resolves every dependency once per run, before any stage, so all stages see the same digest; an unresolved one blocks the job. The requested selector, resolved digest and producer are recorded per run and logged in the consuming stage's inbox phase. Target pipelines do not contain registry URLs, credentials or storage policy. Publisher authorization beyond first-publisher ownership remains open.

The package store is the source of truth and the database indexes it. The filesystem store lays it out as:

```text
<store>/<namespace>/<name>/
  owner.json                  # publishing repository, without credentials
  labels/<label>              # names the entry the label points to (ordinary builds)
  labels/.<set>/<label>       # the same, in a promotion profile's label set
  <commit12>-<digest12>/      # with -<profile> added when a profile signed it
    manifest.json             # package, digest, commit, repository, run, time, files, profile, label set, promoted_from
    files/                    # the package contents, and all an inbox receives
```

The digest covers file paths and contents, not permission bits, so hosts agree on it. An entry is assembled in a temporary directory and renamed into place, so readers never see a partial package and republishing identical content from one commit changes nothing. Consumers verify the digest of what they receive.

An entry belongs to one label set: that of ordinary builds, or that of the profile a promotion used. `SetLabel` acts in the entry's own set, so it cannot move another set's label, and `ResolveIn` looks labels and `commit:` selectors up in one set while `sha256:` searches them all. The profile is part of the entry name, because promoting a pipeline with no signing stage gives the same commit and contents a second profile. Unsigned entries have no suffix and a manifest without a profile reads as `none`, so stores from before profiles need no migration. The profile is not in the build manifest: a package's digest already is, and nothing passes the profile to steps. If steps are given it, it becomes an input and must join the identity.

Version labels move only for a build of the default branch's head, checked again when the label is written.

Artifact rules are split by responsibility: the target pipeline selects package contents; configuration outside the target repo determines the storage backend. The default is a directory outside the source checkout, `<workspace>/packages`, set with `package_store` in workspace `config.yaml` or `CICD_PACKAGE_STORE`. A remote backend such as Artifactory would be configured in the control repo.

## Scheduling and responsiveness

The UI/API accepts, validates, and records build requests in a durable database queue; it does not synchronously execute builds or wait for progress/results. Separate worker processes claim jobs using renewable leases and execute them asynchronously. Keep queueing/admission policy separate from HTTP handlers and pipeline execution adapters.

Bound concurrency and apply backpressure using available execution/service capacity. Work may remain queued until resources are available; database queue capacity limits pending work. A worker that is shut down cleanly returns its job to the queue at once (`Worker.execute` in `internal/buildworker/worker.go`, through `ReleaseBuildJob`); after a crash, workers recover the job when its lease expires (`recoverExpiredLeases` in `internal/localdata/queue.go`). A stage in a Linux pod is then picked up (see "Stages that outlive the server" below). Otherwise the retry is a new run that continues the interrupted one. `Store.CloseInterrupted` first ends runs of the commit that a crash left as running, as `interrupted`; that is safe because the caller holds the commit's only build slot. `Service.keepStages` then takes the newest `interrupted` or `killed` run of the same base identity that has finished stages, and keeps them in execution order up to the first that did not succeed or whose stored outputs no longer match their hash. Their outputs are copied into the new run, so it does not depend on the old one, and `kept_from` on the stage names the run it really ran in. The reliability summary skips kept stages, since that run counted them. What an operator sees is in "Stopping and upgrading" in [operations.md](operations.md#stopping-and-upgrading). Completed build failures remain terminal until explicitly retried. Infrastructure outages are not build failures: the build service checks every stage platform's engine before recording a run and returns a typed error, and the worker holds that job in a `blocked` queue state that is only claimed after a person retries it. Expose queued/running states and progress through the cache/API. Resource dimensions, fairness, and prioritization remain design decisions.

## Windows and Linux

The application should be buildable and runnable on Windows and Linux. Local Docker is the initial build execution backend; Kubernetes is an optional scalable backend. Schedule jobs according to requested OS/runtime and available compatible Docker host, Kubernetes node, or registered worker. Do not equate running the controller on Windows with having a Windows-capable Docker daemon.

## Persistence and run identity

Persist repositories, branches, head commits, run state, stage state, and searchable summaries as a cache. Define refresh/reconciliation paths so cached repository information can be rebuilt from source control and build/artifact records can be reconstructed as far as configured retention allows.

Give each run its own identity rather than using commit SHA as the primary key. Separately compute a stable effective-input identity from the canonical build-input manifest. It includes the consumer source commit, relevant pipeline/config revisions, all resolved non-secret input parameters, and immutable identities/digests of consumed upstream artifacts; the same commit with a changed version parameter or upstream artifact is a different effective build. Keep producer provenance and downstream inbox membership queryable. Secret values must not appear in the manifest or fingerprint. Run deduplication is built on this identity (`Service.findOutcome` and `Service.reuse` in `internal/build/build.go`). After the identity is computed and before any engine is checked, the service asks the store for succeeded runs with that identity that built their outputs themselves (`Store.Outcomes`, newest first), and takes the first whose published packages are all still in the package store, found by exact entry (commit and digest), not by digest alone. A match records a new run with `ReusedRun` naming the earlier one: no stages, the same consumed packages, the earlier published packages, and version labels moved to the earlier entries when the commit is the default branch's head. With no match, the run builds as before. A reuse checks no engine, so an inline `cicd run` reuse is not blocked by an engine outage; queued reuses still wait, because workers claim no job while Docker is not ready. The lookup reads the database, which is a rebuildable cache: losing it only means the next trigger builds again. A rebuild (`TriggerRequest.RebuildReason`, checked by `CheckRebuildReason`) skips the lookup and adds its own run ID to the manifest as `rebuild`, so its effective identity is new; the field is left out otherwise, so ordinary fingerprints are unchanged. Every run also records its base identity, the fingerprint without that marker, and the lookup matches base identities, so the newest build of some inputs is reused whether it was an ordinary build or a rebuild. Runs recorded before base identities existed are matched on their effective identity. The reason travels through the build queue (`build_queue.rebuild_reason`) and is stored on the run.

**Stages that outlive the server.** `build.StageContinuer` is an optional capability of a stage runner, like `EnvExecer`: `Launch` and `Follow` replace `Exec`, and `PickUp` and `Discard` take over or remove a container another process started. Its `Continues` method is the only place that chooses between continuing a stage and running it again. Docker does not implement it. The build service (`internal/build/continue.go`) knows nothing of pods: it stores the runner's opaque handle.

- **Pod side** (`internal/execution/kubernetes_continue.go`): the pod's main process waits for a script, runs it in a shell of its own, and writes the log and, by rename, the exit status to a control volume. The script counts as given once it is renamed into place, so launching can be repeated and still starts the steps once. The server polls with short `exec` calls whose answers end in a mark made for that call, because `kubectl` can report success for output that was cut short; uploads are checked in the pod, and the collected outbox against the pod's list of files, for the same reason. Only an exit code that came back from the pod counts as an answer. Anything else is retried, after asking whether the pod still exists. The handle carries a format version (`podFormat`).
- **Record:** `detached_stages` holds run, stage, the queue job's event ID and the handle, written before the steps start. The event ID is stable across claims, so another build of the same commit can never adopt the pod.
- **Stopping:** when a job comes back (`TriggerRequest.Returns`, set by the worker and not by `run`) and its context ends for any reason but `ErrCancelled`, nothing more is recorded about the stage or run (`ErrLeftRunning`). A lost lease takes the same path: another worker may already own both.
- **Continuing:** `continueRun` comes before everything else in `TriggerRequest`, so no label is resolved again, no Git remote has to answer for the commit it already has, and `CloseInterrupted` does not see the run. Dependencies come from the run's consumed-package records, and finished stages from its stored outputs. `ErrStageGone` is the only error that leads to running the stage again, after the old run is closed and its pod discarded. The default branch is asked from the remote again, since the database does not keep it; if that fails, publishing asks once more before it moves version labels.
- **Finishing:** a stage's result is saved before its pod is removed, so a crash in between does not run finished steps again.
- **Nothing comes back:** no worker claims a job that was cancelled or failed while the server was down, so workers call `CleanUpDetached` every 30 seconds. It closes the runs of recorded stages whose job has ended, removes the pods, and drops a record only once its pod is gone.

Failed runs are classified (`internal/build/failure.go`). Errors are marked where their cause is known: a stage script numbers its steps and, through an `EXIT` trap, prints a marker line with the failed step and exit status (`stageScript`), which the service reads and removes from the output (`stepResult`); a step failure is `build`, or `killed` above status 128. Pipeline declarations that fail (a missing output, an invalid path, a package file that matched nothing) are marked `build` where they are checked. The stage and phase are added when a stage fails, with the end of that phase's output. `classifyFailure` takes the marked kind, then for a cancelled context `killed` when its cause is `ErrCancelled` (`buildworker.Hold` sets that when someone asked to cancel) and `interrupted` otherwise (a stopping server, Ctrl+C or a lost lease), `build` for an invalid pipeline, and `infrastructure` for everything else. The lookup then reads every finished original run of the base identity (`Store.Outcomes`), newest first: a usable success is reused; a `build` failure with no later success is repeated as a new failed run pointing at it (`repeatFailure`, `ErrSameInputsFailed`), without running a stage or checking an engine; other failures are skipped. A successful build marks earlier `build` failures of the same base identity as passed on retry (`Store.MarkPassedOnRetry`), leaving their kind as it was.

### Reliability summary

`reliability_daily` holds daily counts that outlive the runs they came from. The build service decides what a finished run adds (`summarizeRun` in `internal/build/summary.go`, a pure function over the run, its pipeline and its stage records) and hands it to a `SummaryRecorder`, which the CLI backs with the store and the effective `reliability` settings, read on each run so a change applies without a restart. Only runs that executed are added. The store adds a run once, marking it with its failure's row key (`runs.summary_key`) in the same transaction, and `MarkPassedOnRetry` adds a pass on retry to that row in the same transaction as the link, so retries and repeated calls cannot count twice. Recording never changes a build's outcome; failures are logged. Rows key on the normalized repository URL and on a fingerprint of the step's unsubstituted text. Queries read only this table, so a report never scans build history, and retention deletes whole days through the maintenance component. The Reliability tab (`internal/web/reliability.go`) is served by the `ui` component over these queries, looking up only the latest run of each row it lists, and is hidden from the tab bar of every page while the summary is switched off.

## Delivery plan

### Phase 1 foundation delivered

The initial implementation establishes a Go CLI with `-w`/`--workspace` or `CICD_WORKSPACE` startup and a `validate` command. Startup prompts for the control repo only when it is not configured in the workspace; there is no separate `init` command. The workspace contains `config.yaml`, `data.db`, `artifacts/`, and by default `packages/`. Runtime control-repo selection uses CLI > environment > workspace config precedence. Release distribution is expected to use compiled executables, so Go is needed to build from source but not to run a compiled binary; this repository does not yet publish release binaries.

The pipeline validator implements the stage dependency graph and alias-to-upstream-stage inbox semantics shown in [examples.md](../examples.md). It returns one deterministic valid topological order, and reports missing references and cycles. It recognizes the example's `dependency.<name>` inbox references only to avoid treating package inputs as stage dependencies; package syntax and all execution/artifact semantics remain provisional and are not validated as a stable contract.

This slice does not implement build execution, artifact packaging, Git provider access, UI, webhook handling, or hosted operation.

### Phase 0 — Resolve decisions and validate risks

- Confirm control-repo Git write flow, authentication, secure credential storage, webhook public URL configuration, and hosted database needs.
- Prototype first-run setup, local config precedence, SQLite/local artifact defaults, and local Docker image/stage execution.
- Verify target-OS capability detection and the advanced Linux Kubernetes plus Windows-agent path.
- Define and validate a minimal YAML pipeline schema and path-safety rules.

### Phase 1 — Core domain and local foundation

- Establish Go module, package boundaries, configuration validation, pipeline graph, and run state model.
- Build unit-testable application services behind external-system interfaces.
- Implement CLI startup, control-repo selection/creation, and config validation.
- Implement local persistence/cache and a rebuild/refresh path.

### Phase 2 — GitHub and local Docker vertical slice (initial implementation)

- Add provider-neutral Git repository registration/refresh and authenticated GitHub webhook handling.
- Add manual trigger and webhook trigger paths using a shared build application service.
- Execute a minimal dependency-ordered pipeline as separate local Docker containers.
- Transfer declared stage outputs/inputs outside the checkout and publish one local artifact backend.
- Record run/stage outcomes and expose them through the CLI.

The implementation provides `repo add|refresh|list`, `run`, `runs`, and a component-selectable `serve` command. Repository add/refresh uses a provider-neutral Git adapter to maintain workspace-local mirrors, fetch remote refs, inspect branch heads, and update the SQLite cache. Control-repo pushes synchronize the local control checkout fast-forward-only; signed GitHub push deliveries, polling changes, and UI/API requests enter a bounded SQLite build queue with stable event identities. The regular checks (`internal/polling`) keep the time of each repository's last check in the database (`repository_checks`). Whenever the interval divided by the number of repositories has passed, the poller claims the one checked the longest ago, lists its remote refs, and fetches only if they differ. Repositories not checked since the process started go first and without a pause. The checks persist their own ref snapshots, so unrelated cache refreshes do not hide changes. Startup and control-repo pushes only record the registrations. Newly registered repositories are baselined without triggering builds for existing commits. A worker claims queue rows with renewable leases and executes builds; an expired worker lease makes an interrupted job eligible for retry. The development `repo add` command commits and pushes its control-repo registry change. Before a build, the worker refreshes the registered repository, ensures the requested full commit SHA is present in its mirror, then checks out that exact commit, parses `.cicd/pipeline.yaml`, builds each stage image with the local Docker CLI, runs stages in deterministic dependency order, transfers only declared inbox/outbox files, and stores stage outputs under `<workspace>/artifacts` and publishes declared packages to the package store. Run and stage results are visible with `runs`.

The stage syntax and `/github/webhook` endpoint remain provisional. The webhook listener defaults to loopback and verifies GitHub's HMAC with the credential `internal_credentials.webhook_secret` names; the listener URL must be made reachable by GitHub separately. Webhook, polling, and UI/API triggers only enqueue work; the worker process executes builds. The database queue bounds pending jobs and applies backpressure to producers. The local Docker executor supports Linux and Windows stages through OS-specific contexts, using `sh` for Linux steps and PowerShell for Windows steps. Remote package stores, UI/hosted operation, and stable pipeline syntax are outside this phase.

### Phase 2.1 — Git-backed repository refresh and provider-neutral triggers (implemented)

- Add a provider-neutral Git adapter that maintains local target-repository clones or mirrors and uses Git commands to fetch remote refs and inspect branch heads.
- Route repository add/refresh and webhook-trigger refresh through that Git adapter; do not use GitHub REST endpoints for core repository discovery or branch/head state.
- Keep GitHub-specific webhook work thin: authenticate and validate the delivery, then translate its repository URL, ref, commit SHA, event ID, and event type into a neutral trigger request.
- On a webhook, validate and enqueue a provider-neutral request. The separate worker refreshes the local repository and cached refs, ensures the exact event commit is available, then calls the shared build application service.
- Allow future hosting integrations to add webhook translators without changing repository discovery or build orchestration.

The implementation stores bare mirrors under `<workspace>/repositories`, keyed by a hash of the remote URL. Refresh fetches and prunes remote refs, then reads branch heads from the mirror; SQLite and the mirrors are rebuildable caches, not sources of truth. GitHub remains the only webhook adapter: it validates the HMAC signature and push payload, deduplicates delivery IDs in the database queue, and stores a neutral request containing repository URL, ref, commit, event ID, event type, and trigger kind. The separate worker refreshes refs and checks that the exact commit is available before checkout. Manual triggers (`cicd run`) use the shared build service synchronously, in the command's own process, but first take the commit's slot in the build queue as an inline job (`localdata.Store.StartInlineBuild`): a running row with a lease, renewed through the same heartbeat as a worker's job (`buildworker.Hold`) and completed the same way. So only one build of a commit is active however it was started. An inline job's expired lease fails it instead of returning it to the queue, because no worker can continue a build another process was performing. Repository URLs with embedded credentials are rejected; private access uses Git's configured credential mechanisms.

Deleted-ref webhook behavior remains open. The current GitHub adapter rejects deleted push events, while ordinary repository refreshes prune stale remote refs. This documents the current behavior without deciding whether deleted events should later trigger a refresh, a build, or another action.

### Phase 3 — Kubernetes/worker execution and local web UI

Intended source transfer for Kubernetes (not yet implemented): the stage pod clones the repository itself, where local Docker mounts a host copy. Recommended design, still to be confirmed:

- Clone the run's exact commit, not a branch, so every stage builds the same source.
- Give the read-only Git credential, from a Kubernetes Secret, only to an init container that clones into a volume shared with the build container. Build steps run repository code and must not be able to read it.
- Leave no credential in `.git/config`, logs, or the shared volume.
- Move inbox and outbox files through the artifact store; cloning only provides source.

- Add Kubernetes execution for scalable Linux workloads and a registered Windows worker-agent path for Windows container workloads.
- Add a web UI focused on repository/build search and run detail visualization.
- Add an administrator-oriented `serve status` view for queue and build timing trends, backed by an observer-friendly operational reporting interface.
- Add the ability to trigger a build for a commit that has no matching build.
- Ensure configuration edits are validated and represented as explicit Git changes.
- Keep UI and CLI on the same application-service APIs.

The implemented local slice provides the loopback web UI/API, a bounded durable SQLite build queue, and a lease-based worker for queued webhook, polling, and UI/API triggers. `serve` starts all available components by default, warns and continues without the webhook listener when its secret is absent, or starts exactly the named components. Explicitly selecting the webhook without its secret fails before services start. The command supervises selected components in one process and shares one HTTP listener across the selected UI, packages, status, and webhook handlers. Status is served at `/status` and `/api/status`, the package pages are their own component so that they can be deployed apart, and the two UI surfaces link to each other when both are enabled. Explicit manual `run` commands remain synchronous. Repository and run records remain in SQLite; UI/API trigger requests enqueue work instead of executing builds in the server process. Kubernetes and registered-worker backends remain behind capability-aware execution boundaries, and no platform is accepted without an explicit supported worker/backend match. Control-repo updates are fast-forward-only at startup and on control-repo push webhooks; tool-authored changes are committed and pushed, with failures surfaced and local commits retained.

### Phase 4 — Hosted operation and integrations

The implementation boundary now provides bearer-token protection for the loopback or hosted web API, health and database-queue status endpoints, persisted worker readiness heartbeats for cross-process diagnostics, and queue-wide cancellation requests. The Status page sums the workers up and shows the last check of each component (control repo, agents, image builders), saved in the same database by the process that uses it, because the one serving the page may have no access to Docker, the cluster or the control repo. Workspace configuration can select base URL, database, artifact backend, secret references, capacity, and retention settings. Runtime secret resolution is reference-based and supports environment references; external secret stores remain pluggable.

SQLite is the default cache; PostgreSQL remains an optional deployment choice. The local filesystem artifact backend remains the default. Remote artifact and secret integrations must implement external interfaces and must not require target repositories to contain credentials or storage policy. Retention is conservative: completed cache records and webhook deliveries are pruned only after an explicitly configured age, and artifact cleanup must preserve configured storage retention policy.

- Add hosted authentication/authorization, deployment configuration, and production database as chosen.
- Add configured remote artifact storage and secret-store integrations.
- Add the credential system decided on 2026-12-20; the decisions are in [requirements.md](../requirements.md) under "Credentials". Architecture:
  - A provider-neutral `SecretProvider` interface is the only boundary to a secret store. The built-in provider (AES-GCM store beside, not inside, `data.db`) and the `env` provider come first; CyberArk is a later provider.
  - The controller is the only component that resolves credentials. It resolves a stage's `<store>/<id>` credentials before the stage starts, refuses internal stores and stores the repository does not name, and injects environment variables into that stage's container only. A Kubernetes stage pod receives them over `kubectl exec` standard input into a memory-backed `emptyDir` file that the shell of the steps sources, and that stays until the pod is removed so that a server picking the stage up can still mask the values; so values are in no argument list, pod spec or cluster object (a per-run Secret would put them in etcd and need RBAC for secrets). It has been run on a real cluster. Remote workers will receive them over the agent channel; a worker or pod never reaches a store.
  - Internal consumers (webhook secret, Git read credential, registry login) call the same resolver by role and may only read internal stores; Kubernetes access follows.
  - The runner masks injected values in captured output; this is best effort.
  - Audit events and daily rollups live in `data.db` with the two retention ages and row cap from the requirements; they are operational, not tamper-proof, and credential values never reach the database.
- Add further Git webhook/provider adapters without changing core domain behavior.
- Validate operational concerns such as retries, cancellation, retention, observability, and tenancy.

## Testing strategy

- Keep domain and application behavior covered by focused Go unit tests with fakes for external dependencies.
- For ordinary code changes, run relevant unit tests only.
- Add targeted integration tests for provider webhook contracts, Docker execution, Kubernetes/worker execution, database behavior, and artifact storage. Run them when those boundaries or their contracts change.
- Maintain a small end-to-end smoke path for release readiness; do not make it the default feedback loop for unrelated changes.

## Key risks and mitigations

- **Windows image building:** Windows container images require a reachable Windows-capable Docker host. The advanced Windows-agent path must verify its Docker daemon and platform capability before accepting work; a Linux Kubernetes pool is not a substitute.
- **Initial setup and credentials:** Keep setup progressive and local settings restart-safe, but persist secrets only through a supported credential store or external references.
- **Local Docker availability:** The Docker executable may be installed without a reachable daemon. Detect and report this distinction clearly, and keep workers from claiming jobs until their selected executor is ready; keep remote builders behind the same adapter boundary.
- **Image discoverability and collisions:** Repository paths drop the URL host, so same-named repositories on two hosts need an `image_path`. The `flat` and `single` layouts join parts with `_` and keep it out of the parts, so two repositories cannot join into one name. A single character is used because Docker Hub's API rejects repeated separators. Pipeline validation rejects different Dockerfiles under one name and platform, which would otherwise share a moving `latest` tag.
- **Artifact transfer:** Remote workers and Kubernetes pods may not share local files. Choose a durable transfer mechanism that works across nodes and does not rely on controller-local paths.
- **Scheduling overload:** Use bounded work queues and resource-aware admission so bursts of webhooks do not degrade UI/API responsiveness or overwhelm Kubernetes.
- **Cross-repository reproducibility:** Resolve mutable references to immutable runs and artifact digests, and retain provenance manifests so downstream builds are identifiable by their full input set.
- **Configuration drift:** Make Git the source of truth and route UI edits through explicit Git changes; treat the database strictly as a cache.
- **Secret leakage:** Store references only, scope credentials to jobs, and test that logs, artifacts, and persisted metadata do not contain secret values.
- **Unbounded pipeline syntax:** Keep the initial schema small and validate it strictly; add built-in actions only for clear recurring use cases.
