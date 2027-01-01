-- Times are BIGINT columns whose names end in _at or _until: milliseconds since
-- 1970 in UTC, or 0 for none. Days are text, as YYYY-MM-DD.

CREATE TABLE repositories (
	id TEXT PRIMARY KEY, url TEXT NOT NULL UNIQUE, full_name TEXT NOT NULL,
	branches_json TEXT NOT NULL, updated_at BIGINT NOT NULL
);

-- The registered repositories, and when each was last checked for changes: 0
-- until the first time.
CREATE TABLE repository_checks (
	url TEXT PRIMARY KEY, checked_at BIGINT NOT NULL
);

CREATE TABLE polling_repositories (
	url TEXT PRIMARY KEY, observed_at BIGINT NOT NULL
);
CREATE TABLE polling_repository_heads (
	repository_url TEXT NOT NULL, branch_name TEXT NOT NULL, head_sha TEXT NOT NULL,
	PRIMARY KEY (repository_url, branch_name)
);

CREATE TABLE runs (
	id TEXT PRIMARY KEY, repository_id TEXT NOT NULL, commit_sha TEXT NOT NULL,
	tag TEXT NOT NULL DEFAULT '',
	status TEXT NOT NULL, trigger_source TEXT NOT NULL, started_at BIGINT NOT NULL,
	finished_at BIGINT NOT NULL, error TEXT NOT NULL,
	attempts INTEGER NOT NULL DEFAULT 1,
	build_version TEXT NOT NULL DEFAULT '',
	effective_identity TEXT NOT NULL DEFAULT '',
	base_identity TEXT NOT NULL DEFAULT '',
	-- What the effective identity is the fingerprint of, as JSON.
	inputs_json TEXT NOT NULL DEFAULT '',
	reused_run TEXT NOT NULL DEFAULT '',
	rebuild_reason TEXT NOT NULL DEFAULT '',
	failure_kind TEXT NOT NULL DEFAULT '',
	failure_json TEXT NOT NULL DEFAULT '',
	passed_on_retry TEXT NOT NULL DEFAULT '',
	-- Set once a run is in the reliability summary: the JSON key of its
	-- failure's row, or {} when it did not fail.
	summary_key TEXT NOT NULL DEFAULT '',
	-- The promotion a run carried out, and the build it released.
	promotion TEXT NOT NULL DEFAULT '',
	promoted_run TEXT NOT NULL DEFAULT ''
);
CREATE INDEX runs_repository_started ON runs(repository_id, started_at);
CREATE INDEX runs_started ON runs(started_at);
CREATE INDEX runs_outcome_identity ON runs(effective_identity) WHERE reused_run='';
CREATE INDEX runs_outcome_base_identity ON runs(base_identity) WHERE reused_run='';

CREATE TABLE stage_runs (
	run_id TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL,
	started_at BIGINT NOT NULL, finished_at BIGINT NOT NULL, error TEXT NOT NULL,
	output_hash TEXT NOT NULL, phases_json TEXT NOT NULL DEFAULT '[]',
	position INTEGER NOT NULL DEFAULT 0, logs_json TEXT NOT NULL DEFAULT '{}',
	kept_from TEXT NOT NULL DEFAULT '',
	PRIMARY KEY (run_id, name)
);

-- The output of phases that are running, or were when their server stopped.
-- Saving the stage moves it to stage_runs.
CREATE TABLE live_logs (
	run_id TEXT NOT NULL, stage TEXT NOT NULL, phase TEXT NOT NULL, seq INTEGER NOT NULL,
	output TEXT NOT NULL,
	PRIMARY KEY (run_id, stage, phase, seq)
);

-- Stages whose steps run on without the server, so that the next one can pick
-- them up. The handle is the stage runner's own description.
CREATE TABLE detached_stages (
	run_id TEXT NOT NULL, stage TEXT NOT NULL, event_id TEXT NOT NULL, platform TEXT NOT NULL,
	handle TEXT NOT NULL, started_at BIGINT NOT NULL,
	PRIMARY KEY (run_id, stage)
);

