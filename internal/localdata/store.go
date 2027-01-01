package localdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"app/internal/build"
)

type Store struct {
	db *sql.DB
}

// DatabaseFile is the database's file name inside a workspace.
const DatabaseFile = "data.db"

func OpenStore(ctx context.Context, databasePath string) (*Store, error) {
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return nil, fmt.Errorf("open SQLite database %q: %w", databasePath, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)
	if _, err := db.ExecContext(ctx, `PRAGMA busy_timeout=5000`); err != nil {
		db.Close()
		return nil, fmt.Errorf("configure SQLite busy timeout: %w", err)
	}
	if err := db.PingContext(ctx); err != nil {
		db.Close()
		return nil, fmt.Errorf("connect to SQLite database %q: %w", databasePath, err)
	}
	for _, statement := range []string{
		`CREATE TABLE IF NOT EXISTS repositories (
			id TEXT PRIMARY KEY, url TEXT NOT NULL UNIQUE, full_name TEXT NOT NULL,
			branches_json TEXT NOT NULL, updated_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS runs (
			id TEXT PRIMARY KEY, repository_id TEXT NOT NULL, commit_sha TEXT NOT NULL,
			status TEXT NOT NULL, trigger_source TEXT NOT NULL, started_at TEXT NOT NULL,
			finished_at TEXT NOT NULL, error TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS stage_runs (
			run_id TEXT NOT NULL, name TEXT NOT NULL, status TEXT NOT NULL,
			started_at TEXT NOT NULL, finished_at TEXT NOT NULL, error TEXT NOT NULL,
			output_hash TEXT NOT NULL, phases_json TEXT NOT NULL DEFAULT '[]',
			position INTEGER NOT NULL DEFAULT 0, logs_json TEXT NOT NULL DEFAULT '{}',
			PRIMARY KEY (run_id, name)
		)`,
		// The output of phases that are running, or were when their server
		// stopped. Saving the stage moves it to stage_runs.
		`CREATE TABLE IF NOT EXISTS live_logs (
			run_id TEXT NOT NULL, stage TEXT NOT NULL, phase TEXT NOT NULL, seq INTEGER NOT NULL,
			output TEXT NOT NULL,
			PRIMARY KEY (run_id, stage, phase, seq)
		)`,
		`CREATE TABLE IF NOT EXISTS webhook_deliveries (
			id TEXT PRIMARY KEY, received_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS polling_repositories (
			url TEXT PRIMARY KEY, observed_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS polling_repository_heads (
			repository_url TEXT NOT NULL, branch_name TEXT NOT NULL, head_sha TEXT NOT NULL,
			PRIMARY KEY (repository_url, branch_name)
		)`,
		// The registered repositories, and when each was last checked for
		// changes: '' until the first time.
		`CREATE TABLE IF NOT EXISTS repository_checks (
			url TEXT PRIMARY KEY, checked_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, message TEXT NOT NULL,
			current_sha TEXT NOT NULL, updated_sha TEXT NOT NULL, occurred_at TEXT NOT NULL
		)`,
		// What the system did, for the Activity page. The events table above
		// holds only the control repo's updates, for longer.
		`CREATE TABLE IF NOT EXISTS activity (
			id INTEGER PRIMARY KEY AUTOINCREMENT, occurred_at TEXT NOT NULL,
			component TEXT NOT NULL, instance TEXT NOT NULL, problem INTEGER NOT NULL,
			repository_url TEXT NOT NULL, repository_key TEXT NOT NULL, commit_sha TEXT NOT NULL,
			job_id INTEGER NOT NULL, run_id TEXT NOT NULL, message TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS activity_occurred_at ON activity(occurred_at)`,
		`CREATE TABLE IF NOT EXISTS activity_running (
			process TEXT PRIMARY KEY, seen_at_ms INTEGER NOT NULL, running_json TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS worker_health (
			worker_id TEXT PRIMARY KEY, status TEXT NOT NULL, detail TEXT NOT NULL,
			last_seen_at TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS component_health (
			name TEXT NOT NULL, reporter TEXT NOT NULL, label TEXT NOT NULL, state TEXT NOT NULL,
			summary TEXT NOT NULL, detail TEXT NOT NULL, url TEXT NOT NULL,
			version TEXT NOT NULL, version_url TEXT NOT NULL,
			checked_at TEXT NOT NULL, last_online_at TEXT NOT NULL, stale_after_ms INTEGER NOT NULL,
			PRIMARY KEY (name, reporter)
		)`,
		`CREATE TABLE IF NOT EXISTS build_queue (
			id INTEGER PRIMARY KEY AUTOINCREMENT, event_id TEXT NOT NULL UNIQUE,
			repository_url TEXT NOT NULL, ref TEXT NOT NULL, commit_sha TEXT NOT NULL,
			event_type TEXT NOT NULL, trigger_source TEXT NOT NULL, retry INTEGER NOT NULL,
			status TEXT NOT NULL, created_at TEXT NOT NULL, started_at TEXT NOT NULL DEFAULT '',
			finished_at TEXT NOT NULL DEFAULT '', attempts INTEGER NOT NULL DEFAULT 0,
			worker_id TEXT NOT NULL DEFAULT '', lease_token TEXT NOT NULL DEFAULT '',
			lease_until TEXT NOT NULL DEFAULT '', lease_until_ms INTEGER NOT NULL DEFAULT 0,
			cancel_requested INTEGER NOT NULL DEFAULT 0,
			last_error TEXT NOT NULL DEFAULT ''
		)`,
		`CREATE TABLE IF NOT EXISTS run_packages (
			run_id TEXT NOT NULL, role TEXT NOT NULL, alias TEXT NOT NULL, package TEXT NOT NULL,
			selector TEXT NOT NULL, digest TEXT NOT NULL, commit_sha TEXT NOT NULL,
			repository TEXT NOT NULL, producer_run_id TEXT NOT NULL,
			PRIMARY KEY (run_id, role, alias, package)
		)`,
		// The package tables index the package store, which is the source of truth.
		`CREATE TABLE IF NOT EXISTS packages (name TEXT PRIMARY KEY, owner TEXT NOT NULL)`,
		`CREATE TABLE IF NOT EXISTS package_entries (
			package TEXT NOT NULL, entry TEXT NOT NULL, digest TEXT NOT NULL, commit_sha TEXT NOT NULL,
			repository TEXT NOT NULL, run_id TEXT NOT NULL, published_at TEXT NOT NULL,
			PRIMARY KEY (package, entry)
		)`,
		// It replaces package_labels, whose key had no label set. The index is
		// filled from the store, so nothing is lost.
		`DROP TABLE IF EXISTS package_labels`,
		`CREATE TABLE IF NOT EXISTS package_set_labels (
			package TEXT NOT NULL, label_set TEXT NOT NULL, label TEXT NOT NULL, entry TEXT NOT NULL,
			PRIMARY KEY (package, label_set, label)
		)`,
		// Credential audit. Events never hold a value. The database is a
		// rebuildable cache, so this trail is operational, not tamper-proof.
		`CREATE TABLE IF NOT EXISTS credential_events (
			id INTEGER PRIMARY KEY AUTOINCREMENT, kind TEXT NOT NULL, occurred_at TEXT NOT NULL,
			credential TEXT NOT NULL, consumer TEXT NOT NULL, outcome TEXT NOT NULL, detail TEXT NOT NULL
		)`,
		`CREATE TABLE IF NOT EXISTS credential_usage (
			day TEXT NOT NULL, credential TEXT NOT NULL, resolves INTEGER NOT NULL,
			last_consumer TEXT NOT NULL, last_used_at TEXT NOT NULL,
			PRIMARY KEY (day, credential)
		)`,
		// Stages whose steps run on without the server, so that the next one can
		// pick them up. The handle is the stage runner's own description.
		`CREATE TABLE IF NOT EXISTS detached_stages (
			run_id TEXT NOT NULL, stage TEXT NOT NULL, event_id TEXT NOT NULL, platform TEXT NOT NULL,
			handle TEXT NOT NULL, started_at TEXT NOT NULL,
			PRIMARY KEY (run_id, stage)
		)`,
		// The stage images builds have used, so cleanup can tell which are not
		// used any more.
		`CREATE TABLE IF NOT EXISTS stage_images (
			reference TEXT PRIMARY KEY, platform TEXT NOT NULL, last_used_unix INTEGER NOT NULL
		)`,
		// The reliability summary: daily counts that outlive build history.
		// A row with an empty kind counts what ran; any other counts failures.
		`CREATE TABLE IF NOT EXISTS reliability_daily (
			day TEXT NOT NULL, repository_key TEXT NOT NULL, stage TEXT NOT NULL,
			kind TEXT NOT NULL, phase TEXT NOT NULL, step_key TEXT NOT NULL,
			step_command TEXT NOT NULL DEFAULT '',
			runs INTEGER NOT NULL DEFAULT 0, failures INTEGER NOT NULL DEFAULT 0,
			passed_on_retry INTEGER NOT NULL DEFAULT 0,
			last_run_id TEXT NOT NULL DEFAULT '', last_at TEXT NOT NULL DEFAULT '',
			PRIMARY KEY (day, repository_key, stage, kind, phase, step_key)
		) WITHOUT ROWID`,
		// The tags that release a repository, and the pattern they were looked
		// for with. See the release package.
		`CREATE TABLE IF NOT EXISTS release_patterns (
			repository_key TEXT NOT NULL, promotion TEXT NOT NULL, pattern TEXT NOT NULL,
			PRIMARY KEY (repository_key, promotion)
		) WITHOUT ROWID`,
		`CREATE TABLE IF NOT EXISTS release_tags (
			repository_key TEXT NOT NULL, promotion TEXT NOT NULL, tag TEXT NOT NULL,
			repository_url TEXT NOT NULL, commit_sha TEXT NOT NULL, object_sha TEXT NOT NULL,
			status TEXT NOT NULL, detail TEXT NOT NULL, event_id TEXT NOT NULL, run_id TEXT NOT NULL,
			updated_at TEXT NOT NULL,
			PRIMARY KEY (repository_key, promotion, tag)
		) WITHOUT ROWID`,
		`CREATE INDEX IF NOT EXISTS reliability_repository_day ON reliability_daily(repository_key, day)`,
		`CREATE INDEX IF NOT EXISTS credential_events_kind_time ON credential_events(kind, occurred_at)`,
		`CREATE INDEX IF NOT EXISTS run_packages_digest ON run_packages(package,digest,commit_sha)`,
		`CREATE INDEX IF NOT EXISTS runs_repository_started ON runs(repository_id, started_at)`,
		`CREATE INDEX IF NOT EXISTS runs_started_julianday ON runs(julianday(started_at))`,
		`CREATE INDEX IF NOT EXISTS build_queue_status_id ON build_queue(status,id)`,
		`CREATE INDEX IF NOT EXISTS build_queue_running_lease ON build_queue(status,lease_until_ms)`,
		`CREATE INDEX IF NOT EXISTS worker_health_last_seen ON worker_health(last_seen_at)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, fmt.Errorf("initialize build cache schema: %w", err)
		}
	}
	for _, migration := range []string{
		`ALTER TABLE runs ADD COLUMN attempts INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE runs ADD COLUMN effective_identity TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN build_version TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN reused_run TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN base_identity TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN rebuild_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN failure_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN failure_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN passed_on_retry TEXT NOT NULL DEFAULT ''`,
		// summary_key is set once a run is in the reliability summary: the
		// JSON key of its failure's row, or {} when it did not fail.
		`ALTER TABLE runs ADD COLUMN summary_key TEXT NOT NULL DEFAULT ''`,
		// The promotion a run carried out, and the build it released.
		`ALTER TABLE runs ADD COLUMN promotion TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN promoted_run TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE activity ADD COLUMN previous_sha TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE runs ADD COLUMN tag TEXT NOT NULL DEFAULT ''`,
		// What the effective identity is the fingerprint of, as JSON.
		`ALTER TABLE runs ADD COLUMN inputs_json TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE build_queue ADD COLUMN rebuild_reason TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE build_queue ADD COLUMN promotion TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE build_queue ADD COLUMN promoted_run TEXT NOT NULL DEFAULT ''`,
		// An inline job is a build the run command performs itself. It holds the
		// commit's slot like a worker's job, but no worker may ever take it.
		`ALTER TABLE build_queue ADD COLUMN inline INTEGER NOT NULL DEFAULT 0`,
		// The repository's normalized URL, which decides that two jobs are for
		// the same repository: a webhook names it by its clone URL, polling and
		// the UI by its registered URL.
		`ALTER TABLE build_queue ADD COLUMN repository_key TEXT NOT NULL DEFAULT ''`,
		// What a blocked job waits for; last_error has the full error.
		`ALTER TABLE build_queue ADD COLUMN blocked_kind TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE build_queue ADD COLUMN blocked_subject TEXT NOT NULL DEFAULT ''`,
		`ALTER TABLE stage_runs ADD COLUMN phases_json TEXT NOT NULL DEFAULT '[]'`,
		`ALTER TABLE stage_runs ADD COLUMN position INTEGER NOT NULL DEFAULT 0`,
		`ALTER TABLE stage_runs ADD COLUMN logs_json TEXT NOT NULL DEFAULT '{}'`,
		`ALTER TABLE stage_runs ADD COLUMN kept_from TEXT NOT NULL DEFAULT ''`,
		// Packages recorded before signing profiles existed were unsigned.
		`ALTER TABLE run_packages ADD COLUMN profile TEXT NOT NULL DEFAULT 'none'`,
		`ALTER TABLE package_entries ADD COLUMN profile TEXT NOT NULL DEFAULT 'none'`,
	} {
		if _, err := db.ExecContext(ctx, migration); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				db.Close()
				return nil, fmt.Errorf("migrate build cache schema: %w", err)
			}
		}
	}
	if err := backfillRepositoryKeys(ctx, db); err != nil {
		db.Close()
		return nil, err
	}
	// These need the migrated columns, so they come after them. Runs recorded
	// before rebuilds existed have no base identity; their effective identity
	// stands in for it.
	for _, statement := range []string{
		// Earlier layouts of the outcome indexes, which covered successes only.
		`DROP INDEX IF EXISTS runs_identity`,
		`DROP INDEX IF EXISTS runs_base_identity`,
		`CREATE INDEX IF NOT EXISTS runs_outcome_identity ON runs(effective_identity) WHERE reused_run=''`,
		`CREATE INDEX IF NOT EXISTS runs_outcome_base_identity ON runs(base_identity) WHERE reused_run=''`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, fmt.Errorf("initialize build cache schema: %w", err)
		}
	}
	return &Store{db: db}, nil
}

func (s *Store) Close() error {
	if err := s.db.Close(); err != nil {
		return fmt.Errorf("close SQLite store: %w", err)
	}
	return nil
}

func (s *Store) SaveRepository(ctx context.Context, repo build.Repository) error {
	branches, err := json.Marshal(repo.Branches)
	if err != nil {
		return fmt.Errorf("encode repository branches: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `INSERT INTO repositories (id,url,full_name,branches_json,updated_at)
		VALUES (?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET url=excluded.url,
		full_name=excluded.full_name,branches_json=excluded.branches_json,updated_at=excluded.updated_at`,
		repo.ID, repo.URL, repo.FullName, string(branches), repo.UpdatedAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("save repository %q: %w", repo.FullName, err)
	}
	return nil
}

func (s *Store) PruneRepositories(ctx context.Context, repositoryURLs []string) error {
	registered := make(map[string]struct{}, len(repositoryURLs))
	for _, repositoryURL := range repositoryURLs {
		registered[repositoryURL] = struct{}{}
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin repository cache reconciliation: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT url FROM repositories
		UNION SELECT url FROM polling_repositories
		UNION SELECT repository_url FROM polling_repository_heads
		UNION SELECT url FROM repository_checks`)
	if err != nil {
		return fmt.Errorf("list cached repository URLs: %w", err)
	}
	var cached []string
	for rows.Next() {
		var repositoryURL string
		if err := rows.Scan(&repositoryURL); err != nil {
			rows.Close()
			return fmt.Errorf("read cached repository URL: %w", err)
		}
		cached = append(cached, repositoryURL)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return fmt.Errorf("iterate cached repository URLs: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close cached repository URL query: %w", err)
	}

	for _, repositoryURL := range cached {
		if _, ok := registered[repositoryURL]; ok {
			continue
		}
		for _, statement := range []struct {
			query string
			url   string
		}{
			{`DELETE FROM polling_repository_heads WHERE repository_url=?`, repositoryURL},
			{`DELETE FROM polling_repositories WHERE url=?`, repositoryURL},
			{`DELETE FROM repositories WHERE url=?`, repositoryURL},
			{`DELETE FROM repository_checks WHERE url=?`, repositoryURL},
		} {
			if _, err := tx.ExecContext(ctx, statement.query, statement.url); err != nil {
				return fmt.Errorf("remove unregistered repository %q from cache: %w", repositoryURL, err)
			}
		}
	}
	if err := pruneReleaseTags(ctx, tx, repositoryURLs); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit repository cache reconciliation: %w", err)
	}
	return nil
}

