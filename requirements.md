# Requirements

This document is the authoritative product requirements record. Coding agents must read it before implementation. Update it when the user supplies new information; mark new information as confirmed and revise the architecture plan when needed. Keep recommendations and open questions separate from confirmed requirements.

## Product goal

Build a simple, Git-focused CI/CD tool that builds target repositories from concise, high-level pipeline configuration. Users can run the service locally or access it as a hosted web application. Its configuration is code: the Git-backed control repo is the source of truth, and persistent GUI edits must be reflected there.

## Confirmed decisions

### Product and project

- **Language and distribution:** Go is the implementation language. Release builds should be distributed as compiled executables; end users should not need Go installed to run the application.
- **Configuration format:** YAML.
- **Product name:** `cicd` is a working name that will be replaced; the new one is not yet chosen. The rename is a clean break with no aliases or fallbacks for the old names. The command, environment variables, target-repo directory, default image prefix, Docker context, and UI title carry the product name; internal identifiers (database file, container inbox path, image labels, Go module) do not. Repository names are not part of the rename.
- **First usable mode:** Local CLI and local web UI. Hosted web operation is also a product requirement.
- **Testing:** Structure code so ordinary changes can be verified quickly with unit tests. Integration tests may exist, but run them when affected; prefer targeted integration tests during development.
- **Documentation:** Keep `README.md` concise and focused on getting started. Put detailed design and feature information in `docs/architecture.md` or other focused documents.
- **Example alignment:** Maintain `examples.md` as the illustrative pipeline reference. Keep its behavior consistent with this document and `docs/architecture.md`; update all three together when pipeline semantics change. The example must label unresolved syntax as provisional rather than making it a requirement.

### Control repo and Git

- **Control repository:** The repository containing service configuration, tracked target repositories, and reusable platform pipelines is currently called the **control repo** (recommended replacement for “platform repo”). `repositories.yaml` declares target Git remotes. Confirm the final product terminology before broad user-facing use.
- **Control-repo synchronization:** The remote control repo is the source of truth. Synchronize its local checkout at application startup and when its push webhook arrives. Apply remote updates fast-forward-only; report dirty or divergent checkouts rather than overwriting local changes. Tool-authored changes must be committed and pushed to the remote, and push failures must be surfaced without discarding the local commit.
- **Duplicate repository registrations:** Treat registrations whose remote URLs normalize to the same Git repository (including URLs with and without a trailing `.git`) as one repository, and issue a non-fatal warning when duplicates are loaded.
- **First Git provider:** GitHub. Keep provider-specific functionality behind adapters so additional Git hosts can be added without changing the core model.
- **Git and hosting boundaries:** Repository discovery, local repository management, control-repo synchronization, and branch/head refresh use provider-neutral Git operations against the remote and local filesystem repositories; the core must not depend on a hosting provider API for these behaviors. Hosting-specific webhook adapters authenticate/validate their payloads; target-repo events become provider-neutral build triggers, while a control-repo push synchronizes its local checkout.
- **Commit links:** The UI links to a commit's page on its hosting service. GitHub works without configuration. The control repo may define URL patterns per host under `source_links` in `repositories.yaml`, which override the built-in ones. A host without a pattern gets no link rather than a guessed URL.
- **Git permissions:** Read access is needed for private control/target repositories. Control-repo write access is required when the tool commits and pushes a configuration change. Target-repository Git write access is needed only when the high-level workflow controller is configured to create Git tags. Request only the required scope; do not require broad target-repository write access for ordinary builds.
- **Control-repo edits:** Tool-authored configuration changes must be committed and pushed to the control-repo remote. External control-repo changes are synchronized locally at startup and on its authenticated GitHub push webhook. Fast-forward-only sync must preserve local work and report conflicts rather than overwrite it.
- **Target repo metadata:** On addition, cache the repository’s branches and head commit.
- **Infrastructure configuration:** Support either a separate infrastructure repo or a distinct location in the control repo; allow the installation to choose. Infrastructure configuration must never be placed in target repos.
- **Self-hosting/business logic:** The CI/CD tool can define control-repo pipelines for work on target repos that does not belong in those repos.

### Setup and configuration

