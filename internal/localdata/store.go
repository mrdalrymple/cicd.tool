package localdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"cicd/internal/build"
)

type Store struct {
	db *sql.DB
}

func OpenStore(ctx context.Context, databasePath string) (*Store, error) {
	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return nil, fmt.Errorf("open SQLite database %q: %w", databasePath, err)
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
			output_hash TEXT NOT NULL, PRIMARY KEY (run_id, name)
		)`,
		`CREATE TABLE IF NOT EXISTS webhook_deliveries (
			id TEXT PRIMARY KEY, received_at TEXT NOT NULL
		)`,
		`CREATE INDEX IF NOT EXISTS runs_repository_started ON runs(repository_id, started_at)`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			db.Close()
			return nil, fmt.Errorf("initialize build cache schema: %w", err)
		}
	}
	for _, migration := range []string{
		`ALTER TABLE runs ADD COLUMN attempts INTEGER NOT NULL DEFAULT 1`,
		`ALTER TABLE runs ADD COLUMN effective_identity TEXT NOT NULL DEFAULT ''`,
	} {
		if _, err := db.ExecContext(ctx, migration); err != nil {
			if !strings.Contains(strings.ToLower(err.Error()), "duplicate column name") {
				db.Close()
				return nil, fmt.Errorf("migrate build cache schema: %w", err)
			}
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
	_, err := s.db.ExecContext(ctx, `INSERT INTO runs
		(id,repository_id,commit_sha,status,trigger_source,started_at,finished_at,error,attempts,effective_identity)
		VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(id) DO UPDATE SET status=excluded.status,
		finished_at=excluded.finished_at,error=excluded.error,attempts=excluded.attempts,
		effective_identity=excluded.effective_identity`,
		run.ID, run.Repository, run.Commit, run.Status, run.Trigger,
		run.StartedAt.UTC().Format(time.RFC3339Nano), timeText(run.FinishedAt), run.Error,
		run.Attempts, run.EffectiveIdentity)
	if err != nil {
		return fmt.Errorf("save run %q: %w", run.ID, err)
	}
	return nil
}

func (s *Store) SaveStage(ctx context.Context, stage build.StageRun) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO stage_runs
		(run_id,name,status,started_at,finished_at,error,output_hash) VALUES (?,?,?,?,?,?,?)
		ON CONFLICT(run_id,name) DO UPDATE SET status=excluded.status,finished_at=excluded.finished_at,
		error=excluded.error,output_hash=excluded.output_hash`,
		stage.RunID, stage.Name, stage.Status, stage.StartedAt.UTC().Format(time.RFC3339Nano),
		timeText(stage.FinishedAt), stage.Error, stage.OutputHash)
	if err != nil {
		return fmt.Errorf("save stage %q for run %q: %w", stage.Name, stage.RunID, err)
	}
	return nil
}

func (s *Store) Runs(ctx context.Context, id string) ([]build.Run, error) {
	query := `SELECT id,repository_id,commit_sha,status,trigger_source,started_at,finished_at,error,attempts,effective_identity FROM runs`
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
	defer rows.Close()
	var result []build.Run
	for rows.Next() {
		var run build.Run
		var started, finished string
		if err := rows.Scan(&run.ID, &run.Repository, &run.Commit, &run.Status, &run.Trigger, &started, &finished, &run.Error, &run.Attempts, &run.EffectiveIdentity); err != nil {
			return nil, err
		}
		if run.StartedAt, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return nil, err
		}
		if finished != "" {
			if run.FinishedAt, err = time.Parse(time.RFC3339Nano, finished); err != nil {
				return nil, err
			}
		}
		result = append(result, run)
	}
	return result, rows.Err()
}

func (s *Store) Stages(ctx context.Context, runID string) ([]build.StageRun, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id,name,status,started_at,finished_at,error,output_hash
		FROM stage_runs WHERE run_id=? ORDER BY started_at,name`, runID)
	if err != nil {
		return nil, fmt.Errorf("list stages for run %q: %w", runID, err)
	}
	defer rows.Close()
	var result []build.StageRun
	for rows.Next() {
		var stage build.StageRun
		var started, finished string
		if err := rows.Scan(&stage.RunID, &stage.Name, &stage.Status, &started, &finished, &stage.Error, &stage.OutputHash); err != nil {
			return nil, err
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

func (s *Store) PruneBefore(ctx context.Context, cutoff time.Time) (int, error) {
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
		if _, err := s.db.ExecContext(ctx, `DELETE FROM runs WHERE id=?`, id); err != nil {
			return 0, fmt.Errorf("prune run %q: %w", id, err)
		}
	}
	if _, err := s.db.ExecContext(ctx, `DELETE FROM webhook_deliveries WHERE received_at < ?`,
		cutoff.UTC().Format(time.RFC3339Nano)); err != nil {
		return 0, fmt.Errorf("prune webhook deliveries: %w", err)
	}
	return len(ids), nil
}

func timeText(value time.Time) string {
	if value.IsZero() {
		return ""
	}
	return value.UTC().Format(time.RFC3339Nano)
}
