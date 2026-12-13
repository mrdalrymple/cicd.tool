# Pipeline example

This is the working example for the proposed target-repository pipeline format. It demonstrates the intended behavior, but the exact file name, YAML schema, and expression syntax are not yet finalized. Package dependency and publication syntax below is especially provisional. See [requirements.md](requirements.md) for authoritative requirements and open questions, and [docs/architecture.md](docs/architecture.md) for design boundaries.

The proposed file location is `.cicd/pipeline.yaml`.

The target pipeline consumes a version resolved by the control-repo workflow orchestrator; it does not define the branch/tag versioning algorithm itself:

```yaml
# Schematic control-repo workflow configuration; exact syntax is undecided.
workflows:
  target-build:
    version:
      function: release-version

functions:
  release-version:
    # Pseudocode illustrating policy, not proposed executable syntax.
    when:
      - ref.is_release_tag: return ref.tag
      - ref.branch == "main": return "candidate-" + commit.short_sha
      - ref.branch == "engineering": return "engineering-" + commit.short_sha
      - otherwise: return "dev-" + commit.short_sha
```

The orchestrator resolves this function from the immutable trigger context before scheduling the target pipeline and passes its result as `build.version`. These branch rules and labels are illustrative only.

```yaml
dependencies:
  shared-library:
    package: acme/shared-library
    version: "2.4.1"
  pinned-library:
    package: acme/shared-library
    version: "sha256:<package-digest>"

stages:
  build:
    container:
      dockerfile: build/Dockerfile
      context: .
      platform: linux/amd64
      # Optional; infer only if the Dockerfile and resolved base image make it unambiguous.
      # platform: linux/amd64
    inbox:
      shared-library: dependency.shared-library
      pinned-library: dependency.pinned-library
    steps:
      - ./build.sh --version "${{ build.version }}" --library "${{ inbox.shared-library }}" --pinned-library "${{ inbox.pinned-library }}"
    outbox:
      - mytool
      - mytool.lib

  installer:
    container:
      dockerfile: build/Dockerfile
      context: .
    inbox:
      binaries: build
    steps:
      - ./build-installer.sh --binaries "${{ inbox.binaries }}"
    outbox:
      - build/bin/mytool-installer

artifacts:
  release:
    package: acme/mytool
    version: "${{ build.version }}"
    files:
      - from: build/mytool*
        to: raw_binaries/
      - from: installer/build/bin/mytool-installer
        to: /
```

## Intended behavior