- **Initial setup:** Launch the application with `-w`/`--workspace <path>` or `CICD_WORKSPACE`; the option takes precedence, and every command takes the workspace this way (no positional workspace). If its local config does not select a control repo, prompt for an existing checkout or a new local repo. Git credentials are needed only when that repo or a target repo is private; public Git access requires no credentials. Runtime settings may be supplied by CLI parameters, environment variables, or the workspace config file. If a required value is absent, prompt interactively and save the non-secret result for subsequent launches. There is no separate `init` command. Manual builds accept a branch, tag, `HEAD`, or abbreviated commit as well as a full SHA, and resolve it to the full commit SHA before queueing; the resolved SHA remains the build's provenance.
- **Workspace storage:** Store the local YAML config, SQLite cache, and filesystem artifacts under the supplied workspace path. This path is suitable for a mounted persistent volume in container deployments; do not rely on OS-specific roaming/local application-data directories for these files.
- **Setup defaults:** Create the workspace-local SQLite cache database and artifacts directory on first launch unless PostgreSQL or another backend is configured; detect and use local Docker for image building and local execution by default; print the webhook callback URL on startup. Kubernetes cluster settings and distributed worker pools are optional advanced setup.
- **Configuration sources:** Support CLI parameters, environment variables, and a YAML config file under the workspace for runtime setup. Recommended precedence is CLI > environment > config file; prompt only for required values still unset, then persist non-secret selections in the workspace.
- **Local defaults:** Store artifacts and the SQLite database under the workspace. PostgreSQL is an optional server-backed alternative.
- **Progressive setup:** Do not require the user to configure every optional service at first launch. Resolve defaults first and prompt for additional settings only when a selected action needs them.
- **Conditional infrastructure setup:** Ask for private registry credentials, proxy/custom CA settings, PostgreSQL connection details, Kubernetes access, or worker-agent registration only when the selected workflow/backend requires them.

### Security and credentials

- **Secrets:** Store references, not secret values, in configuration. Resolve secrets from environment or an external secret store at runtime.
- **Credential persistence:** Do not write credential values or tokens into ordinary config files, the control repo, logs, or build metadata. Use environment/secret references, configured Git credential helpers, or a supported secure credential store. If an interactive setup needs a secret, obtain it securely and persist only a secure reference. Generated or supplied webhook secrets must follow this rule.
- **Local service security:** Bind the local UI/API to loopback by default. Require explicit configuration and appropriate authentication/TLS protections before exposing it beyond the local machine.

### Webhooks

- **Webhook setup:** Construct the callback URL from the infrastructure-configured base URL and port plus the service's webhook path (shown generically as `<base-url>:<port>/WEBHOOK_PATH`). Print the resulting URL on startup; do not ask users to enter the URL itself. Support webhook secrets when required by a provider, resolving them at runtime from environment or a secret store.
- **Webhook endpoint:** The service exposes or prints its callback URL at startup. Remote Git hosts require that callback to be reachable from the host (directly or through a configured reverse proxy/tunnel); local-only deployments should explain this limitation.
- **Webhook secrets:** Support provider webhook authentication secrets where required, with runtime resolution from a secret reference and no plaintext persistence or logging.
- **Webhook triggers:** Accept Git-host webhooks through pluggable provider adapters.
- **Webhook-triggered refresh:** After authenticating and translating a webhook, refresh the registered local Git repository and its cached refs through the provider-neutral Git adapter before building the exact commit from the event. Do not treat webhook payload data as the source of truth for branch/head metadata.

### Execution and Docker

