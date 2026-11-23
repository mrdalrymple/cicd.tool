# Requirements

This document is the authoritative product requirements record. Coding agents must read it before implementation. Update it when the user supplies new information; mark new information as confirmed and revise the architecture plan when needed. Keep recommendations and open questions separate from confirmed requirements.

## Product goal

Build a simple, Git-focused CI/CD tool that builds target repositories from concise, high-level pipeline configuration. Users can run the service locally or access it as a hosted web application. Its configuration is code: the Git-backed control repo is the source of truth, and persistent GUI edits must be reflected there.

## Confirmed decisions

- **Language:** Go is the default. Change only if implementation evidence shows a better fit.
- **Control repository:** The repository containing service configuration and reusable platform pipelines is currently called the **control repo** (recommended replacement for “platform repo”). Confirm the final product terminology before broad user-facing use.
- **Configuration format:** YAML.
- **First Git provider:** GitHub. Keep provider-specific functionality behind adapters so additional Git hosts can be added without changing the core model.
- **First usable mode:** Local CLI and local web UI. Hosted web operation is also a product requirement.
- **Secrets:** Store references, not secret values, in configuration. Resolve secrets from environment or an external secret store at runtime.
- **Infrastructure configuration:** Support either a separate infrastructure repo or a distinct location in the control repo; allow the installation to choose. Infrastructure configuration must never be placed in target repos.
- **Initial execution:** All pipeline jobs use Kubernetes. The service itself should run on Windows and Linux.
- **Database:** Cache repository metadata and build/run information. It must be possible to reconstruct that information from Git hosts and build/artifact sources after a database wipe.
- **Run model:** Aim for one ordinary build per commit, while the internal model supports multiple runs for a commit (for example, retries or rebuilds).
- **Scheduling:** Build creation, dispatch, and progress/result collection must happen asynchronously so they do not hold up UI/API responses. Scheduling must apply backpressure and admit work only at a pace supported by available system resources.
- **Cross-repository inputs:** A repository build may consume outputs from another repository's build. Build identity must account for all effective inputs, including the consuming repository's commit and the exact upstream artifact content. Track artifact digests back to the producing repository commit/run and the artifacts included in the consuming build's inbox.
- **User interface:** Primarily visualize, search, and inspect repositories and build details. Users can request a build for a commit without an associated build. If the build has no inputs, the initiating user need not be recorded.
- **Pipeline responsibilities:** Target pipeline files describe build intent, stage dependencies, stage inputs/outputs, and artifact contents. Control-repo configuration defines infrastructure, artifact storage/destination rules, container-build services, and reusable business logic.
- **Container images:** A stage can select a Dockerfile-based build environment. Reuse built images from a configured container store using a digest derived from the Dockerfile/build context; support rebuilding images.
- **Stage execution:** Stages run in separate containers and in dependency order. Explicit stage inputs and outputs are transferred outside the checked-out source tree.
- **Artifacts:** The target pipeline selects files that form a package, not the storage backend or destination. The control repo configures packaging/storage rules. A local-filesystem default is required.
- **Container builds:** Image construction is handled by a configurable external service. Linux-on-Kubernetes is the initial direction. Windows image building is unresolved and may require Windows-capable workers or a separate builder.
- **Webhook triggers:** Accept Git-host webhooks through pluggable provider adapters.
- **Target repo metadata:** On addition, cache the repository’s branches and head commit.
- **Self-hosting/business logic:** The CI/CD tool can define control-repo pipelines for work on target repos that does not belong in those repos.
- **Testing:** Structure code so ordinary changes can be verified quickly with unit tests. Integration tests may exist, but run them when affected; prefer targeted integration tests during development.
- **Documentation:** Keep `README.md` concise and focused on getting started. Put detailed design and feature information in `docs/architecture.md` or other focused documents.
- **Example alignment:** Maintain `examples.md` as the illustrative pipeline reference. Keep its behavior consistent with this document and `docs/architecture.md`; update all three together when pipeline semantics change. The example must label unresolved syntax as provisional rather than making it a requirement.

## Pipeline model requirements

A target pipeline should express:

- Stages and their dependencies. Stage declaration order does not determine execution order; dependencies determine when a stage is eligible to run.
- A container build definition or a reference to a reusable image.
- Commands/steps for each stage.
- Output files to preserve and named inputs from upstream stages.
- Artifact/package file selection.

Each stage declares its preserved files in `outbox`. A downstream stage's `inbox` names an upstream stage and receives all files declared in that stage's `outbox`; it does not repeat a file list. An inbox alias establishes a dependency, and the stage can refer to its mounted input through that alias (for example, `${{ inbox.binaries }}`) rather than a hard-coded workspace path. Stages run only after their dependencies complete; independent stages have no implied ordering.