func (s *Store) Repositories(ctx context.Context) ([]build.Repository, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id,url,full_name,branches_json,updated_at FROM repositories ORDER BY full_name`)
	if err != nil {
		return nil, fmt.Errorf("list repositories: %w", err)
	}
	defer rows.Close()
	var result []build.Repository
	for rows.Next() {
		var repo build.Repository
		var branches, updated string
		if err := rows.Scan(&repo.ID, &repo.URL, &repo.FullName, &branches, &updated); err != nil {
			return nil, fmt.Errorf("read repository: %w", err)
		}
		if err := json.Unmarshal([]byte(branches), &repo.Branches); err != nil {
			return nil, fmt.Errorf("decode branches for %q: %w", repo.FullName, err)
		}
		repo.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
		if err != nil {
			return nil, fmt.Errorf("parse repository refresh time: %w", err)
		}
		result = append(result, repo)
	}
	return result, rows.Err()
}

func (s *Store) RepositoryByURL(ctx context.Context, url string) (build.Repository, error) {
	var repo build.Repository
	var branches, updated string
	err := s.db.QueryRowContext(ctx, `SELECT id,url,full_name,branches_json,updated_at FROM repositories WHERE url=?`, url).
		Scan(&repo.ID, &repo.URL, &repo.FullName, &branches, &updated)
	if err != nil {
		return build.Repository{}, fmt.Errorf("repository %q: %w", url, err)
	}
	if err := json.Unmarshal([]byte(branches), &repo.Branches); err != nil {
		return build.Repository{}, fmt.Errorf("decode repository branches: %w", err)
	}
	repo.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated)
	if err != nil {
		return build.Repository{}, fmt.Errorf("parse repository refresh time: %w", err)
	}
	return repo, nil
}

func (s *Store) SaveRun(ctx context.Context, run build.Run) error {
	if run.Attempts < 1 {
		run.Attempts = 1
	}
	failureKind, failureJSON := "", ""
	if run.Failure != nil {
		encoded, err := json.Marshal(run.Failure)
		if err != nil {
			return fmt.Errorf("encode the failure of run %q: %w", run.ID, err)
		}
		failureKind, failureJSON = run.Failure.Kind, string(encoded)
	}
	inputs := ""
	if run.Inputs != nil {
		encoded, err := json.Marshal(run.Inputs)
		if err != nil {
			return fmt.Errorf("encode the inputs of run %q: %w", run.ID, err)
		}
		inputs = string(encoded)
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs
		(`+runColumns+`,failure_kind)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET status=excluded.status,
		finished_at=excluded.finished_at,error=excluded.error,attempts=excluded.attempts,
		effective_identity=excluded.effective_identity,build_version=excluded.build_version,
		reused_run=excluded.reused_run,base_identity=excluded.base_identity,
		rebuild_reason=excluded.rebuild_reason,failure_kind=excluded.failure_kind,
		failure_json=excluded.failure_json,passed_on_retry=excluded.passed_on_retry,
		promotion=excluded.promotion,promoted_run=excluded.promoted_run,tag=excluded.tag,inputs_json=excluded.inputs_json`,
		run.ID, run.Repository, run.Commit, run.Status, run.Trigger,
		run.StartedAt.UTC().Format(time.RFC3339Nano), timeText(run.FinishedAt), run.Error,
		run.Attempts, run.EffectiveIdentity, run.Version, run.ReusedRun, run.BaseIdentity, run.RebuildReason,
		failureJSON, run.PassedOnRetry, run.Promotion, run.PromotedRun, run.Tag, inputs, failureKind)
	if err != nil {
		return fmt.Errorf("save run %q: %w", run.ID, err)
	}
	return nil
}