- Omitting the pipeline schema version means version 1. Add an explicit version only for a later breaking schema when the version cannot be determined automatically.
- `stages` is a mapping; declaration order has no execution meaning.
- The `installer` stage depends on `build` because its `inbox.binaries` refers to `build`. It receives all files declared in `build.outbox`; the consumer does not repeat the file list.
- `${{ inbox.binaries }}` represents the mounted input location for that alias. The runner resolves it safely for the command environment; pipelines should not hard-code workspace paths.
- `outbox` declares which files a stage preserves for downstream stages and artifacts. Paths are relative to the stage's source checkout.
- `artifacts.release` declares a package, selects files from stage outputs, and maps them to paths inside the package. `/` means the package root. Declaring the artifact implicitly makes it available for storage/consumption according to control-repo policy; no separate `publish` block is needed. The control repo, not this pipeline, chooses package format, storage backend, and destination.
- `dependencies` uses a logical package coordinate (`namespace/name`) and an artifact label, not a Git URL. A human-readable release label such as `2.4.1` and a content-addressed package SHA such as `sha256:...` are both valid selectors. The digest acts as an implicit, immutable label and selects that exact package content.
- A declared package dependency can be bound to a stage inbox alias. The runner materializes the resolved package and exposes its location through `${{ inbox.shared-library }}`; the consumer does not need to know the package registry URL or local workspace path.
- When a human-readable label is selected, the system records and logs both that requested label and the actual resolved package digest. The digest is included in the build's effective input identity.
- If `build.version` is injected into the build command or binary, its resolved value is a build input and contributes to effective build identity. More generally, identity includes all resolved non-secret parameters and input package digests; changing any of them creates a distinct build identity. A version used only as package metadata need not change the compiled build identity, though it remains recorded as package metadata.
- The control-repo workflow orchestrator supplies `build.version` using a configurable versioning function/policy evaluated before execution. The target pipeline consumes that value; branch/tag-to-version rules belong to the control repo.
- Version generation should be deterministic for the same immutable trigger context and policy revision. If a version function uses mutable data such as the current time, that resolved value must be captured as an explicit input.
- The package name and version label are metadata on the artifact declaration. The control repo maps that package namespace to a configured package catalog/registry and storage backend. The system records the producing repository, commit, run, package contents, and immutable digests.
- The package coordinate is a stable product identity that is independent of the source repository URL. The control repo/catalog owns the mapping from a package namespace to its authorized publisher(s) and storage location.
- The stages run in dependency order. Independent stages have no implied ordering and may be scheduled according to available capacity.
- Each stage reports container setup (reusing the repository's existing image for that Dockerfile and platform or building it when absent, then starting the container), inbox transfer into the running container, user steps, and output stashing as separate UI phases. Inbox files are read-only. Errors are attributed to the phase that failed; final package storage errors are reported as artifact stashing.
- A `container.dockerfile` selects the stage image build input, not a particular build mechanism. By default, the service detects Docker and runs the stage in the local Docker engine. Image building and stage execution are pluggable; advanced installations can route Linux work to Kubernetes and Windows container work to registered Windows agents.
- Container platform selection (OS and architecture) is independent of the controller's host OS. A stage may declare it explicitly; otherwise the system may infer it only when the Dockerfile and resolved base-image metadata identify one platform. Ambiguity should be an error, not a guess. The selected builder and execution backend must support the resolved platform.

The image-builder backend and image cache policy, execution backend (including Kubernetes/agent resources), package-registry mapping, artifact destination, credentials, and storage policies are configured outside this target pipeline. Image naming needs no configuration: a stage may set `container.name` to replace the Dockerfile-derived last segment of the image name, while the prefix and repository path are control-repo settings (see [requirements.md](requirements.md)).

## Phase 2 executable subset

The initial local runner consumes this provisional schema from `.cicd/pipeline.yaml`:

- Each stage requires `container.dockerfile`; `container.context` defaults to `.`. The local Docker CLI builds the image from that context. `container.name` (optional) is a lowercase name such as `toolchain` for the last segment of the image path; it defaults to the Dockerfile path without the word "Dockerfile". Stages on the same platform may share a name only if they use the same Dockerfile.
- Before building, the runner checks the local Docker image store for the image's reference (by default `<prefix>/<repository path>/<name>:<os>-<arch>-<hash>`) and skips the build when it already exists. The UI records container setup, inbox transfer, user steps, and output stashing independently, including phase-specific errors.
- The runner makes a fresh source copy for each stage and mounts it into the container (at `/workspace` for Linux or `C:\workspace` for Windows). It places each upstream outbox in the stage inbox, which is mounted read-only, then executes Linux `steps` using `sh -ec` or Windows `steps` using PowerShell. It substitutes `${{ inbox.<alias> }}` with the corresponding container path in step text.
- `outbox` patterns are relative to the stage's source copy. Only matched files are retained and transferred to dependent stages. Unmatched patterns and paths escaping the checkout fail the run.
- Each stage's outputs are stored at `<workspace>/artifacts/<run-id>/stages/<stage-name>`. Declared artifact mappings select files from those outputs; the resulting package contents are stored at `<workspace>/artifacts/<run-id>/artifacts/<artifact-name>`. The package/version fields are recorded in pipeline syntax but do not yet configure storage destinations or a package catalog.
- Git repositories can be added/refreshed and their cached branches inspected with `cicd repo add`, `cicd repo refresh`, and `cicd repo list`. Git maintains workspace-local mirrors, fetches remote refs, and supplies branch heads; hosting APIs are not used for repository discovery. `cicd run` accepts a repository URL and a branch, tag, `HEAD`, or commit SHA (resolved to a full SHA before queueing); `cicd runs` shows run and stage results. Before a build, the service refreshes refs and ensures the requested commit is available. These commands execute locally and require a reachable Docker daemon.
- Start `cicd -w <workspace> serve worker --worker-concurrency <n>` to execute persisted build-queue jobs. It defaults to two concurrent builds (or `build_concurrency` from workspace config). Worker claims use renewable leases; an interrupted job is eligible for retry after its lease expires, so jobs may execute at least once.
- `cicd -w <workspace> serve webhook` listens on loopback at `/github/webhook` by default. Configure `CICD_WEBHOOK_SECRET` in the process environment and expose the listener through suitable network routing before configuring GitHub. Pushes to the control repo fast-forward the local control checkout; other GitHub push events are signature-checked, validated, deduplicated, and added to the database queue. The worker must be running to execute those builds. Deleted-ref webhook policy remains open (the current adapter rejects deleted push events).
- `cicd -w <workspace> serve poll --poll-interval <duration>` is an alternative when webhooks are difficult to configure. It polls all registered branch heads every five minutes by default (for example, pass `1m` to check every minute), queues builds for changed heads after the initial baseline, and caps concurrent repository refreshes at four. It does not execute builds; the worker does.

This is not a finalized pipeline contract. In particular, package `dependencies` are validated as references but are not resolved by the runner. Runs currently execute inline rather than through an asynchronous queue. Kubernetes and hosted execution are not part of this local Docker runner.

The exact package coordinate rules, registry/catalog implementation, authorization model, package declaration schema, and version-function configuration remain open. Human version labels may be mutable according to registry policy, so the system resolves them to an immutable package digest before execution and records that digest in the build-input manifest. A digest selector already identifies immutable content. Cross-repository dependencies retain producer provenance as required by [requirements.md](requirements.md).

The CLI validator checks stage inbox references and dependency ordering (including cycle and missing-reference errors). The Phase 2 local runner supports the execution subset described above, but does not implement package resolution, expressions, or configurable artifact publication. The parser's acceptance of this example is not confirmation of the provisional YAML syntax as a permanent interface.
