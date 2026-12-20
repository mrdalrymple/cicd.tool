# Implementation status

A record of what each delivery phase implemented. Product decisions live in [requirements.md](../requirements.md); intended boundaries live in [architecture.md](architecture.md).

## Phase 2 implementation status

The current Phase 2 implementation provides a provider-neutral Git adapter for repository discovery and branch/head refresh, manual, signed GitHub push-webhook, and polling trigger entry points, local Docker image/stage execution, SQLite run/stage records, workspace-local filesystem storage for stage outputs, and a filesystem package store with cross-repository dependency resolution. The local webhook route is `/github/webhook`; `CICD_WEBHOOK_SECRET` supplies the runtime GitHub HMAC secret. Polling checks every registered branch head at a configurable interval (five minutes by default). These command names and the route describe the current implementation, not a finalized external API.

The explicit `cicd run` command executes manual builds inline. Polling, target-repository webhooks, and UI/API requests enqueue work in the workspace SQLite database; `cicd serve worker` claims and executes those jobs separately. Queue capacity applies backpressure to producers. Worker leases recover jobs after a process interruption; failed pipeline executions are recorded and are not automatically retried. Jobs whose Docker engine is unreachable are held as blocked, without a run record, until retried or dismissed from the Builds page. Control-repository push webhooks synchronize the control checkout rather than enqueueing a build. The initial Docker executor runs shell steps using `sh` and is intended for Linux container images; Windows container execution, Kubernetes, and hosted deployment are outside this slice. Runs record the packages they consumed and published with their digests; canonical effective-input manifests and effective build identity are not yet computed. Removing packages, remote package stores, triggering consumer builds, and stable pipeline syntax remain unimplemented or provisional.

## Phase 2.1 implemented boundary refinement

Repository add and refresh operate through a provider-neutral Git adapter. It maintains bare mirrors under `<workspace>/repositories`, fetches and prunes remote refs, reads branch heads from Git, and updates the SQLite cache. Manual builds and worker-executed queued builds refresh registered repositories and ensure the requested full commit is available in the mirror before checkout. The GitHub webhook adapter authenticates and validates push deliveries, then atomically deduplicates and queues target pushes; a control-repo push instead fast-forwards the local control checkout. Polling uses bounded parallel Git fetches, durable per-branch snapshots, and the same database queue; newly registered repositories are baselined without building their existing heads. Hosting APIs are not used for repository discovery or branch/head state. Git URLs containing embedded credentials are rejected; private access uses Git's configured credential mechanisms.

Deleted-ref webhook behavior remains open. The current GitHub adapter rejects deleted push events, and normal Git refresh prunes stale refs; neither behavior establishes the unresolved product policy for deleted-ref deliveries.

## Phase 3 implementation boundary

The local implementation now includes a loopback web UI/API for repository and run inspection and commit build requests, a bounded SQLite build queue, a lease-based build worker, stage platform fields, worker-platform capability matching, control-repo synchronization and pushed tool-authored changes, and `CICD_WORKSPACE` fallback for workspace selection. UI/API build requests reject a commit that already has a queued or running job, and the Builds page reports that active state instead of offering another build action. `cicd serve` starts all available components by default; if the webhook secret is missing, it warns and continues without the listener. Naming one or more of `ui`, `packages`, `info`, `webhook`, `poll`, and `worker` starts exactly that selection, and explicitly selecting `webhook` requires the secret. All HTTP components share `--addr`; the UI is at `/`, Info is under `/info`, and the webhook remains at `/github/webhook`. Polling defaults to five minutes, and worker concurrency defaults to the workspace configuration or two. Producers and workers in the same process share the workspace database.

Kubernetes and Windows physical-worker execution remain capability-aware advanced integrations rather than silently claimed backends. Platform declarations are validated as `OS/architecture` values, and registered workers must explicitly advertise support. The web UI/API is local and loopback-bound by default; hosted authentication and authorization remain out of scope.

## Phase 4 implementation boundary

The hosted-operation boundary now includes workspace configuration fields for an external base URL, bearer authentication, database selection, artifact backend selection, secret references, build concurrency, queue size, and artifact retention. Secrets are resolved from runtime references rather than persisted plaintext values. The web UI/API supports bearer authentication when configured, a health endpoint, database queue status, worker heartbeat/readiness diagnostics, and cancellation requests.

