# Architecture and delivery plan

This is the working plan for the CI/CD tool. It records intended boundaries and an implementation sequence, not a promise that every optional capability belongs in the first release. See [requirements.md](../requirements.md) for confirmed requirements and unresolved decisions.

## Direction

Use Go and a modular monolith for the first release. Keep a single core application and expose it through a CLI and a web UI/API. In local mode, the CLI starts or operates the local service; hosted mode runs the same application services behind a web endpoint. Avoid splitting services until scale or deployment needs justify it.

Use a Git-backed **control repo** as the source of truth for platform, infrastructure (when colocated), and reusable pipeline configuration. The database is a rebuildable index/cache. A GUI configuration change must become an explicit Git change; the exact branch/commit/pull-request workflow remains an open product decision.

Prefer interfaces at boundaries with independent lifecycles or external dependencies:

- Source control and webhook providers.
- Configuration loading, validation, and Git write-back.
- Persistence/cache.
- Kubernetes execution.
- Container image building and registry access.
- Artifact packaging and storage.
- Secret resolution.

Keep the stage graph, pipeline validation, build/run state transitions, and configuration rules independent of Kubernetes and provider SDKs. CLI and web endpoints should call the same application services.

## Main runtime flow

1. On startup, load local settings and let the user select an existing control repo or create one.
2. Load and validate control-repo configuration. Report path-qualified errors before enabling builds.
3. Register a target Git repo, fetch its branches and head commit, and refresh the rebuildable metadata cache.
4. Receive a manual or provider webhook trigger. Authenticate provider webhooks, validate event shape, and deduplicate deliveries where possible.
5. Resolve the target pipeline and any control-repo business-logic pipeline; construct a validated dependency graph, including cross-repository build/artifact dependencies.
6. Resolve all immutable inputs into a build-input manifest, including source revisions, all non-secret declared input parameters, and upstream artifact digests with producer provenance. If a version string is injected into build steps or binaries, include its resolved value. Derive build uniqueness from this complete input set, while assigning each execution its own run identity. Never include secret values in manifests or fingerprints.
7. Record and enqueue the request, then return promptly to the UI/API caller; do not wait for image preparation or pipeline execution.
8. A resource-aware scheduler dispatches eligible work at a pace supported by available capacity. Workers observe execution and report progress/results asynchronously.
9. Ensure required stage images exist or request a rebuild through the configured image-building service.
10. Schedule each stage as an isolated Kubernetes workload after its dependencies complete. Transfer only declared inputs and outputs.
11. Package declared artifacts and send them to the configured backend. Keep the local filesystem backend available for local use.
12. Persist state and searchable metadata in the cache; present logs, stage outcomes, artifacts, and run details in CLI/UI without tying request latency to job progress.

## Configuration and pipeline design

Keep target-repo pipeline files small: stages, dependencies, execution environment, steps, declared files, and artifact selection. Put infrastructure, artifact destinations, container build mechanics, credential references, and organization-specific reusable logic in the control repo or external services.

See the root [examples.md](../examples.md) for the working pipeline example. Keep the example's semantics aligned with this architecture and [requirements.md](../requirements.md); mark unresolved syntax as provisional and update these documents together when the model changes.

The pipeline schema version is optional: omission means version 1. Require an explicit version only for a later breaking schema when it cannot be inferred automatically.

Model the pipeline as a directed acyclic graph. Validate missing dependencies, cycles, invalid paths, and incompatible artifact declarations before scheduling. Execute one stage per isolated container. A stage receives a fresh checkout plus only its declared inputs; it exports only declared outputs. Use a workspace outside the repository checkout, with a proposed structure of `source/`, `inbox/`, `outbox/`, and `scratch/`.

## Version resolution

The control-repo workflow orchestrator computes the build version before starting the target pipeline. Treat version generation as a deterministic function of an immutable build context (such as the triggering ref, commit, and resolved package inputs), rather than hard-coding branch policy into each target repository. Expose the result as `build.version` to build steps and package metadata.

The control repo can define different rules for engineering branches, `main`, and release tags. For example, an illustrative policy could use a unique development label for engineering, a candidate label for `main`, and the Git tag for releases. Exact labels and policy are installation choices, not global defaults. The function must resolve before scheduling/execution and its result is recorded among the effective inputs whenever it affects produced bytes. If the version only labels an otherwise identical package, it remains package metadata and does not by itself require recompilation.

Keep the version function deterministic and auditable: same immutable context and policy revision should yield the same result. Avoid implicit wall-clock or mutable external values; if such a value is intentionally used, capture it as an explicit input. Never pass secret values to the function or include them in its output record.

Use content-addressed image references derived from the image build inputs. The cache key should include the Dockerfile and relevant build context/configuration, not only the Dockerfile. Registry selection, builder implementation, and rebuild policy belong in control-repo configuration.

Cross-repository build dependencies extend the DAG across repositories. Expose upstream outputs as logical packages (for example, `namespace/name`) rather than coupling consumers to producer repository URLs. Resolve selected package versions to immutable completed artifacts before downstream execution. Store a content digest and provenance for each artifact, including producer repository, source commit, run, and artifact manifest. Record which artifact digests populate each downstream inbox. Derive the downstream build's effective input fingerprint from a canonical manifest of source revisions, relevant configuration revisions, all resolved non-secret input parameters, and upstream artifact digests, so changed inputs produce a distinct build identity even when the downstream commit is unchanged. If a version string is injected into build steps or binaries, its resolved value is an input and must affect identity. Never include secret values in the manifest or fingerprint.