CREATE TABLE build_queue (
	id INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE,
	repository_url TEXT NOT NULL,
	-- The repository's normalized URL, which decides that two jobs are for the
	-- same repository: a webhook names it by its clone URL, polling and the UI
	-- by its registered URL.
	repository_key TEXT NOT NULL DEFAULT '',
	ref TEXT NOT NULL, commit_sha TEXT NOT NULL,
	event_type TEXT NOT NULL, trigger_source TEXT NOT NULL, retry INTEGER NOT NULL,
	rebuild_reason TEXT NOT NULL DEFAULT '',
	promotion TEXT NOT NULL DEFAULT '', promoted_run TEXT NOT NULL DEFAULT '',
	-- An inline job is a build the run command performs itself. It holds the
	-- commit's slot like a worker's job, but no worker may ever take it.
	inline INTEGER NOT NULL DEFAULT 0,
	status TEXT NOT NULL, created_at BIGINT NOT NULL, started_at BIGINT NOT NULL DEFAULT 0,
	finished_at BIGINT NOT NULL DEFAULT 0, attempts INTEGER NOT NULL DEFAULT 0,
	worker_id TEXT NOT NULL DEFAULT '', lease_token TEXT NOT NULL DEFAULT '',
	lease_until BIGINT NOT NULL DEFAULT 0,
	cancel_requested INTEGER NOT NULL DEFAULT 0,
	last_error TEXT NOT NULL DEFAULT '',
	-- What a blocked job waits for; last_error has the full error.
	blocked_kind TEXT NOT NULL DEFAULT '', blocked_subject TEXT NOT NULL DEFAULT ''
);
-- Only one build of a commit is active at a time, however it was started.
CREATE UNIQUE INDEX build_queue_active_commit ON build_queue(repository_key,commit_sha)
	WHERE status IN ('queued','running','blocked');
CREATE INDEX build_queue_status_id ON build_queue(status,id);
CREATE INDEX build_queue_running_lease ON build_queue(status,lease_until);

CREATE TABLE webhook_deliveries (
	id TEXT PRIMARY KEY, received_at BIGINT NOT NULL
);

CREATE TABLE worker_health (
	worker_id TEXT PRIMARY KEY, status TEXT NOT NULL, detail TEXT NOT NULL,
	last_seen_at BIGINT NOT NULL
);
CREATE INDEX worker_health_last_seen ON worker_health(last_seen_at);

CREATE TABLE component_health (
	name TEXT NOT NULL, reporter TEXT NOT NULL, label TEXT NOT NULL, state TEXT NOT NULL,
	summary TEXT NOT NULL, detail TEXT NOT NULL, url TEXT NOT NULL,
	version TEXT NOT NULL, version_url TEXT NOT NULL,
	checked_at BIGINT NOT NULL, last_online_at BIGINT NOT NULL, stale_after_ms INTEGER NOT NULL,
	PRIMARY KEY (name, reporter)
);

-- The control repo's updates.
CREATE TABLE events (
	id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, message TEXT NOT NULL,
	current_sha TEXT NOT NULL, updated_sha TEXT NOT NULL, occurred_at BIGINT NOT NULL
);

-- What the system did, for the Activity page. The events table holds only the
-- control repo's updates, for longer.
CREATE TABLE activity (
	id INTEGER PRIMARY KEY AUTOINCREMENT, occurred_at BIGINT NOT NULL,
	component TEXT NOT NULL, instance TEXT NOT NULL, problem INTEGER NOT NULL,
	repository_url TEXT NOT NULL, repository_key TEXT NOT NULL,
	commit_sha TEXT NOT NULL, previous_sha TEXT NOT NULL DEFAULT '',
	job_id INTEGER NOT NULL, run_id TEXT NOT NULL, message TEXT NOT NULL
);
CREATE INDEX activity_occurred_at ON activity(occurred_at);
CREATE TABLE activity_running (
	process TEXT PRIMARY KEY, seen_at BIGINT NOT NULL, running_json TEXT NOT NULL
);

