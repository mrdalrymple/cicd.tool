# Pipeline example

This is the working example for the proposed target-repository pipeline format. It demonstrates the intended behavior, but the exact file name, YAML schema, and expression syntax are not yet finalized. See [requirements.md](requirements.md) for authoritative requirements and open questions, and [docs/architecture.md](docs/architecture.md) for design boundaries.

The proposed file location is `.cicd/pipeline.yaml`.

The target repo states only its intended version, in a `VERSION` file at the repository root; the control repo decides how it becomes the full version (see "Versioning, signing, promotion and storage policies" in [requirements.md](requirements.md)). This part is built; the key names are provisional.

```text
# Target repo: VERSION
1.4.12
```

The pipeline may keep the file elsewhere, for example after reorganizing the code:

```yaml
versioning:
  file: build/VERSION
```

With the built-in versioning type, the orchestrator appends the height: the commits along the first-parent line since the version last changed, `.0` on the commit that changes it. Seven commits later the build's version is `1.4.12.7`, and its full form, `${{ build.version_full }}`, is unique, such as `1.4.12.7+3f2a1bc04d9e`. The result depends only on the commit, so the same commit has the same version on every branch.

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
    # no version: the package takes the build's version, 1.4.12.7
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
- The orchestrator resolves `build.version` before any stage runs, from the version file and the commit only, using the versioning type the control repo selects. The resolved version is part of the build identity, along with all resolved non-secret parameters and input package digests; changing any of them creates a distinct build identity. Because the version follows from the commit, it never makes one commit two builds.
- A package's version is the build's version, so `packages:` does not set one; a package that does fails validation in a versioned repository. A repository with no version file has no `build.version`; its packages may still set `version`, and a step that uses `${{ build.version }}` fails validation.
- A version label moves to the newest publish, and only a build of the default branch's head moves it. Every successful build still publishes, reachable by `commit:` or `sha256:`. The store records the producing repository, commit, run, files, and digest.
- The package name is independent of the source repository URL. The first repository to publish a name owns it until `package transfer` changes the owner.
- The stages run in dependency order. Independent stages have no implied ordering and may be scheduled according to available capacity.
- Each stage reports container setup (reusing the repository's existing image for that Dockerfile and platform or building it when absent, then starting the container), inbox transfer into the running container, user steps, and output stashing as separate UI phases. Inbox files are read-only. Errors are attributed to the phase that failed; final package storage errors are reported as artifact stashing.
- A `container.dockerfile` selects the stage image build input, not a particular build mechanism. By default, the service detects Docker and runs the stage in the local Docker engine. Image building and stage execution are pluggable; advanced installations can route Linux work to Kubernetes and Windows container work to registered Windows agents.
- Container platform selection (OS and architecture) is independent of the controller's host OS. A stage may declare it explicitly; otherwise the system may infer it only when the Dockerfile and resolved base-image metadata identify one platform. Ambiguity should be an error, not a guess. The selected builder and execution backend must support the resolved platform.

The image-builder backend and image cache policy, execution backend (including Kubernetes/agent resources), package-registry mapping, artifact destination, credentials, and storage policies are configured outside this target pipeline. Image naming needs no configuration: a stage may set `container.name` to replace the Dockerfile-derived last segment of the image name, while the prefix and repository path are control-repo settings (see [requirements.md](requirements.md)).

## Signing, promotion and storage policies

Signing stages and promotion are built. Storage policies are designed but not built, so leave `storage_policies` and a repository's `storage` out of a real control repo for now: it rejects keys it does not know.

Signing is a stage of its own. It names a certificate ID that the control repo defines, but no signer, real certificate or profile. The unsigned files stay available as the `from` stage's outputs, so the same pipeline can publish both:

```yaml
stages:
  build:
    container: { dockerfile: build/Dockerfile }
    steps:
      - ./build.sh --version "${{ build.version }}"
    outbox: [mytool.exe, mytool.pdb]

  sign-binaries:
    sign:
      certificate: release    # an ID; the control repo says what it means
      from: build
      files: ["*.exe"]        # passes on mytool.pdb unchanged

  installer:
    container: { dockerfile: build/Dockerfile }
    inbox:
      binaries: sign-binaries # the signed executable and the pdb
    steps:
      - ./build-installer.sh --binaries "${{ inbox.binaries }}"
    outbox: [mytool-setup.msi]

  sign-installer:
    sign:
      certificate: release
      from: installer
      files: ["*.msi"]

packages:
  acme/mytool:                # its version is the build's version
    files:
      - from: sign-installer/mytool-setup.msi
      - from: build/mytool.pdb      # unsigned, from the stage that made it
        to: symbols/
```

The control repo defines the signers, the certificates (shared, or for one repository), which promotions exist, and the storage policies:

```yaml
# Control repo (sketch; every key provisional)
signing:
  signers:                               # how to sign
    windows:
      container: { dockerfile: signers/windows/Dockerfile }
      platform: windows/amd64
      directory: C:\files                # where the files go; optional
      command: C:\signer\sign.ps1        # reads SIGN_FILES, SIGN_CERTIFICATE, ...
      credentials:                       # for each profile, unless a certificate names its own
        preprod: [signing/preprod-token]
        production: [signing/production-token]
    linux:
      container: { image: "registry.example.com/signers/gpg@sha256:<digest>" } # pinned
      platform: linux/amd64
      command: /signer/sign.sh
      adds: ["*.asc"]                    # files it may add; none by default
  profiles: [preprod, production]        # any other name below is an error
  default_profile: preprod
  certificates:                          # shared; a repository must list the ones it uses
    acme-tools:
      signer: windows
      profiles:                          # the real certificate for each profile
        preprod: { name: Acme Preprod }
        production: { name: Acme Tools }
  promotions:
    production:
      profile: production
      eligible: { reachable_from: [main, "release/*"] }
      tag: "v{version}"                  # pushing v1.4.12.7 releases that commit; optional

storage_policies:
  scratch: { store: artifactory-dev, retention: 14d }
  durable: { store: artifactory-main, retention: never }

repositories:
  - url: https://github.com/acme/mytool
    signing:
      certificates:                      # this repository's own
        release:
          signer: windows
          profiles:
            preprod: { name: Acme Preprod }
            production: { name: Acme MyTool }
    storage:
      default: scratch
      branches:
        main: durable
        "release/*": durable
  - url: https://github.com/acme/scripts
    signing:
      use: [acme-tools]                  # shared; its pipeline says certificate: acme-tools
      promotions:
        production: { tag: "scripts-{version}" }   # instead of v{version}; "" for no tag
```

- A signing stage passes on everything it receives from `from` and signs the files matching `files`. The tool runs the container of the certificate's signer, not a build step, so the signing credentials never reach repository code. The control repo may override the patterns.
- Every ordinary build signs with the default profile. The signer image digest, the real certificate's name and, when the control repo has the public certificate, its fingerprint are part of the build identity.
- Promoting a build (by pushing the tag `v1.4.12.7`) reuses `build`'s stored outputs without compiling, signs them with the production profile, runs `installer` again on the production-signed executable, and signs the installer. It publishes `acme/mytool` with the same version under the production profile and locks that version's label. Dependencies are swapped for their production packages; if one was never promoted, the promotion stops and names it.
- Each published version records its profile, or `none` when its pipeline has no signing stage. A consumer's `version: "1.4.12.7"` or `commit:` selector resolves among the packages of builds of its own kind, so ordinary builds get preprod or unsigned packages and promotions get production ones; `sha256:` is exact.
- Builds of feature branches are stored under `scratch`. When a commit reaches `main` or a release branch, its packages move to `durable` without a rebuild, or are built again if `scratch` has already removed them.
- Whether the control repo may define further job types like `sign`, which a target pipeline would use the same way, is open (requirements question 20). A pipeline using a type its control repo does not define would fail validation with a hint that the control repo must define it.

## Phase 2 executable subset

The initial local runner consumes this provisional schema from `.cicd/pipeline.yaml`:

- Each stage requires `container.dockerfile`; `container.context` defaults to `.`. The local Docker CLI builds the image from that context. `container.name` (optional) is a lowercase name such as `toolchain` for the last segment of the image path; it defaults to the Dockerfile path without the word "Dockerfile". Stages on the same platform may share a name only if they use the same Dockerfile.
- Before building, the runner checks the local Docker image store for the image's reference (by default `<prefix>/<repository path>/<name>:<os>-<arch>-<hash>`) and skips the build when it already exists. The UI records container setup, inbox transfer, user steps, and output stashing independently, including phase-specific errors.
- The runner makes a fresh source copy for each stage and mounts it into the container (at `/workspace` for Linux or `C:\workspace` for Windows). It places each upstream outbox in the stage inbox, which is mounted read-only, then executes Linux `steps` using `sh -ec` or Windows `steps` using PowerShell. It substitutes `${{ inbox.<alias> }}` with the corresponding container path in step text.
- `outbox` patterns are relative to the stage's source copy. Only matched files are retained and transferred to dependent stages. Unmatched patterns and paths escaping the checkout fail the run.
- Each stage's outputs are stored at `<workspace>/artifacts/<run-id>/stages/<stage-name>`. Packages are published to `<workspace>/packages` unless `package_store` or `CICD_PACKAGE_STORE` points elsewhere.
- Repositories are added in the control repo's `repositories.yaml`; `cicd serve` and `cicd run` read it, and the web UI lists them with their branches. Git maintains workspace-local mirrors, fetches remote refs, and supplies branch heads; hosting APIs are not used for repository discovery. `cicd run` accepts a repository URL and a branch, tag, `HEAD`, or commit SHA (resolved to a full SHA before queueing); `cicd runs` shows run and stage results. Before a build, the service refreshes refs and ensures the requested commit is available. These commands execute locally and require a reachable Docker daemon.
- Start `cicd -w <workspace> serve worker --worker-concurrency <n>` to execute persisted build-queue jobs. It defaults to two concurrent builds (or `build_concurrency` from workspace config). Worker claims use renewable leases; a job interrupted by a clean stop returns to the queue at once, and one interrupted by a crash after its lease expires. The retry keeps the stages that had finished and runs the interrupted one again from its first step, so steps must be safe to repeat. A stage in a Linux Kubernetes pod goes on while the server is away and is picked up in the same run; it runs again only if its pod is lost.
- `cicd -w <workspace> serve webhook` listens on loopback at `/github/webhook` by default. Name the webhook secret under `internal_credentials.webhook_secret` in the control repo (see Credentials below) and expose the listener through suitable network routing before configuring GitHub. Pushes to the control repo fast-forward the local control checkout; other GitHub push events are signature-checked, validated, deduplicated, and added to the database queue. The worker must be running to execute those builds. Deleted-ref webhook policy remains open (the current adapter rejects deleted push events).
- `cicd -w <workspace> serve poll --poll-interval <duration>` is an alternative when webhooks are difficult to configure. It checks every registered repository every five minutes by default (for example, pass `1m` to check every minute), queues builds for changed heads after the initial baseline, and spreads the checks over the interval, at most four at once. New repositories are cloned one at a time (`clone_concurrency` in `config.yaml`). `serve webhook` does the same every hour, to catch lost webhooks. It does not execute builds; the worker does.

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

This is not a finalized pipeline contract. Steps may use `${{ inbox.<alias> }}`, `${{ build.version }}` and `${{ build.version_full }}`; package labels containing expressions are rejected. Stages run in the local Docker engine by default, or in a Kubernetes cluster; the format is the same for both.

Remote package stores and publisher authorization remain open; storage policies are designed but not built. Cross-repository dependencies retain producer provenance as required by [requirements.md](requirements.md).

The CLI validator checks stage inbox references, dependency ordering, and the `packages` and `dependencies` blocks. The parser's acceptance of this example is not confirmation of the provisional YAML syntax as a permanent interface.