The service owns stage scheduling, isolation, transfer of declared files, artifact packaging, and storage integration. Keep pipeline syntax small and high-level; avoid requiring target repos to encode orchestration or infrastructure details.

See [examples.md](examples.md) for an illustrative pipeline. Its file name, schema details, and expression syntax remain provisional unless explicitly confirmed here.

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

- Local and hosted operation should share the same core domain behavior and configuration model.
- Configuration should be validated before it can schedule work; errors should identify the relevant file/field.
- Webhook handling should authenticate and validate provider requests and deduplicate deliveries where the provider supplies an event identifier.
- Build/run records must allow multiple runs for one repository commit, while the initial UI can default to avoiding redundant ordinary builds.
- UI/API requests to start builds should enqueue work and return without waiting for execution or completion. A scheduler/worker system must limit dispatch based on available capacity rather than allowing unbounded work to overwhelm the service or execution cluster.
- A build's effective input identity must include the complete set of source revisions and upstream artifact digests it consumes. Artifact metadata must preserve producer provenance (repository, commit, run, artifact digest and contents) and the mapping of those artifacts into the downstream build's inbox.
- Git-backed config changes initiated by the UI must be reviewable and recoverable from the control repo.
- Credentials must not be written to config, logs, artifacts, or persisted build details.
- Test external-system boundaries through interfaces and fakes in unit tests; use targeted integration tests for behavior that genuinely requires a provider, database, Kubernetes, or artifact backend.

## Recommendations (not yet confirmed)

- Use a modular monolith with clear packages for configuration, pipeline planning, scheduling, source control, webhook providers, Kubernetes execution, image building, artifacts, persistence, CLI, and web UI.
- Treat the UI as a client of the same application services used by the CLI.
- Use content-addressed image identity based on the Dockerfile and relevant build context, not only the Dockerfile bytes, to avoid stale image reuse.
- Use Kubernetes Jobs for stage execution and an explicit artifact/input transfer mechanism rather than relying on shared node-local paths.
- Represent resolved build inputs as an immutable manifest and derive a stable input fingerprint from it. Keep scheduling admission separate from UI/API request handling; use bounded queues, worker concurrency, and resource-aware dispatch.
- Make Git writes explicit: the UI should create a commit on a configured branch or propose a change for review, rather than silently editing a remote default branch.
- Expose the full Git commit SHA as immutable build provenance. Derive a human-facing version from a Git release tag when available, with a configurable development-version policy for untagged commits; do not treat the SHA itself as semantic versioning.

## Open questions

Resolve these with the product owner before locking the corresponding implementation:

1. **Control-repo writes:** Should UI edits commit directly to a selected branch, create a branch and pull request, or support both as a policy?
2. **Identity and authorization:** What authentication and roles are needed for local and hosted operation? Is local access trusted by default?
3. **Credential providers:** Which secret stores must be supported first (for example, Kubernetes Secrets, cloud secret managers, or a local OS credential store)? How are webhook secrets and Git read credentials provisioned?
4. **Artifact backends:** Which remote artifact/object stores are required for the first release? What retention and naming rules apply?
5. **Windows target builds:** Must the first release build Windows targets, or is host-side Windows support enough initially? If required, which Kubernetes Windows-node/container model is available?
6. **Kubernetes baseline:** Which Kubernetes versions, namespaces, tenancy model, and cluster permissions are expected?
7. **Pipeline schema:** What should the stable file name and schema be? Should steps be shell commands only, or include built-in actions such as archive/sign/publish?
8. **Run deduplication:** What defines the “same” ordinary build (repo + commit, or repo + commit + pipeline/config revision), and when may a user explicitly request another run?
9. **Business logic pipelines:** How are control-repo pipelines selected, versioned, and allowed to interact with target-repo source and outputs?
10. **Persistence technology:** Which database should be the initial cache? Is SQLite sufficient for local mode, with a different supported database for hosted mode?
11. **Versioning:** What should untagged builds use as their human-facing version, and how should release tags map to package versions?
12. **Cross-repository pipeline syntax:** How should a target declare an upstream repository/build and select its published artifacts? The schema should refer to immutable build/artifact identities rather than a mutable branch head.
13. **Scheduling policy:** Which resource dimensions and fairness rules should govern admission and prioritization (for example, cluster capacity, per-repo limits, or organization quotas)?

## Acceptance direction

An initial release is ready for user trials when a local user can select or create a control repo, configure a GitHub target repo, discover its branches/head commit, trigger a Kubernetes-backed pipeline through UI/CLI or a verified webhook, view/search run details, transfer declared outputs between isolated stages, and store the resulting artifact using configured rules. Configuration changes made in the UI must be visible as Git changes. Any unsupported Windows image-building path must be clearly documented rather than silently presented as working.
