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
5. Resolve the target pipeline and any control-repo business-logic pipeline; construct a validated dependency graph.
6. Create a distinct run record. Normal trigger policy avoids unnecessary duplicates, but the model permits more than one run per commit.
7. Ensure required stage images exist or request a rebuild through the configured image-building service.
8. Schedule each stage as an isolated Kubernetes workload after its dependencies complete. Transfer only declared inputs and outputs.
9. Package declared artifacts and send them to the configured backend. Keep the local filesystem backend available for local use.
10. Persist state and searchable metadata in the cache; present logs, stage outcomes, artifacts, and run details in CLI/UI.

## Configuration and pipeline design

Keep target-repo pipeline files small: stages, dependencies, execution environment, steps, declared files, and artifact selection. Put infrastructure, artifact destinations, container build mechanics, credential references, and organization-specific reusable logic in the control repo or external services.

Model the pipeline as a directed acyclic graph. Validate missing dependencies, cycles, invalid paths, and incompatible artifact declarations before scheduling. Execute one stage per isolated container. A stage receives a fresh checkout plus only its declared inputs; it exports only declared outputs. Use a workspace outside the repository checkout, with a proposed structure of `source/`, `inbox/`, `outbox/`, and `scratch/`.

Use content-addressed image references derived from the image build inputs. The cache key should include the Dockerfile and relevant build context/configuration, not only the Dockerfile. Registry selection, builder implementation, and rebuild policy belong in control-repo configuration.

Artifact rules are split by responsibility: the target pipeline selects package contents; control-repo configuration determines package format, storage backend, destination, and naming rules. The default local backend writes outside the source checkout.

## Windows and Linux

The application should be buildable and runnable on Windows and Linux. Kubernetes execution is the initial build backend. Schedule jobs based on their required OS/runtime and available compatible cluster nodes. Do not equate running the controller on Windows with being able to build Windows containers. Windows container construction and Kubernetes Windows worker requirements need an explicit proof-of-concept and a documented support decision before promising that capability.

## Persistence and run identity

Persist repositories, branches, head commits, run state, stage state, and searchable summaries as a cache. Define refresh/reconciliation paths so cached repository information can be rebuilt from source control and build/artifact records can be reconstructed as far as configured retention allows.

Give each run its own identity rather than using commit SHA as the primary key. The initial trigger policy can avoid creating a normal duplicate run, while explicit retry/rebuild capabilities remain possible. Decide whether pipeline/config revision participates in ordinary-build uniqueness before finalizing that policy.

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
- **Configuration drift:** Make Git the source of truth and route UI edits through explicit Git changes; treat the database strictly as a cache.
- **Secret leakage:** Store references only, scope credentials to jobs, and test that logs, artifacts, and persisted metadata do not contain secret values.
- **Unbounded pipeline syntax:** Keep the initial schema small and validate it strictly; add built-in actions only for clear recurring use cases.