// SaveStage records a stage with its whole output, which replaces what was saved
// of it while it ran.
func (s *Store) SaveStage(ctx context.Context, stage build.StageRun) error {
	phases, err := json.Marshal(stage.Phases)
	if err != nil {
		return fmt.Errorf("encode phases for stage %q: %w", stage.Name, err)
	}
	logs, err := json.Marshal(stage.Logs)
	if err != nil {
		return fmt.Errorf("encode logs for stage %q: %w", stage.Name, err)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saving stage %q for run %q: %w", stage.Name, stage.RunID, err)
	}
	defer tx.Rollback()
	_, err = tx.ExecContext(ctx, `INSERT INTO stage_runs
		(run_id,name,status,started_at,finished_at,error,output_hash,phases_json,position,logs_json,kept_from)
		VALUES (?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(run_id,name) DO UPDATE SET status=excluded.status,started_at=excluded.started_at,finished_at=excluded.finished_at,
		error=excluded.error,output_hash=excluded.output_hash,phases_json=excluded.phases_json,
		logs_json=excluded.logs_json,kept_from=excluded.kept_from`,
		stage.RunID, stage.Name, stage.Status, stage.StartedAt.UTC().Format(time.RFC3339Nano),
		timeText(stage.FinishedAt), stage.Error, stage.OutputHash, string(phases),
		stage.Position, string(logs), stage.KeptFrom)
	if err != nil {
		return fmt.Errorf("save stage %q for run %q: %w", stage.Name, stage.RunID, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM live_logs WHERE run_id=? AND stage=?`, stage.RunID, stage.Name); err != nil {
		return fmt.Errorf("replace the live output of stage %q for run %q: %w", stage.Name, stage.RunID, err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit stage %q for run %q: %w", stage.Name, stage.RunID, err)
	}
	return nil
}

func (s *Store) Runs(ctx context.Context, id string) ([]build.Run, error) {
	query := `SELECT ` + runColumns + ` FROM runs`
	args := []any{}
	if id != "" {
		query += ` WHERE id=?`
		args = append(args, id)
	}
	query += ` ORDER BY started_at DESC`
	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("list runs: %w", err)
	}
	return scanRuns(rows, "runs")
}

// CloseInterrupted records the runs of a commit that are still marked as
// running, and the stage each was in, as interrupted, and returns them.
// The stages' logs are left as they are. See build.Store for who may call it.
func (s *Store) CloseInterrupted(ctx context.Context, repositoryID, commit string, at time.Time) ([]build.Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM runs
		WHERE repository_id=? AND commit_sha=? AND status='running'`, repositoryID, commit)
	if err != nil {
		return nil, fmt.Errorf("find interrupted runs of commit %q: %w", commit, err)
	}
	runs, err := scanRuns(rows, "interrupted runs of commit "+commit)
	if err != nil {
		return nil, err
	}
	for index := range runs {
		run := &runs[index]
		if err := s.closeRun(ctx, run, false, at); err != nil {
			return nil, fmt.Errorf("close interrupted run %q: %w", run.ID, err)
		}
	}
	return runs, nil
}

// CloseRun ends one run that is still marked as running; see build.Store.
func (s *Store) CloseRun(ctx context.Context, runID string, cancelled bool, at time.Time) (build.Run, bool, error) {
	runs, err := s.Runs(ctx, runID)
	if err != nil || len(runs) != 1 || runs[0].Status != "running" {
		return build.Run{}, false, err
	}
	if err := s.closeRun(ctx, &runs[0], cancelled, at); err != nil {
		return build.Run{}, false, fmt.Errorf("close run %q: %w", runID, err)
	}
	return runs[0], true, nil
}

// closeRun ends a running run and the stage it was in: as failed when someone
// cancelled it, otherwise as interrupted.
func (s *Store) closeRun(ctx context.Context, run *build.Run, cancelled bool, at time.Time) error {
	status, message, kind := build.StatusInterrupted, build.InterruptedMessage, build.FailureInterrupted
	if cancelled {
		status, message, kind = "failed", build.CancelledMessage, build.FailureKilled
	}
	stages, err := s.Stages(ctx, run.ID)
	if err != nil {
		return err
	}
	failure := build.Failure{Kind: kind}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, stage := range stages {
		if stage.Status != "running" {
			continue
		}
		failure.Stage = stage.Name
		for index := range stage.Phases {
			if phase := &stage.Phases[index]; phase.Status == "running" {
				phase.Status, phase.FinishedAt, phase.Error = status, at, message
				failure.Phase = phase.Name
			}
		}
		phases, err := json.Marshal(stage.Phases)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `UPDATE stage_runs SET status=?,finished_at=?,error=?,phases_json=?
			WHERE run_id=? AND name=?`, status, timeText(at), message, string(phases), run.ID, stage.Name); err != nil {
			return err
		}
	}
	encoded, err := json.Marshal(failure)
	if err != nil {
		return err
	}
	// A run interrupted while taking over an earlier run's outputs did not
	// reuse them after all.
	if _, err := tx.ExecContext(ctx, `UPDATE runs SET status=?,finished_at=?,error=?,failure_kind=?,failure_json=?,reused_run=''
		WHERE id=? AND status='running'`, status, timeText(at), message, failure.Kind, string(encoded), run.ID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	run.Status, run.FinishedAt, run.Error, run.Failure, run.ReusedRun = status, at, message, &failure, ""
	return nil
}

// sameInputs matches runs of one base identity. Runs recorded before base
// identities existed are matched on their effective identity.
const sameInputs = `(base_identity=? OR (base_identity='' AND effective_identity=?))`

// Outcomes returns the finished runs with a base identity that built, or
// failed to build, themselves (not reuses of another run), newest first.
// Rebuilds count: their base identity is that of the inputs they built again.
func (s *Store) Outcomes(ctx context.Context, identity string) ([]build.Run, error) {
	if identity == "" {
		return nil, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM runs
		WHERE status IN ('succeeded','failed','interrupted') AND reused_run='' AND `+sameInputs+`
		ORDER BY julianday(started_at) DESC`, identity, identity)
	if err != nil {
		return nil, fmt.Errorf("find builds with identity %q: %w", identity, err)
	}
	return scanRuns(rows, "builds with identity "+identity)
}

// MarkPassedOnRetry records a successful run against the earlier build
// failures of the same inputs that no run has passed yet.
func (s *Store) MarkPassedOnRetry(ctx context.Context, identity, runID string, countSummary bool) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("link failures overturned by run %q: %w", runID, err)
	}
	defer tx.Rollback()
	rows, err := tx.QueryContext(ctx, `UPDATE runs SET passed_on_retry=?
		WHERE status='failed' AND failure_kind=? AND reused_run='' AND passed_on_retry='' AND id<>?
		AND `+sameInputs+` RETURNING summary_key`, runID, build.FailureBuild, runID, identity, identity)
	if err != nil {
		return fmt.Errorf("link failures overturned by run %q: %w", runID, err)
	}
	var keys []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return fmt.Errorf("link failures overturned by run %q: %w", runID, err)
		}
		keys = append(keys, key)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return fmt.Errorf("link failures overturned by run %q: %w", runID, err)
	}
	if countSummary {
		for _, key := range keys {
			if err := addPassedOnRetry(ctx, tx, key); err != nil {
				return fmt.Errorf("count failures overturned by run %q: %w", runID, err)
			}
		}
	}
	return tx.Commit()
}

// runColumns are the columns of a run, in the order scanRuns reads them.
const runColumns = `id,repository_id,commit_sha,status,trigger_source,started_at,finished_at,error,attempts,effective_identity,build_version,reused_run,base_identity,rebuild_reason,failure_json,passed_on_retry,promotion,promoted_run,tag,inputs_json`

// scanRuns reads and closes rows selected with runColumns.
func scanRuns(rows *sql.Rows, what string) ([]build.Run, error) {
	defer rows.Close()
	var result []build.Run
	for rows.Next() {
		var run build.Run
		var started, finished, failure, inputs string
		if err := rows.Scan(&run.ID, &run.Repository, &run.Commit, &run.Status, &run.Trigger,
			&started, &finished, &run.Error, &run.Attempts, &run.EffectiveIdentity, &run.Version, &run.ReusedRun,
			&run.BaseIdentity, &run.RebuildReason, &failure, &run.PassedOnRetry,
			&run.Promotion, &run.PromotedRun, &run.Tag, &inputs); err != nil {
			return nil, fmt.Errorf("read %s: %w", what, err)
		}
		if failure != "" {
			run.Failure = &build.Failure{}
			if err := json.Unmarshal([]byte(failure), run.Failure); err != nil {
				return nil, fmt.Errorf("read the failure of run %q: %w", run.ID, err)
			}
		}
		if inputs != "" {
			run.Inputs = &build.Manifest{}
			if err := json.Unmarshal([]byte(inputs), run.Inputs); err != nil {
				return nil, fmt.Errorf("read the inputs of run %q: %w", run.ID, err)
			}
		}
		var err error
		if run.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return nil, fmt.Errorf("parse build start time: %w", err)
		}
		if finished != "" {
			if run.FinishedAt, err = time.Parse(time.RFC3339Nano, finished); err != nil {
				return nil, fmt.Errorf("parse build finish time: %w", err)
			}
		}
		result = append(result, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate %s: %w", what, err)
	}
	return result, nil
}

func (s *Store) RunsForCommit(ctx context.Context, repositoryID, commit string) ([]build.Run, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT `+runColumns+` FROM runs
		WHERE repository_id=? AND commit_sha=? ORDER BY started_at DESC`, repositoryID, commit)
	if err != nil {
		return nil, fmt.Errorf("list builds for repository %q commit %q: %w", repositoryID, commit, err)
	}
	return scanRuns(rows, "builds for commit "+commit)
}

// LatestRunStatuses returns the status of the most recently started run of each
// commit in a repository. Commits without a run are absent. Promotions are left
// out: a release that failed does not make the commit's build a failed one.
func (s *Store) LatestRunStatuses(ctx context.Context, repositoryID string) (map[string]string, error) {
	return s.runStatuses(ctx, repositoryID, -1)
}

// RecentRunStatuses is LatestRunStatuses over only the newest runs, for
// callers that ask often.
func (s *Store) RecentRunStatuses(ctx context.Context, repositoryID string, limit int) (map[string]string, error) {
	return s.runStatuses(ctx, repositoryID, limit)
}

// runStatuses reads at most limit of a repository's newest runs; a negative
// limit reads them all.
func (s *Store) runStatuses(ctx context.Context, repositoryID string, limit int) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT commit_sha,status FROM runs
		WHERE repository_id=? AND promotion='' ORDER BY julianday(started_at) DESC LIMIT ?`, repositoryID, limit)
	if err != nil {
		return nil, fmt.Errorf("list build statuses for repository %q: %w", repositoryID, err)
	}
	defer rows.Close()
	result := map[string]string{}
	for rows.Next() {
		var commit, status string
		if err := rows.Scan(&commit, &status); err != nil {
			return nil, fmt.Errorf("read build status: %w", err)
		}
		if _, seen := result[commit]; !seen {
			result[commit] = status
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate build statuses: %w", err)
	}
	return result, nil
}

func (s *Store) Stages(ctx context.Context, runID string) ([]build.StageRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id,name,status,started_at,finished_at,error,output_hash,phases_json,position,kept_from
		FROM stage_runs WHERE run_id=? ORDER BY position,started_at,name`, runID)
	if err != nil {
		return nil, fmt.Errorf("list stages for run %q: %w", runID, err)
	}
	defer rows.Close()
	var result []build.StageRun
	for rows.Next() {
		var stage build.StageRun
		var started, finished, phases string
		if err := rows.Scan(&stage.RunID, &stage.Name, &stage.Status, &started, &finished,
			&stage.Error, &stage.OutputHash, &phases, &stage.Position, &stage.KeptFrom); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(phases), &stage.Phases); err != nil {
			return nil, fmt.Errorf("decode phases for stage %q: %w", stage.Name, err)
		}
		if stage.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return nil, err
		}
		if finished != "" {
			if stage.FinishedAt, err = time.Parse(time.RFC3339Nano, finished); err != nil {
				return nil, err
			}
		}
		result = append(result, stage)
	}
	return result, rows.Err()
}

