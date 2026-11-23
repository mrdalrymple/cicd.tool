# Pipeline example

This is the working example for the proposed target-repository pipeline format. It demonstrates the intended behavior, but the exact file name, YAML schema, and expression syntax are not yet finalized. See [requirements.md](requirements.md) for authoritative requirements and open questions, and [docs/architecture.md](docs/architecture.md) for design boundaries.

The proposed file location is `.cicd/pipeline.yaml`.

```yaml
version: 1

stages:
  build:
    container:
      dockerfile: build/Dockerfile
      context: .
    steps:
      - ./build.sh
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
    - from: build/mytool*
      to: raw_binaries/
    - from: installer/build/bin/mytool-installer
      to: /
```

## Intended behavior

- `stages` is a mapping; declaration order has no execution meaning.
- The `installer` stage depends on `build` because its `inbox.binaries` refers to `build`. It receives all files declared in `build.outbox`; the consumer does not repeat the file list.
- `${{ inbox.binaries }}` represents the mounted input location for that alias. The runner resolves it safely for the command environment; pipelines should not hard-code workspace paths.
- `outbox` declares which files a stage preserves for downstream stages and artifacts. Paths are relative to the stage's source checkout.
- `artifacts.release` selects files from stage outputs and maps them to paths inside the package. `/` means the package root. The control repo, not this pipeline, chooses package format, storage backend, and destination.
- The stages run in dependency order. Independent stages have no implied ordering and may be scheduled according to available capacity.

The container build service, image cache, Kubernetes resources, artifact destination, credentials, and storage policies are configured outside this target pipeline.

This example covers same-repository stage inputs only. Cross-repository artifact declaration syntax remains open; when added, it should resolve to immutable artifacts and retain producer provenance as required by [requirements.md](requirements.md).
