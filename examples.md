# Pipeline example

This is the working example for the proposed target-repository pipeline format. It demonstrates the intended behavior, but the exact file name, YAML schema, and expression syntax are not yet finalized. See [requirements.md](requirements.md) for authoritative requirements and open questions, and [docs/architecture.md](docs/architecture.md) for design boundaries.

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

packages:
  acme/mytool:
    version: "1.0.0"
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
- `outbox` declares which files a stage preserves for downstream stages and packages. Paths are relative to the stage's source checkout.
- `packages.acme/mytool` declares a package named `acme/mytool`, selects files from stage outputs, and maps them to paths inside the package. `/` means the package root. Declaring it publishes it to the package store once all stages succeed; there is no separate `publish` block.
- `dependencies` names a package and a selector, not a Git URL. `version` is a label (`2.4.1`), `commit:<sha or unique prefix>`, or `sha256:<digest>`.
- A declared package dependency can be bound to a stage inbox alias. The runner materializes the resolved package and exposes its location through `${{ inbox.shared-library }}`; the consumer does not need to know the package registry URL or local workspace path.
- The worker resolves dependencies before any stage runs and records the requested selector, resolved digest and producing commit; the consuming stage's inbox log shows them. A dependency that cannot be resolved blocks the job.
- If `build.version` is injected into the build command or binary, its resolved value is a build input and contributes to effective build identity. More generally, identity includes all resolved non-secret parameters and input package digests; changing any of them creates a distinct build identity. A version used only as package metadata need not change the compiled build identity, though it remains recorded as package metadata.
- The control-repo workflow orchestrator supplies `build.version` using a configurable versioning function/policy evaluated before execution. The target pipeline consumes that value; branch/tag-to-version rules belong to the control repo.
- Version generation should be deterministic for the same immutable trigger context and policy revision. If a version function uses mutable data such as the current time, that resolved value must be captured as an explicit input.
- A version label moves to the newest publish, and only a build of the default branch's head moves it. Every successful build still publishes, reachable by `commit:` or `sha256:`. The store records the producing repository, commit, run, files, and digest.
- The package name is independent of the source repository URL. The first repository to publish a name owns it until `package transfer` changes the owner.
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
- Each stage's outputs are stored at `<workspace>/artifacts/<run-id>/stages/<stage-name>`. Packages are published to `<workspace>/packages` unless `package_store` or `CICD_PACKAGE_STORE` points elsewhere.
- Git repositories can be added/refreshed and their cached branches inspected with `cicd repo add`, `cicd repo refresh`, and `cicd repo list`. Git maintains workspace-local mirrors, fetches remote refs, and supplies branch heads; hosting APIs are not used for repository discovery. `cicd run` accepts a repository URL and a branch, tag, `HEAD`, or commit SHA (resolved to a full SHA before queueing); `cicd runs` shows run and stage results. Before a build, the service refreshes refs and ensures the requested commit is available. These commands execute locally and require a reachable Docker daemon.
- Start `cicd -w <workspace> serve worker --worker-concurrency <n>` to execute persisted build-queue jobs. It defaults to two concurrent builds (or `build_concurrency` from workspace config). Worker claims use renewable leases; an interrupted job is eligible for retry after its lease expires, so jobs may execute at least once.
- `cicd -w <workspace> serve webhook` listens on loopback at `/github/webhook` by default. Name the webhook secret under `internal_credentials.webhook_secret` in the control repo (see Credentials below) and expose the listener through suitable network routing before configuring GitHub. Pushes to the control repo fast-forward the local control checkout; other GitHub push events are signature-checked, validated, deduplicated, and added to the database queue. The worker must be running to execute those builds. Deleted-ref webhook policy remains open (the current adapter rejects deleted push events).
- `cicd -w <workspace> serve poll --poll-interval <duration>` is an alternative when webhooks are difficult to configure. It polls all registered branch heads every five minutes by default (for example, pass `1m` to check every minute), queues builds for changed heads after the initial baseline, and caps concurrent repository refreshes at four. It does not execute builds; the worker does.

### Credentials (provisional)

A stage requests credentials as `<store>/<id>`. The control repo, not the target pipeline, defines the stores, says which stores each repository may read, and holds no values. The names and keys below are implemented but provisional until confirmed.

```yaml
# Target repo: .cicd/pipeline.yaml
stages:
  publish:
    container: { dockerfile: Dockerfile }
    credentials: [team/artifactory-publish]   # injected into this stage only
    steps:
      - ./publish.sh                           # reads $ARTIFACTORY_PUBLISH_USERNAME and $ARTIFACTORY_PUBLISH_PASSWORD (a token credential is just $<ID>)
```

```yaml
# Control repo, repositories.yaml (references only; values are set with
# `secret set team/artifactory-publish/username` and `.../password`)
credential_stores:
  internal:                      # the controller's own needs; pipelines can never read it
    type: builtin
    use: internal
    credentials:
      webhook-secret: {type: token}
      git-read: {type: basic}
      registry-push: {type: basic}
  team:                          # what pipelines may ask for
    type: builtin
    use: pipelines
    credentials:
      artifactory-publish:
        type: basic
        env: {username: ARTIFACTORY_USER}   # optional; the default is <ID>_<FIELD> (just <ID> for a token)
  vars:
    type: env                    # read from the controller's environment
    use: pipelines
    prefix: CI_                  # required here; deploy-token reads CICD_CRED_CI_DEPLOY_TOKEN
    credentials:
      deploy-token: {type: token}

internal_credentials:
  webhook_secret: {store: internal, credential: webhook-secret}
  git_read: {store: internal, credential: git-read}

images:
  prefix: registry.example.com/acme/ci
  push: {store: internal, credential: registry-push}

repositories:
  - url: https://github.com/acme/repo-a
    credential_stores: [team, vars]      # this repository's pipelines may read these stores
  - url: https://github.com/acme/repo-b
    credential_stores: [team]
  - url: https://github.com/acme/repo-c  # names none: its pipelines can use no credentials
```

A stage that lists a credential from a store its repository does not name (or an internal store) fails during container setup, before an image is built or any step runs. On the Kubernetes backend a Linux stage pod receives them too; a Windows pod fails the stage. Credential values are masked in stage output on a best-effort basis and never enter the build identity.

This is not a finalized pipeline contract. Expressions such as `${{ build.version }}` are not yet evaluated, and package labels containing them are rejected. Kubernetes and hosted execution are not part of this local Docker runner.

Remote package stores, publisher authorization, and version-function configuration remain open. Cross-repository dependencies retain producer provenance as required by [requirements.md](requirements.md).

The CLI validator checks stage inbox references, dependency ordering, and the `packages` and `dependencies` blocks. The parser's acceptance of this example is not confirmation of the provisional YAML syntax as a permanent interface.