func (s *Store) ClaimDelivery(ctx context.Context, id string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `INSERT INTO webhook_deliveries (id,received_at) VALUES (?,?)
		ON CONFLICT(id) DO NOTHING`, id, time.Now().UTC().Format(time.RFC3339Nano))
	if err != nil {
		return false, fmt.Errorf("record webhook delivery: %w", err)
	}
	count, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check webhook delivery: %w", err)
	}
	return count == 1, nil
}

func (s *Store) ReleaseDelivery(ctx context.Context, id string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE id=?`, id); err != nil {
		return fmt.Errorf("release webhook delivery: %w", err)
	}
	return nil
}

func (s *Store) PollingHeads(ctx context.Context, repositoryURL string) (map[string]string, bool, error) {
	var exists int
	err := s.db.QueryRowContext(ctx, `SELECT 1 FROM polling_repositories WHERE url=?`, repositoryURL).Scan(&exists)
	if err != nil && err != sql.ErrNoRows {
		return nil, false, fmt.Errorf("read polling snapshot for %q: %w", repositoryURL, err)
	}
	if err == sql.ErrNoRows {
		return nil, false, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT branch_name,head_sha FROM polling_repository_heads WHERE repository_url=?`,
		repositoryURL)
	if err != nil {
		return nil, false, fmt.Errorf("read polling heads for %q: %w", repositoryURL, err)
	}
	defer rows.Close()
	heads := make(map[string]string)
	for rows.Next() {
		var branch, head string
		if err := rows.Scan(&branch, &head); err != nil {
			return nil, false, fmt.Errorf("read polling head for %q: %w", repositoryURL, err)
		}
		heads[branch] = head
	}
	if err := rows.Err(); err != nil {
		return nil, false, fmt.Errorf("iterate polling heads for %q: %w", repositoryURL, err)
	}
	return heads, true, nil
}

