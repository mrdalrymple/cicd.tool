# Guidance for coding agents

Read [requirements.md](requirements.md) before making changes. It is the authoritative record of product requirements, decisions, and open questions. Use [docs/architecture.md](docs/architecture.md) for the intended boundaries and delivery plan, and [examples.md](examples.md) for the illustrative pipeline format and semantics.

## Working agreements

- Keep the product simple and configuration-as-code-first. The control repo is authoritative for what is built and how; the database is a rebuildable cache, not a second source of truth.
- Follow "Settings ownership" in the requirements for every new setting. The deployment (flags, environment, workspace `config.yaml`) owns the server's resources and how long data is kept; the control repo may only narrow such a setting, the deployment can lock it with `ignore_control_repo`, and any setting that keeps data has a bounded default. Resolve overlapping settings with `config.Narrow`, not ad hoc.
- Local mode (`Config.Local`) writes to nothing shared, whatever the control repo says. Any new feature that writes to a shared system must be off in local mode, enforced in `config.Load` or `controlrepo.Options` rather than at each use, and tested. Open the control repo in the CLI only with `openControlRepo`.
- Refactor when a better pattern emerges. This product is still being shaped: when new information makes a different structure or name simpler or more intuitive, propose the change (and the renames it implies) rather than bending new work around the old shape.
- Use Go unless a documented constraint in the requirements demonstrates that another language is a better fit. Prefer a modular monolith and explicit interfaces at external-system boundaries over premature services or frameworks.
- Keep target-repository configuration high-level. Infrastructure, credentials, artifact destinations, and organization-specific business logic belong in control-repo configuration or external services, not target repos.
- Keep `README.md` the simplest user entry point: state what the tool is for, its essential prerequisites, and the shortest working path to a first useful action. Keep it high-level and user-friendly; put advanced setup, exhaustive CLI reference, and implementation details in focused documentation. When changing setup or user-facing workflows, update the README's quickstart and overview without turning it into a feature manual.
- Any GUI change to persistent configuration must produce a corresponding, reviewable change in the control repo. Do not silently save product configuration only in the database.
- Keep repository discovery, local clones/mirrors, fetches, and ref refresh behind a provider-neutral Git adapter; do not make hosting APIs the source of branch/head metadata. Keep hosting-specific code to adapters such as webhook authentication and translation into provider-neutral triggers.
- Keep stages isolated and run them according to their declared dependencies; stage declaration order has no meaning. Respect explicit input/output file boundaries; do not make a shared workspace an implicit data channel.
- Never put credentials or secret values in Git, logs, build metadata, or ordinary configuration. Resolve secret references at runtime through configured environment or secret-store integrations.
- Keep webhook handling provider-neutral; derive callback URLs from infrastructure configuration and support secure webhook-secret references when a provider requires a secret. Do not request target-repo Git write access except for configured controller actions such as creating tags.
- Keep Windows and Linux host support distinct from the OS of a build job. Schedule builds only onto a compatible local Docker host, Kubernetes node, or registered worker agent; do not claim a target OS is supported until the execution path is verified.
- Keep top-level web pages visually consistent so switching tabs never jumps. Page width, margins, and scrollbar space come from the shared layout in `writeNavigation` (`internal/web/pages.go`); new pages must use the `<!--nav-->` marker and `servePage`, and must not set their own `body` width or margins. Add the tab to `writeNavigation` and a case to the layout test.
- Keep installation out of the application. Scripts in `scripts/` install and configure Docker engines; `setup docker` only checks, creates Docker contexts and saves settings, and prints the script command when something is missing. `status` (and each category under it, such as `status agent`) stays read-only: it must never start, install, configure or create anything. Do not add an install step to the Go code, and mark any script you have not actually run as unverified.
- Keep local machine/runtime settings separate from versioned control-repo pipeline configuration. Save non-secret setup selections locally; never persist raw credentials in ordinary config.
- Surface configuration and runtime errors. Avoid silent fallbacks, broad error swallowing, and success-shaped error handling.
- The database lives only at `<workspace>/data.db`; there is no default or fallback location (nothing under `%LOCALAPPDATA%`, the home directory, or elsewhere), except for `build`, whose per-user folder is the user's own data: leave it alone, and pass `-w` with a scratch folder when you try `build`. The dev workspaces are `tool/.dev/local` (local mode) and `tool/.dev/kubernetes` (see `docs/operations.md`). When inspecting or modifying the database, use that path, or the workspace given by `-w`/`--workspace` or `CICD_WORKSPACE`, and do not search the filesystem for other copies.
- Keep SQL in `internal/localdata` and portable, because PostgreSQL support follows the first release: use standard SQL or what SQLite and PostgreSQL share, such as `ON CONFLICT ... DO UPDATE` (with the table's name before its own columns) and `RETURNING`. Store times with `storedTime` in `BIGINT` columns, and let a unique index, not a check before an `INSERT`, decide what may exist only once. Until the first release no database needs an upgrade: edit `migrations/0001_baseline.sql`, or add a file after it to keep existing development databases usable, and fold it in later. See "Database" in `docs/architecture.md`.
- The product will be renamed. In Go code and tests, take the name, display name, environment variables, and names derived from them from `internal/product`; in web assets use the `__PRODUCT__` and `__COMMAND__` placeholders. Do not type the name as a literal.
- Make focused changes that follow the existing package structure and conventions. Avoid adding dependencies or abstractions without a concrete need.

## Requirements maintenance

When the user provides new product information or changes a decision:

1. Update the relevant requirement or decision in `requirements.md` in the same change.
2. Record consequential architectural changes in `docs/architecture.md`.
3. If pipeline syntax or semantics change, update `examples.md` and keep it consistent with `requirements.md` and `docs/architecture.md` in the same change.
4. Keep this file and the concise user-facing `README.md` aligned where necessary.
5. Distinguish confirmed requirements from recommendations and unresolved questions; do not turn assumptions into requirements. Mark provisional example syntax clearly until confirmed.

## Implementation and verification

- Organize code so core behavior can be tested with unit tests and fakes, without Kubernetes, GitHub, a database server, or external credentials.
- For ordinary feature changes, run the smallest relevant unit-test set. Add or run integration tests when a change crosses an external-system boundary; during development, prefer the targeted tests for that boundary.
- Run broader tests only when the change affects shared behavior or targeted results indicate a need. Report what was run and any known gaps.
- Add focused tests for new behavior and edge cases, not tests that merely restate constants or trivial accessors.
- Keep documentation updated for changes that affect configuration, operation, or user-visible behavior.
- Commit completed work using Conventional Commit messages: a subject of about 50 characters and body lines wrapped at 72. Exceed these targets only when shortening would significantly harm clarity. Do not push unless asked.