- **Initial execution:** Run locally through Docker by default when Docker is available. Kubernetes and worker pools are supported as pluggable advanced execution backends. The service itself should run on Windows and Linux.
- **Docker readiness:** Check both for the Docker executable and a reachable daemon when a Docker-backed operation is selected. Make one best-effort attempt to start the local Docker Desktop/service when it is stopped, then verify readiness; if startup fails, clearly report the failure and give platform-specific recovery steps. Workers must perform this check before claiming jobs, log whether builds can run, and wait without claiming work until Docker is ready. When readiness fails, put the worker status and diagnostic on separate, component-prefixed lines. Do not silently switch backends or container modes.
- **Blocked builds:** Unavailable infrastructure and unpublished package dependencies are not build failures. Before recording a run, the worker checks the engine for every stage platform in the pipeline and resolves every declared package dependency. If an engine is unreachable or a dependency cannot be resolved, record no run, run no stage, and hold the job as `blocked` with the reason, naming the missing package and selector. A blocked job is never claimed automatically, including after a restart; a person retries or dismisses it in the UI, and a retry that still cannot reach the engine returns to blocked. While blocked, further requests for the same repository and commit are ignored, and the job counts toward the queue limit. An idle worker attempts to start a stopped engine only once per process; a build that needs the engine may attempt it again, at most once a minute. An engine lost after stages have started is still recorded as a failed run.
- **WSL engine lifetime:** While the runner uses the WSL-hosted Linux engine, keep its distro running; release it when the runner exits.
- **Resource and storage defaults:** Use conservative local build concurrency and make artifact/cache disk usage and retention visible. Allow artifact location and retention policy to be configured; do not silently delete user artifacts.
- **Multi-OS execution:** Linux container builds can be performed from supported Windows or Linux hosts. Windows container builds require a Windows-capable Docker host/agent. Docker Desktop on Windows exposes either its Linux or Windows engine at a time, so it cannot by itself run both container types concurrently; concurrent mixed-platform work requires separately addressable compatible Docker daemons or worker backends. Support mixed execution through platform-aware scheduling, such as a Kubernetes pool for Linux jobs plus registered physical Windows agents for Windows container builds.
- **Local Docker contexts:** Allow workspace configuration under `docker.contexts.linux` and `docker.contexts.windows`, with `CICD_DOCKER_LINUX_CONTEXT` and `CICD_DOCKER_WINDOWS_CONTEXT` environment overrides. When not configured, discover reachable contexts by their server OS, preferring the current context when it matches; fail clearly if the target is ambiguous. Never use global context/mode switching. Attempt startup only for recognized local endpoints, then give actionable guidance when startup is unavailable or fails. Route all image and container operations to the context selected for the stage platform. Windows stages execute with PowerShell.
- **Local Docker file transfer:** Local Docker execution bind-mounts the per-stage source copy as the container workspace, and the stage inbox read-only. Only Docker engines on the same machine as the service are supported, including an engine inside WSL; reject remote Docker daemons with a clear error.
- **Kubernetes source transfer (intended direction, not yet implemented):** Remote execution is through Kubernetes. A stage pod receives Git read credentials and clones the source itself; the service does not push source into the pod.
- **Build platforms:** Model the target platform of each stage image independently from the OS running the CI/CD service. The platform includes at least OS and architecture and is used by both the image builder and execution scheduler. Exact pipeline syntax and platform-detection policy are design recommendations below.
- **Stage execution:** Stages run in separate containers and in dependency order. Explicit stage inputs and outputs are transferred outside the checked-out source tree.
- **Stage phases and failure attribution:** Each stage records and displays container setup (reuse the repository's existing image for that Dockerfile and platform or build it if missing, then start the container), placing inbox artifacts in the read-only mounted inbox, user build steps, and output stashing as separate phases. Inbox files remain read-only. Failures are attached to the phase that failed so container/Dockerfile setup errors are distinguishable from user build-step errors. Final package/artifact storage failures are identified as artifact stashing.
- **Container images:** A stage can select a Dockerfile-based build environment. Image building uses a pluggable builder abstraction so local Docker, a worker pool, or other techniques can be implemented independently. By default, detect the Docker executable and use it to build into the local Docker image store. Support rebuilding images. Record the producing repo, commit, and Dockerfile in native Docker image labels and in the database.
- **Container image identity and reuse:** An image is identified by a hash of the Dockerfile contents and the target platform, and is reused only within the repository that built it. The Dockerfile describes the build environment, not the source being built: the checked-out commit is mounted into the stage container at run time. The build context is therefore not part of the identity, and only a change to the Dockerfile or platform triggers a rebuild.
- **Container image names:** People must be able to tell what an image is for from its name, and the build must find it by the same name in a local store or a remote registry. The tag is `<os>-<arch>-<12 hex of the hash>` (the hash alone when no platform is declared); the build looks up exactly one reference, never a label search.
  - Registries differ in what paths they allow, so the control repo may set `images.layout`, independent of which registry is used: `nested` is `<prefix>/<repository path>/<name>:<tag>`; `flat` is `<prefix>/<repository path joined by "_">_<name>:<tag>`; `single` keeps every image in the repository named by the prefix, as `<prefix>:<repository path joined by "_">_<name>-<tag>`. In both, `_` only separates parts: derived parts have each run of `_` and `-` written as `-`, and a `container.name` or `image_path` that would need that is rejected. Without it, a Docker Hub prefix is `flat` and anything else `nested`. The single layout serves limits such as Docker Hub's one free private repository.
  - The control repo sets `images.prefix`, which may start with a registry host and defaults to `cicd`, and may set `image_path` per repository to replace the path otherwise taken from its URL (without the host). Two registered repositories whose names would be the same in the chosen layout are an error.
  - `<name>` is the Dockerfile's repository-relative path without the word "Dockerfile" (`Dockerfile.linux` is `linux`; a plain `Dockerfile` is `dockerfile`). A stage may replace only this segment with `container.name`. Invalid names fail validation and are not rewritten. So does a pipeline in which different Dockerfiles resolve to the same name on the same platform.
  - A build of the default branch's current head also moves `latest-<os>-<arch>` (`latest` without a platform) to its image. Lookups never read that tag.
  - Labels record the source repository URL without credentials, the commit that first built the image, the Dockerfile path, and the full hash.
  - Push, pull, and registry credentials are not yet implemented.
- **Container builds:** Image construction is handled by a configurable builder backend. The default local backend uses the Docker executable and local image store when available; other backends may use remote services or worker pools. Local Docker is the initial execution mode; Kubernetes is an optional scalable backend. Windows container building requires a Windows-capable Docker host/agent.

### Builds and scheduling

- **Database:** Cache repository metadata and build/run information. It must be possible to reconstruct that information from Git hosts and build/artifact sources after a database wipe.
- **Run model:** Aim for one ordinary build per commit, while the internal model supports multiple runs for a commit (for example, retries or rebuilds).
- **Build inputs and identity:** Effective build identity includes the repository commit, pipeline/configuration revision, all resolved non-secret input parameters, and the content digests of resolved input packages. This includes any version string injected into build steps or binaries; changing it creates a distinct build identity. Secret values are never included in the manifest or fingerprint.
- **Version generation:** The higher-level workflow orchestrator determines the build version using a configurable, deterministic versioning function/policy in the control repo. It resolves the value before execution and exposes it to target pipelines as `build.version`. The exact configuration syntax and default branch/tag conventions are open.
- **Scheduling:** Build creation, dispatch, and progress/result collection must happen asynchronously so they do not hold up UI/API responses. Scheduling must apply backpressure and admit work only at a pace supported by available system resources.
- **Pipeline preflight:** Before enqueueing a manual, webhook, or polled build, check out the exact requested commit and validate that `.cicd/pipeline.yaml` exists, parses, and references existing Dockerfiles and build-context directories. Return actionable validation errors to the initiating user/trigger and do not enqueue invalid builds. Polling should report invalid immutable commits without repeatedly retrying them on every poll; later commits remain eligible for validation.

### Pipelines, artifacts, and packages

- **Pipeline responsibilities:** Target pipeline files describe build intent, stage dependencies, stage inputs/outputs, and packages (including logical package identity/version and contents). Declaring a package makes it available in the package store; there is no separate per-package publish step. Control-repo configuration defines infrastructure, artifact storage/destination rules, container-build services, and reusable business logic.
- **Cross-repository inputs:** A repository build may consume outputs from another repository's build. Build identity must account for all effective inputs, including the consuming repository's commit and the exact upstream artifact content. Track artifact digests back to the producing repository commit/run and the artifacts included in the consuming build's inbox.
- **Artifact traceability:** Published artifacts must be addressed by immutable content digests and retain provenance to the producing repository, commit, run, and artifact contents. A consumer's effective build identity includes the resolved upstream artifact digests and their inbox mapping.
- **Artifact selectors:** A package dependency's `version` is one of three forms: a label (a pipeline version such as `2.4.1`, or one added by hand), `commit:<sha or unique prefix of at least 7 characters>`, or `sha256:<digest>`. The digest and the producing commit are implicit labels of every published package. A commit that published a package more than once resolves to its newest publish. Labels cannot contain `:`.
- **Package declaration:** Pipelines declare published packages under `packages:`, keyed by the package name, each with `version` and `files`. Consumers declare `dependencies:` with `package` and `version`. A package name is `namespace/name`, lowercase. The former `artifacts:` block is not accepted.
- **Package store:** Everything a pipeline declares under `packages:` is published to one central package store once all stages succeed. Stage inbox and outbox files stay per run. The store is a filesystem directory, `<workspace>/packages` by default, overridable by workspace configuration or an environment variable so that several workspaces can share it; an Artifactory repository configured in the control repo is a later backend. Each published package is immutable, identified by its content digest, stored under its package name in a location that shows the producing commit, and accompanied by a manifest of repository, commit, run, digest and files. The store, including its labels and package owners, is the source of truth; the database only indexes it.
- **Package ownership:** The first repository to publish a package name owns it, identified by its remote URL without credentials. Publishing that name from another repository fails. An explicit administrator command transfers ownership, for example after a repository is renamed or moved.
- **Label movement:** Every successful build publishes. Only a build of the default branch's head moves the pipeline's `version` label, which moves to the newest publish. A label added by hand shares the same names as pipeline versions.
- **Package lifetime:** Deleting or clearing runs, and retention pruning, never remove published packages. Removing packages will be a separate explicit command; it is not implemented yet.
- **Artifact resolution records:** When a human-readable label is selected, record both the requested label and the exact resolved package digest in the build's internal input/provenance record and logs.
- **Artifacts:** The target pipeline selects files that form a package, not the storage backend or destination. Storage is configured outside the target repo. A local-filesystem default is required.
- **Package archiving:** The control repo sets how package files are stored and downloaded, so that maintainers can trade compute against storage: `package_storage` in `repositories.yaml`, a `default` plus `overrides` matched on package name. `method` is `none` (loose files, the default), `zip`, or `tar.zst`, with an optional `level`; it applies when a version is published, is recorded in that version's manifest, and never changes its digest. Existing versions are not rewritten and stay readable.
- **Package downloads:** A version page offers all files at once as well as single files. `download` in the same settings applies when a download happens: `raw` (default) sends the stored archive, zipping versions stored loose on the fly; `zip` always sends a zip and keeps nothing; `zip-cached` converts on the first download and keeps the zip beside the stored version, where it may be deleted and rebuilt.
- **Conversion limit:** Converting downloads must not starve the website or other work on the server. `package_storage.max_conversions` in the control repo limits how many one server compresses at once, by default a quarter of its cores; further downloads wait their turn, and a slow client must not block others.
- **Package CLI:** `package list` shows the store, `package label <name>@<selector> <label>` adds or moves a label, and `package transfer <name> <repository-url>` changes the owner.

### UI and operations

- **Serve composition:** `cicd serve` starts all available components when none are named; one or more component names start exactly that selection. If no webhook secret is configured in default-all mode, skip only the webhook listener, warn, and continue starting the other components. Explicitly selecting `webhook` without a secret is an error; never accept unauthenticated webhook requests. HTTP components share one listen address. The main UI is served at `/`, the information UI/API under `/info`, and the webhook at `/github/webhook`; when both UI surfaces are active, provide navigation between them.
- **Service logs:** Prefix operational log messages with their source component (for example, `[worker]`, `[webhook]`, `[poll]`, or `[info-page]`). Use component names that cannot be mistaken for log levels; prefix all info-page startup output, including the main instance-information line.
- **Builds page repository navigation:** Show repositories as vertically stacked, left-aligned selectable buttons with copy-URL and open-in-new-tab actions. Selecting a repository reveals its branches to the right; selecting a branch reveals commits; selecting a commit shows its builds below. Represent selection as a route such as `/builds/{repository}/branches/{branch}/commits/{sha}` so refreshes, direct links, and browser back/forward navigation restore it. Support repository filtering and bounded, scrollable lists for large collections.
- **Commit history display:** Initially show the latest 20 commits and let users reveal more incrementally, up to the API's current 100-commit limit. Mark each commit with an icon for its most recent build: none, queued, succeeded, failed, or still running. Put the shown/loaded commit counts in a tooltip on an information icon beside the "Commits" title, and the repository and branch counts beside the "Repositories" and "Branches" titles. In build details, title each build with its ID, list stages in dependency order (ties by name) without numbers, and show status as an icon (succeeded, failed, running, or not run) beside build, stage, and stage-section titles instead of status text. Keep copy-to-clipboard and open-in-new-tab actions for each repository; copy the exact URL and open it in a new tab.
- **Worker health reporting:** Workers must persist readiness state, diagnostic, and a heartbeat to the shared workspace database so separately running Info and worker components can observe the same health. Instance Info must distinguish ready, unavailable, stopped, and stale workers; show the latest diagnostic and heartbeat time; and report when no worker has checked in recently. Treat heartbeats older than 45 seconds as stale and limit the displayed worker history to the last 24 hours.
- **User interface:** Primarily visualize, search, and inspect repositories and build details. Users can request a build for a commit without an associated build. If the build has no inputs, the initiating user need not be recorded. Pages with shared navigation should align their content widths so switching between them does not visibly shift the content, including at narrower viewport sizes.
- **Build details view:** Each build shows its overall details across the full width. Below them, its stages are listed in execution order on the left, and selecting one shows its details to the right: the agent (container setup), inbox, core build-step logs, and outbox. Stage output is collected and stored with the build so it can be read there.
- **Live status:** Build pages update without a reload, from queued through running to each stage and phase, including builds started by polling or webhooks and the commits they build. Unchanged results must be cheap, all watchers of a build share one cached copy on the server, and hidden tabs stop checking. Logs appear when a stage's steps finish.
- **Build pages:** Every build has its own page at `/runs/{id}`, and the commit view shows the same content inline with a link to it. Each shows the commit SHA with an open-in-new-tab source link to its right, the stages, and the build's package inbox (consumed) and outbox (published). An inbox package links to the build that produced it and to its source commit; if that build record was deleted, the package still shows without the build link.
- **Packages tab (read-only):** All packages, then one package (owner, labels, versions newest first), then one version (digest, labels, publish time, producing build and commit, files, consuming builds, and file downloads). Lists are searchable and paged. Labelling and ownership transfer stay in the CLI.
- **Build cleanup and permissions:** Keep destructive build-history cleanup in the administrator CLI, not the UI; the current bearer-token model does not distinguish user roles. Provide individual completed-run deletion and confirmed bulk cleanup of completed runs, including their stage records and stored stage outputs, but not published packages. Never delete active runs through cleanup.

- **Deferred UI and debugging features (wanted, not yet planned):** Live streaming of build logs while steps run; live status updates come first. A debugging aid that collects each stage's artifacts.

## Pipeline model requirements

The pipeline schema version is optional. If omitted, it means version 1. Specify a version only when using a later breaking schema whose version cannot be determined automatically; avoid requiring a version field for ordinary pipelines.

A target pipeline should express:

- Stages and their dependencies. Stage declaration order does not determine execution order; dependencies determine when a stage is eligible to run.
- A container build definition or a reference to a reusable image.
- Commands/steps for each stage.
- Output files to preserve and named inputs from upstream stages.
- Artifact/package identity, version label, file selection, and, provisionally, logical package dependencies.
- An optional target platform for a stage's container image; exact field syntax is provisional.

Each stage declares its preserved files in `outbox`. A downstream stage's `inbox` names an upstream stage and receives all files declared in that stage's `outbox`; it does not repeat a file list. An inbox alias establishes a dependency, and the stage can refer to its mounted input through that alias (for example, `${{ inbox.binaries }}`) rather than a hard-coded workspace path. Stages run only after their dependencies complete; independent stages have no implied ordering.

The service owns stage scheduling, isolation, transfer of declared files, artifact packaging, and storage integration. Keep pipeline syntax small and high-level; avoid requiring target repos to encode orchestration or infrastructure details.

Package dependencies should use a stable logical identity such as `namespace/name`, not a Git repository URL. The target pipeline should be able to select a package version and bind the resolved package contents to a named inbox alias. A package declaration identifies the package and version label and selects its contents; that declaration implicitly publishes it, without a separate publish block. Remote catalog/registry mappings and publisher authorization beyond first-publisher ownership remain open.

Human-readable package labels must resolve to immutable artifact digests before execution. Direct digest selectors already identify immutable content. When resolving a human-readable label, record both the requested label and resolved digest in the build-input manifest, structured build records, and logs; use the resolved digest in effective build identity. Preserve provenance from the consumed digest to its producing repository, commit, run, and artifact manifest. A package name is an abstract product identity and must not silently change when a source repository URL changes. These records must never contain secret values.

Platform selection recommendation: allow an optional explicit target such as `linux/amd64` or `windows/amd64`. If omitted, infer only when Dockerfile analysis plus resolved base-image metadata yields exactly one supported platform. Dockerfile text alone is not always sufficient (for example, build arguments, mutable/multi-platform base tags, and multi-stage builds can make the result ambiguous); reject ambiguity with a clear error and ask for an explicit platform rather than guessing. The resolved platform must be supported by the selected image-builder backend and a compatible execution node.

See [examples.md](examples.md) for an illustrative pipeline. Its file name, schema details, package syntax, and expression syntax remain provisional unless explicitly confirmed here.

The initial workspace layout should keep generated and transferred files outside the checkout. Proposed layout:

```text
/workspace/
  source/   # checked-out repository
  inbox/    # declared inputs from upstream stages
  outbox/   # declared outputs from this stage
  scratch/  # temporary stage-local files
```

Treat this as a proposal to validate during implementation, not a settled external interface.

## Operational and quality requirements

- **Scale:** The tool must be easy for one person to run and must also scale to enterprise use. Do not size designs by the current build frequency. Consider many concurrent builds and many users watching the same build, especially for live updates and log streaming.
- Local and hosted operation should share the same core domain behavior and configuration model.
- Configuration should be validated before it can schedule work; errors should identify the relevant file/field.
- Webhook handling should authenticate and validate provider requests and deduplicate deliveries where the provider supplies an event identifier.
- Build/run records must allow multiple runs for one repository commit, while the initial UI can default to avoiding redundant ordinary builds.
- UI/API requests to start builds should enqueue work and return without waiting for execution or completion. Reject a duplicate request for the same repository and commit while its job is queued or running, and expose that active state to the UI. A scheduler/worker system must limit dispatch based on available capacity rather than allowing unbounded work to overwhelm the service or execution cluster.
- A build's effective input identity must include the complete set of source revisions, resolved non-secret input parameters, and upstream artifact digests it consumes. This includes version strings supplied to build steps. Artifact metadata must preserve producer provenance (repository, commit, run, artifact digest and contents) and the mapping of those artifacts into the downstream build's inbox. Secret values must not enter build identity.
- Git-backed config changes initiated by the UI must be reviewable and recoverable from the control repo.
- Credentials must not be written to config, logs, artifacts, or persisted build details.
- Test external-system boundaries through interfaces and fakes in unit tests; use targeted integration tests for behavior that genuinely requires a provider, database, Kubernetes, or artifact backend.

## Implementation status

Phase-by-phase implementation notes are kept in [docs/implementation-status.md](docs/implementation-status.md).

## Recommendations (not yet confirmed)

- Use a modular monolith with clear packages for configuration, pipeline planning, scheduling, source control, webhook providers, Kubernetes execution, image building, artifacts, persistence, CLI, and web UI.
- Treat the UI as a client of the same application services used by the CLI.
- Provide an image-builder interface with a local Docker CLI implementation as the default and support for future remote/worker-pool builders.
- Use a local Docker executor by default, with separate adapters for Kubernetes and registered worker agents. Keep scheduling independent of the executor and select workers using target OS/architecture capability. Use explicit artifact/input transfer across remote workers rather than assuming shared local paths.
- Keep machine-specific runtime settings in the local config/environment, distinct from versioned control-repo pipeline configuration. Prompt for missing required settings during setup and save safe, non-secret values.
- Represent resolved build inputs as an immutable manifest and derive a stable input fingerprint from it. Include all non-secret declared parameters and resolved package digests; never include secret values. Keep scheduling admission separate from UI/API request handling; use bounded queues, worker concurrency, and resource-aware dispatch.
- Make Git writes explicit: the UI should create a commit on a configured branch or propose a change for review, rather than silently editing a remote default branch.
- Expose the full Git commit SHA as immutable build provenance. Derive a human-facing version from a Git release tag when available, with a configurable development-version policy for untagged commits; do not treat the SHA itself as semantic versioning.

## Open questions

Resolve these with the product owner before locking the corresponding implementation:

1. **Control-repo changes:** For initial operation, UI edits produce local, reviewable changes in the control-repo checkout. Should a later version add remote commit/branch/pull-request creation, and if so, which modes?
2. **Identity and authorization:** What authentication and roles are needed for local and hosted operation? Is local access trusted by default?
3. **Credential providers:** Which secret stores must be supported first (for example, Kubernetes Secrets, cloud secret managers, or a local OS credential store)? How are webhook secrets and Git read credentials provisioned, including the credentials Kubernetes stage pods use to clone?
4. **Interactive credential setup:** Which secure credential helper/store should be the first supported way to save credentials entered during setup? Until chosen, setup must save references only and provide clear instructions for environment variables or Git credential helpers.
5. **Artifact backends:** Artifactory is the intended remote backend; how is it configured and mapped? How are published packages removed, what happens to labels that point at a removed package, and what retention applies?
6. **Webhook endpoint details:** What stable path should replace the illustrative `WEBHOOK_PATH`, and what provider-specific webhook secret rotation/verification behavior is required? The externally reachable base URL and port are infrastructure configuration, not values users should be prompted to invent in application setup.
7. **Windows agent management:** How are physical Windows agents installed, authenticated, registered, updated, and monitored?
8. **Kubernetes baseline:** Which Kubernetes versions, namespaces, tenancy model, and cluster permissions are expected for advanced mode?
9. **Pipeline schema:** What should the stable file name and full schema be? Should steps be shell commands only, or include built-in actions such as archive/sign/publish? The optional version-field behavior is confirmed: omission means version 1, and explicit versions are reserved for later breaking schemas when they cannot be inferred automatically.
10. **Run deduplication:** What defines the “same” ordinary build (repo + commit, or repo + commit + pipeline/config revision), and when may a user explicitly request another run?
11. **Business logic pipelines:** How are control-repo pipelines selected, versioned, and allowed to interact with target-repo source and outputs?
12. **Persistence technology:** Is SQLite sufficient for local mode, with PostgreSQL for hosted or shared installations?
13. **Versioning policy:** What exact labels and branch/tag rules should the control-repo versioning function use for engineering, `main`, release tags, and other refs? The orchestrator-owned deterministic version function and `build.version` input are confirmed; specific conventions remain open.
14. **Package catalog and authorization:** How are namespaces claimed and publishers authorized beyond first-publisher ownership, and how are package names mapped to remote storage backends? Should publishing a package trigger builds of its consumers, and how are labels managed from the UI?
15. **Scheduling policy:** Which resource dimensions and fairness rules should govern admission and prioritization (for example, local limits, cluster capacity, per-repo limits, or organization quotas)?
16. **Module path for `go install`:** The Go module is `app`, so the command cannot be installed with `go install <module>/cmd/<name>@version`. If that install route is wanted, set the module path to the repository URL (which will have been renamed by then) and update the imports.

## Acceptance direction

An initial release is ready for user trials when a local user can configure a control repo, use default local Docker execution and SQLite/local artifact storage, configure a GitHub target repo, discover its branches/head commit, trigger a pipeline through UI/CLI or a reachable verified webhook, view/search run details, transfer declared outputs between isolated stages, and store the resulting artifact using configured rules. Tool-authored control-repo configuration changes must be committed and pushed; external changes must synchronize locally at startup and through a verified control-repo webhook. Advanced Kubernetes and Windows-agent execution must be capability-aware and clearly report unavailable platforms rather than silently claiming support.