Target pipelines declare artifact package identity, version label, and contents; this declaration implicitly makes the package available according to configured artifact/catalog policy, with no separate publish step. A dependency may select a human-readable artifact label (such as `2.4.1`) or the package content digest directly; the digest is also an implicit immutable label. Resolve human-readable labels to immutable digests before execution and record and log both the requested label and resolved digest in the build's input/provenance records. The resolved digest, not a mutable label, participates in effective build identity. The control repo/catalog maps logical package namespaces to storage backends and authorized publishers; target pipelines do not contain registry URLs, credentials, or storage policy. Retain the package coordinate and human-readable label as discoverable metadata, but use immutable content digests and producer provenance as the integrity and traceability identity. Never include secret values in these records or logs. Exact coordinate syntax, catalog ownership, and authorization remain open; see the provisional example in [examples.md](../examples.md).

Artifact rules are split by responsibility: the target pipeline selects package contents; control-repo configuration determines package format, storage backend, destination, and naming rules. The default local backend writes outside the source checkout.

## Scheduling and responsiveness

The UI/API accepts, validates, and records build requests, then enqueues work; it does not synchronously execute builds or wait for progress/results. A scheduler and worker pool handle dispatch and observation asynchronously. Keep queueing/admission policy separate from HTTP handlers and pipeline execution adapters.

Bound concurrency and apply backpressure using available execution/service capacity. Work may remain queued until resources are available; the scheduler should avoid flooding Kubernetes or allowing progress polling to consume resources needed for execution. Expose queued/running states and progress through the cache/API. The exact queue technology, resource dimensions, fairness, and prioritization remain design decisions.

## Windows and Linux

The application should be buildable and runnable on Windows and Linux. Kubernetes execution is the initial build backend. Schedule jobs based on their required OS/runtime and available compatible cluster nodes. Do not equate running the controller on Windows with being able to build Windows containers. Windows container construction and Kubernetes Windows worker requirements need an explicit proof-of-concept and a documented support decision before promising that capability.

## Persistence and run identity

Persist repositories, branches, head commits, run state, stage state, and searchable summaries as a cache. Define refresh/reconciliation paths so cached repository information can be rebuilt from source control and build/artifact records can be reconstructed as far as configured retention allows.

Give each run its own identity rather than using commit SHA as the primary key. Separately compute a stable effective-input identity from the canonical build-input manifest. It includes the consumer source commit, relevant pipeline/config revisions, all resolved non-secret input parameters, and immutable identities/digests of consumed upstream artifacts; the same commit with a changed version parameter or upstream artifact is a different effective build. Keep producer provenance and downstream inbox membership queryable. Secret values must not appear in the manifest or fingerprint. The initial trigger policy can avoid creating a normal duplicate for identical effective inputs, while explicit retry/rebuild capabilities remain possible.

## Delivery plan

### Phase 0 — Resolve decisions and validate risks

- Confirm control-repo Git write flow, authentication, secret-store baseline, artifact backend, and initial database.
- Prototype Kubernetes stage execution and input/output transfer.
- Verify target-OS scheduling and determine the first-release position on Windows builds.
- Define and validate a minimal YAML pipeline schema and path-safety rules.

### Phase 1 — Core domain and local foundation

- Establish Go module, package boundaries, configuration validation, pipeline graph, and run state model.
- Build unit-testable application services behind external-system interfaces.
- Implement CLI startup, control-repo selection/creation, and config validation.
- Implement local persistence/cache and a rebuild/refresh path.

### Phase 2 — GitHub and Kubernetes vertical slice

- Add GitHub repository discovery, branch/head refresh, and authenticated webhook handling.
- Add manual trigger and webhook trigger paths using a shared build application service.
- Execute a minimal dependency-ordered pipeline as separate Kubernetes jobs.
- Transfer declared stage outputs/inputs outside the checkout and publish one local artifact backend.
- Record run/stage outcomes and expose them through the CLI.

### Phase 3 — Local web UI and configuration write-back

- Add a web UI focused on repository/build search and run detail visualization.
- Add the ability to trigger a build for a commit that has no matching build.
- Ensure configuration edits are validated and represented as explicit Git changes.
- Keep UI and CLI on the same application-service APIs.

### Phase 4 — Hosted operation and integrations

- Add hosted authentication/authorization, deployment configuration, and production database as chosen.
- Add configured remote artifact storage and secret-store integrations.
- Add further Git webhook/provider adapters without changing core domain behavior.
- Validate operational concerns such as retries, cancellation, retention, observability, and tenancy.

## Testing strategy

- Keep domain and application behavior covered by focused Go unit tests with fakes for external dependencies.
- For ordinary code changes, run relevant unit tests only.
- Add targeted integration tests for provider webhook contracts, Kubernetes job execution, database behavior, and artifact storage. Run them when those boundaries or their contracts change.
- Maintain a small end-to-end smoke path for release readiness; do not make it the default feedback loop for unrelated changes.

## Key risks and mitigations

- **Windows image building:** Kubernetes does not remove Windows container host constraints. Prove compatible Windows nodes/build services or explicitly defer Windows target builds.
- **Artifact transfer:** Kubernetes pods may not share local files. Choose a durable transfer mechanism that works across nodes and does not rely on controller-local paths.
- **Scheduling overload:** Use bounded work queues and resource-aware admission so bursts of webhooks do not degrade UI/API responsiveness or overwhelm Kubernetes.
- **Cross-repository reproducibility:** Resolve mutable references to immutable runs and artifact digests, and retain provenance manifests so downstream builds are identifiable by their full input set.
- **Configuration drift:** Make Git the source of truth and route UI edits through explicit Git changes; treat the database strictly as a cache.
- **Secret leakage:** Store references only, scope credentials to jobs, and test that logs, artifacts, and persisted metadata do not contain secret values.
- **Unbounded pipeline syntax:** Keep the initial schema small and validate it strictly; add built-in actions only for clear recurring use cases.