-- The packages a run consumed, declares or published, by role. The profile is
-- the signing profile; 'none' is unsigned.
CREATE TABLE run_packages (
	run_id TEXT NOT NULL, role TEXT NOT NULL, alias TEXT NOT NULL, package TEXT NOT NULL,
	selector TEXT NOT NULL, digest TEXT NOT NULL, commit_sha TEXT NOT NULL,
	repository TEXT NOT NULL, producer_run_id TEXT NOT NULL,
	profile TEXT NOT NULL DEFAULT 'none',
	PRIMARY KEY (run_id, role, alias, package)
);
CREATE INDEX run_packages_digest ON run_packages(package,digest,commit_sha);

-- These index the package store, which is the source of truth.
CREATE TABLE packages (name TEXT PRIMARY KEY, owner TEXT NOT NULL);
CREATE TABLE package_entries (
	package TEXT NOT NULL, entry TEXT NOT NULL, digest TEXT NOT NULL, commit_sha TEXT NOT NULL,
	repository TEXT NOT NULL, run_id TEXT NOT NULL, published_at BIGINT NOT NULL,
	profile TEXT NOT NULL DEFAULT 'none',
	PRIMARY KEY (package, entry)
);
CREATE TABLE package_set_labels (
	package TEXT NOT NULL, label_set TEXT NOT NULL, label TEXT NOT NULL, entry TEXT NOT NULL,
	PRIMARY KEY (package, label_set, label)
);

-- Credential audit. Events never hold a value. The trail is operational, not
-- tamper-proof.
CREATE TABLE credential_events (
	id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, occurred_at BIGINT NOT NULL,
	credential TEXT NOT NULL, consumer TEXT NOT NULL, outcome TEXT NOT NULL, detail TEXT NOT NULL
);
CREATE INDEX credential_events_kind_time ON credential_events(kind, occurred_at);
CREATE TABLE credential_usage (
	day TEXT NOT NULL, credential TEXT NOT NULL, resolves INTEGER NOT NULL,
	last_consumer TEXT NOT NULL, last_used_at BIGINT NOT NULL,
	PRIMARY KEY (day, credential)
);

-- The stage images builds have used, so cleanup can tell which are not used any
-- more.
CREATE TABLE stage_images (
	reference TEXT PRIMARY KEY, platform TEXT NOT NULL, last_used_at BIGINT NOT NULL
);

-- The reliability summary: daily counts that outlive build history. A row with
-- an empty kind counts what ran; any other counts failures.
CREATE TABLE reliability_daily (
	day TEXT NOT NULL, repository_key TEXT NOT NULL, stage TEXT NOT NULL,
	kind TEXT NOT NULL, phase TEXT NOT NULL, step_key TEXT NOT NULL,
	step_command TEXT NOT NULL DEFAULT '',
	runs INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0,
	passed_on_retry INTEGER NOT NULL DEFAULT 0,
	last_run_id TEXT NOT NULL DEFAULT '', last_at BIGINT NOT NULL DEFAULT 0,
	PRIMARY KEY (day, repository_key, stage, kind, phase, step_key)
) WITHOUT ROWID;
CREATE INDEX reliability_repository_day ON reliability_daily(repository_key, day);

-- The tags that release a repository, and the pattern they were looked for
-- with. See the release package.
CREATE TABLE release_patterns (
	repository_key TEXT NOT NULL, promotion TEXT NOT NULL, pattern TEXT NOT NULL,
	PRIMARY KEY (repository_key, promotion)
) WITHOUT ROWID;
CREATE TABLE release_tags (
	repository_key TEXT NOT NULL, promotion TEXT NOT NULL, tag TEXT NOT NULL,
	repository_url TEXT NOT NULL, commit_sha TEXT NOT NULL, object_sha TEXT NOT NULL,
	status TEXT NOT NULL, detail TEXT NOT NULL, event_id TEXT NOT NULL, run_id TEXT NOT NULL,
	updated_at BIGINT NOT NULL,
	PRIMARY KEY (repository_key, promotion, tag)
) WITHOUT ROWID;