SQLite remains the local database; PostgreSQL and remote artifact/object stores remain optional external backends behind configuration and interfaces rather than silently assumed implementations. Retention pruning removes expired run, stage, and delivery records through the cache store. Queue state exposes running, queued, succeeded, failed, and cancelled job counts. Run records retain attempt counts and effective-identity fields for retry and provenance workflows.

Hosted TLS, tenant policy, external database migrations, remote secret-store implementations, remote artifact backends, and provider adapters beyond GitHub remain integrations behind explicit configuration and interfaces.


## Kubernetes execution

`execution_backend: kubernetes` runs each stage in a pod through `kubectl` (`internal/execution/kubernetes.go`), paired with the local Docker engine for images (`execution.Cluster`). Config needs `kubernetes.context` and `kubernetes.namespace`. Source and inbox are copied into the pod and the workspace is copied back; the pod-clones-the-commit design in the architecture notes is not built. `status agent` reports the cluster read-only. Verified for real only on a single-node Linux minikube cluster; image delivery to a cluster (pushing to a registry), Windows nodes, and a full pipeline run through the build service are not verified. Details and the unverified list are in [operations.md](operations.md#execution-backend).

## Web UI: builds and packages

Build pages at `/runs/{id}` and the commit view show each build's consumed and published packages and link commits to their hosting service (`source_links` configures other hosts). Pages update by polling shared, ETagged responses. A read-only Packages tab browses the package store and downloads files. Package versions can be stored loose, as `zip`, or as `tar.zst`, and downloaded whole, as set by the control repo's `package_storage`. Live log streaming and per-stage artifact collection are deferred. New branches appear only after a reload. Known scale limits: a package's page reads every version's manifest, consuming builds come only from this workspace's records, and the commit list reads the status of every run in the repository.

## Credentials

Built (`internal/credentials`, plus wiring in `internal/build`, `internal/cli`, `internal/controlrepo`, `internal/localdata`): a `SecretProvider` interface with the `env` and built-in providers; typed credentials (`token`, `basic`, `file`); a default-deny `allowed` list; the encrypted workspace store and the `secret set|delete|list` command; a `credentials` map in the control repo's `repositories.yaml`; the stage `credentials:` list, resolved before the stage's container is set up and injected as environment variables on the local Docker backend, with best-effort masking of the values in step output and errors; the webhook secret as the `webhook-secret` credential, defaulting to `CICD_WEBHOOK_SECRET`; and the audit trail in `data.db` with retention, daily rollups and last-used.

Also built: a read-only Credentials tab (`/credentials`, `/api/credentials`) in the `ui` component. It lists each definition with its provider, allowed list, per-field reference and injected variable name, whether a value exists (`set`, `not set`, or `unknown` for a provider it cannot check, such as a future CyberArk one), last use, and recent audit events. It never shows or accepts a value.

Kubernetes injection is built for Linux pods: values travel over `kubectl exec` standard input into a memory-backed volume that the command's shell reads and deletes, with no Secret object. It is tested against a fake `kubectl` and a real local `sh` (quoting round-trip), not against a real cluster. Windows pods refuse credentials.

The Git read credential is built: a control-repo credential named `git-read` (token or basic) is used for the controller's clone, fetch and `ls-remote` of target repositories over HTTP(S), through `GIT_CONFIG_*` environment variables, and is checked against real `git` and a local HTTP server. Without the definition, Git uses the host's own configuration as before.

Image push is built and off by default: the control repo's `images.push` (with an `images.prefix` that names a registry host, and an optional `basic` credential) makes each build push its stage image and moving `latest` tag. The login goes through a private temporary Docker config directory. It is tested with a fake Docker, not against a real registry or cluster. Not built: pull secrets for the cluster's own pulls from a private registry.

Not built: file-type injection; remote worker agents; the CyberArk provider; `secret rotate-key`; and applying the Git read credential to the control repo's own checkout and to SSH remotes. Credential values for the `env` provider are read from the controller's process environment. Names, YAML keys and the CLI are provisional, like the rest of the pipeline syntax.