func (s *Store) SavePollingHeads(ctx context.Context, repositoryURL string, heads map[string]string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin polling snapshot for %q: %w", repositoryURL, err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO polling_repositories (url,observed_at) VALUES (?,?)
		ON CONFLICT(url) DO UPDATE SET observed_at=excluded.observed_at`,
		repositoryURL, time.Now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("save polling snapshot for %q: %w", repositoryURL, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM polling_repository_heads WHERE repository_url=?`, repositoryURL); err != nil {
		return fmt.Errorf("replace polling heads for %q: %w", repositoryURL, err)
	}
	for branch, head := range heads {
		if _, err := tx.ExecContext(ctx, `INSERT INTO polling_repository_heads (repository_url,branch_name,head_sha)
			VALUES (?,?,?)`, repositoryURL, branch, head); err != nil {
			return fmt.Errorf("save polling head %q for %q: %w", branch, repositoryURL, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit polling snapshot for %q: %w", repositoryURL, err)
	}
	return nil
}

func (s *Store) RecordEvent(ctx context.Context, event build.Event) error {
	if event.OccurredAt.IsZero() {
		event.OccurredAt = time.Now().UTC()
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO events
		(kind,message,current_sha,updated_sha,occurred_at) VALUES (?,?,?,?,?)`,
		event.Kind, event.Message, event.CurrentSHA, event.UpdatedSHA,
		event.OccurredAt.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return fmt.Errorf("record event %q: %w", event.Kind, err)
	}
	return nil
}

func (s *Store) RecentEvents(ctx context.Context, limit int) ([]build.Event, error) {
	if limit < 1 {
		return []build.Event{}, nil
	}
	rows, err := s.db.QueryContext(ctx, `SELECT id,kind,message,current_sha,updated_sha,occurred_at
		FROM events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("list recent events: %w", err)
	}
	defer rows.Close()
	events := make([]build.Event, 0, limit)
	for rows.Next() {
		var event build.Event
		var occurredAt string
		if err := rows.Scan(&event.ID, &event.Kind, &event.Message, &event.CurrentSHA,
			&event.UpdatedSHA, &occurredAt); err != nil {
			return nil, fmt.Errorf("read recent event: %w", err)
		}
		event.OccurredAt, err = time.Parse(time.RFC3339Nano, occurredAt)
		if err != nil {
			return nil, fmt.Errorf("parse event time %q: %w", occurredAt, err)
		}
		events = append(events, event)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate recent events: %w", err)
	}
	return events, nil
}

// PruneBefore deletes completed runs that started before cutoff, with their
// stages, package records and stored outputs under artifactRoot. Outputs are
// removed only for run IDs of the form this application writes.
func (s *Store) PruneBefore(ctx context.Context, cutoff time.Time, artifactRoot string) (int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT id FROM runs WHERE finished_at != '' AND started_at < ?`,
		cutoff.UTC().Format(time.RFC3339Nano))
	if err != nil {
		return 0, fmt.Errorf("find expired runs: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read expired run: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Close(); err != nil {
		return 0, err
	}
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("iterate expired runs: %w", err)
	}
	for _, id := range ids {
		if _, err := s.db.ExecContext(ctx, `DELETE FROM stage_runs WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("prune stages for run %q: %w", id, err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM live_logs WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("prune live output of run %q: %w", id, err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM run_packages WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("prune packages of run %q: %w", id, err)
		}
		if _, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE id=?`, id); err != nil {
			return 0, fmt.Errorf("prune run %q: %w", id, err)
		}
		if validArtifactRunID(id) {
			if err := removeRunArtifacts(artifactRoot, id); err != nil {
				return 0, err
			}
		}
	}
	return len(ids), nil
}

func (s *Store) DeleteRun(ctx context.Context, id, artifactRoot string) error {
	if !validArtifactRunID(id) {
		return fmt.Errorf("invalid run ID %q", id)
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin run deletion: %w", err)
	}
	defer tx.Rollback()

	var finished string
	if err := tx.QueryRowContext(ctx, `SELECT finished_at FROM runs WHERE id=?`, id).Scan(&finished); err != nil {
		if err == sql.ErrNoRows {
			return fmt.Errorf("run %q not found", id)
		}
		return fmt.Errorf("read run %q before deletion: %w", id, err)
	}
	if finished == "" {
		return fmt.Errorf("cannot delete run %q while it is active", id)
	}
	if err := removeRunArtifacts(artifactRoot, id); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM stage_runs WHERE run_id=?`, id); err != nil {
		return fmt.Errorf("delete stages for run %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM live_logs WHERE run_id=?`, id); err != nil {
		return fmt.Errorf("delete live output of run %q: %w", id, err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM run_packages WHERE run_id=?`, id); err != nil {
		return fmt.Errorf("delete package records for run %q: %w", id, err)
	}
	result, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id=? AND finished_at != ''`, id)
	if err != nil {
		return fmt.Errorf("delete run %q: %w", id, err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return fmt.Errorf("check deletion of run %q: %w", id, err)
	}
	if deleted != 1 {
		return fmt.Errorf("run %q was not deleted", id)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit deletion of run %q: %w", id, err)
	}
	return nil
}

func (s *Store) ClearCompletedRuns(ctx context.Context, artifactRoot string) (int, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin completed run cleanup: %w", err)
	}
	defer tx.Rollback()

	rows, err := tx.QueryContext(ctx, `SELECT id FROM runs WHERE finished_at != '' ORDER BY id`)
	if err != nil {
		return 0, fmt.Errorf("list completed runs for cleanup: %w", err)
	}
	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return 0, fmt.Errorf("read completed run for cleanup: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		rows.Close()
		return 0, fmt.Errorf("iterate completed runs for cleanup: %w", err)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("close completed run cleanup query: %w", err)
	}

	for _, id := range ids {
		if !validArtifactRunID(id) {
			return 0, fmt.Errorf("invalid run ID %q", id)
		}
	}
	for _, id := range ids {
		if err := removeRunArtifacts(artifactRoot, id); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM stage_runs WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("delete stages for run %q: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM live_logs WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("delete live output of run %q: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM run_packages WHERE run_id=?`, id); err != nil {
			return 0, fmt.Errorf("delete package records for run %q: %w", id, err)
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM runs WHERE id=? AND finished_at != ''`, id); err != nil {
			return 0, fmt.Errorf("delete run %q: %w", id, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit completed run cleanup: %w", err)
	}
	return len(ids), nil
}

func validArtifactRunID(id string) bool {
	if len(id) != 32 {
		return false
	}
	for _, char := range id {
		if !((char >= '0' && char <= '9') || (char >= 'a' && char <= 'f') || (char >= 'A' && char <= 'F')) {
			return false
		}
	}
	return true
}

func removeRunArtifacts(root, id string) error {
	if !validArtifactRunID(id) {
		return fmt.Errorf("invalid run ID %q", id)
	}
	if strings.TrimSpace(root) == "" {
		return fmt.Errorf("artifact storage root is not configured")
	}
	if err := os.RemoveAll(filepath.Join(root, id)); err != nil {
		return fmt.Errorf("remove artifacts for run %q: %w", id, err)
	}
	return nil
}

func timeText(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}

// backfillRepositoryKeys sets the repository key of queue jobs recorded before
// the key existed.
func backfillRepositoryKeys(ctx context.Context, db *sql.DB) error {
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT repository_url FROM build_queue WHERE repository_key=''`)
	if err != nil {
		return fmt.Errorf("find queue jobs without a repository key: %w", err)
	}
	var urls []string
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err != nil {
			rows.Close()
			return fmt.Errorf("read queue job repository: %w", err)
		}
		urls = append(urls, url)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return fmt.Errorf("list queue job repositories: %w", err)
	}
	for _, url := range urls {
		if _, err := db.ExecContext(ctx, `UPDATE build_queue SET repository_key=? WHERE repository_url=? AND repository_key=''`,
			build.NormalizeRepositoryURL(url), url); err != nil {
			return fmt.Errorf("set the repository key of queue jobs for %q: %w", url, err)
		}
	}
	return nil
}
