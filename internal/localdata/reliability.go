package localdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"app/internal/build"
)

// The reliability summary is kept in reliability_daily: one row per day,
// repository, stage, kind, phase and step. Rows with an empty kind count what
// ran; the others count failures and how many of them a retry overturned.

// RecordRunSummary adds a finished run to the reliability summary, once: a run
// already added is left alone, so saving or recording it again cannot count
// it twice.
func (s *Store) RecordRunSummary(ctx context.Context, summary build.RunSummary) error {
	key := []byte("{}")
	if summary.Failure != nil {
		var err error
		if key, err = json.Marshal(summary.Failure); err != nil {
			return fmt.Errorf("encode the summary key of run %q: %w", summary.RunID, err)
		}
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("add run %q to the reliability summary: %w", summary.RunID, err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `UPDATE runs SET summary_key=? WHERE id=? AND summary_key=''`, string(key), summary.RunID)
	if err != nil {
		return fmt.Errorf("add run %q to the reliability summary: %w", summary.RunID, err)
	}
	if changed, err := result.RowsAffected(); err != nil || changed == 0 {
		return err // already counted, or the run is gone
	}
	at := storedTime(summary.At)
	for _, count := range summary.Counts {
		k := count.Key
		if _, err := tx.ExecContext(ctx, `INSERT INTO reliability_daily
			(day, repository_key, stage, kind, phase, step_key, step_command, runs, failures, last_run_id, last_at)
			VALUES (?,?,?,?,?,?,?,?,?,?,?)
			ON CONFLICT(day, repository_key, stage, kind, phase, step_key) DO UPDATE SET
				runs = reliability_daily.runs + excluded.runs,
				failures = reliability_daily.failures + excluded.failures,
				step_command = excluded.step_command,
				last_run_id = CASE WHEN excluded.last_at >= reliability_daily.last_at
					THEN excluded.last_run_id ELSE reliability_daily.last_run_id END,
				last_at = CASE WHEN excluded.last_at >= reliability_daily.last_at
					THEN excluded.last_at ELSE reliability_daily.last_at END`,
			k.Day, k.Repository, k.Stage, k.Kind, k.Phase, k.StepKey, k.StepCommand,
			count.Runs, count.Failures, summary.RunID, at); err != nil {
			return fmt.Errorf("add run %q to the reliability summary: %w", summary.RunID, err)
		}
	}
	return tx.Commit()
}

// addPassedOnRetry adds a pass on retry to the row a failure was counted in.
// A run with no summary key was never counted, and one whose row was pruned
// gets a row again, which the next prune removes.
func addPassedOnRetry(ctx context.Context, tx *sql.Tx, summaryKey string) error {
	if summaryKey == "" || summaryKey == "{}" {
		return nil
	}
	var k build.SummaryKey
	if err := json.Unmarshal([]byte(summaryKey), &k); err != nil {
		return fmt.Errorf("read summary key %q: %w", summaryKey, err)
	}
	_, err := tx.ExecContext(ctx, `INSERT INTO reliability_daily
		(day, repository_key, stage, kind, phase, step_key, passed_on_retry) VALUES (?,?,?,?,?,?,1)
		ON CONFLICT(day, repository_key, stage, kind, phase, step_key) DO UPDATE SET
			passed_on_retry = reliability_daily.passed_on_retry + 1`,
		k.Day, k.Repository, k.Stage, k.Kind, k.Phase, k.StepKey)
	return err
}

// ReliabilityFilter selects days (YYYY-MM-DD, inclusive; empty for no bound)
// and optionally one repository by its normalized URL.
type ReliabilityFilter struct {
	Repository string
	Since      string
	Until      string
}

func (f ReliabilityFilter) where() (string, []any) {
	clauses, args := []string{"1=1"}, []any{}
	if f.Repository != "" {
		clauses, args = append(clauses, "repository_key=?"), append(args, build.NormalizeRepositoryURL(f.Repository))
	}
	if f.Since != "" {
		clauses, args = append(clauses, "day>=?"), append(args, f.Since)
	}
	if f.Until != "" {
		clauses, args = append(clauses, "day<=?"), append(args, f.Until)
	}
	return strings.Join(clauses, " AND "), args
}

// StepFailures are the failures of one step (or of a stage, when the step is
// unknown) of one kind over the selected days, with how often it ran.
type StepFailures struct {
	Repository    string `json:"repository"`
	Stage         string `json:"stage"`
	StepKey       string `json:"step_key"`
	StepCommand   string `json:"step_command"`
	Kind          string `json:"kind"`
	Phase         string `json:"phase"`
	Failures      int    `json:"failures"`
	PassedOnRetry int    `json:"passed_on_retry"`
	// Runs is how many times the step (or stage) ran in those days.
	Runs      int       `json:"runs"`
	LastRunID string    `json:"last_run_id"`
	LastAt    time.Time `json:"last_at,omitzero"`
}

// BuildFailures lists the failures of the pipelines' own work (kinds build and
// killed) by step, most overturned first, then most frequent.
func (s *Store) BuildFailures(ctx context.Context, filter ReliabilityFilter) ([]StepFailures, error) {
	where, args := filter.where()
	rows, err := s.db.QueryContext(ctx, `WITH days AS (
			-- The command and the last run come from the newest day, numbered 1.
			SELECT repository_key, stage, step_key, kind, phase, step_command, failures, passed_on_retry, last_at, last_run_id,
				ROW_NUMBER() OVER (PARTITION BY repository_key, stage, step_key, kind, phase
					ORDER BY last_at DESC, day DESC) AS age
			FROM reliability_daily WHERE kind IN (?,?) AND `+where+`
		), failed AS (
			SELECT repository_key, stage, step_key, kind, phase, MAX(CASE WHEN age=1 THEN step_command END) AS step_command,
				SUM(failures) AS failures, SUM(passed_on_retry) AS passed, MAX(last_at) AS last_at,
				MAX(CASE WHEN age=1 THEN last_run_id END) AS last_run_id
			FROM days GROUP BY repository_key, stage, step_key, kind, phase
		), ran AS (
			SELECT repository_key, stage, step_key, SUM(runs) AS runs
			FROM reliability_daily WHERE kind='' AND `+where+`
			GROUP BY repository_key, stage, step_key
		)
		SELECT f.repository_key, f.stage, f.step_key, f.step_command, f.kind, f.phase, f.failures, f.passed,
			COALESCE(r.runs, 0), f.last_run_id, f.last_at
		FROM failed f LEFT JOIN ran r USING (repository_key, stage, step_key)
		ORDER BY f.passed DESC, f.failures DESC, f.last_at DESC`,
		append(append([]any{build.FailureBuild, build.FailureKilled}, args...), args...)...)
	if err != nil {
		return nil, fmt.Errorf("read build failures: %w", err)
	}
	defer rows.Close()
	var result []StepFailures
	for rows.Next() {
		var f StepFailures
		if err := rows.Scan(&f.Repository, &f.Stage, &f.StepKey, &f.StepCommand, &f.Kind, &f.Phase,
			&f.Failures, &f.PassedOnRetry, &f.Runs, &f.LastRunID, readTime(&f.LastAt)); err != nil {
			return nil, fmt.Errorf("read build failures: %w", err)
		}
		result = append(result, f)
	}
	return result, rows.Err()
}

// InfrastructureFailures are the infrastructure failures in one stage phase
// (or outside any stage) over the selected days.
type InfrastructureFailures struct {
	Stage        string    `json:"stage"`
	Phase        string    `json:"phase"`
	Failures     int       `json:"failures"`
	Repositories int       `json:"repositories"`
	LastRunID    string    `json:"last_run_id"`
	LastAt       time.Time `json:"last_at,omitzero"`
}

// InfrastructureReport is the infrastructure failures over the selected days,
// with how many runs there were in them.
type InfrastructureReport struct {
	Runs     int                      `json:"runs"`
	Failures []InfrastructureFailures `json:"failures"`
}

// Infrastructure reports infrastructure failures by stage and phase, most
// frequent first.
func (s *Store) Infrastructure(ctx context.Context, filter ReliabilityFilter) (InfrastructureReport, error) {
	where, args := filter.where()
	var report InfrastructureReport
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(SUM(runs), 0) FROM reliability_daily
		WHERE kind='' AND stage='' AND step_key='' AND `+where, args...).Scan(&report.Runs); err != nil {
		return report, fmt.Errorf("count runs: %w", err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT stage, phase, SUM(failures), COUNT(DISTINCT repository_key),
			MAX(CASE WHEN age=1 THEN last_run_id END), MAX(last_at)
		FROM (SELECT stage, phase, failures, repository_key, last_run_id, last_at,
				ROW_NUMBER() OVER (PARTITION BY stage, phase ORDER BY last_at DESC, day DESC, repository_key) AS age
			FROM reliability_daily WHERE kind=? AND `+where+`) AS days
		GROUP BY stage, phase ORDER BY SUM(failures) DESC`, append([]any{build.FailureInfrastructure}, args...)...)
	if err != nil {
		return report, fmt.Errorf("read infrastructure failures: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var f InfrastructureFailures
		if err := rows.Scan(&f.Stage, &f.Phase, &f.Failures, &f.Repositories, &f.LastRunID, readTime(&f.LastAt)); err != nil {
			return report, fmt.Errorf("read infrastructure failures: %w", err)
		}
		report.Failures = append(report.Failures, f)
	}
	return report, rows.Err()
}

// OldestReliabilityDay is the first day the summary holds, or "" when empty.
func (s *Store) OldestReliabilityDay(ctx context.Context) (string, error) {
	var day sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT MIN(day) FROM reliability_daily`).Scan(&day); err != nil {
		return "", fmt.Errorf("read the oldest reliability day: %w", err)
	}
	return day.String, nil
}

// ClearReliability deletes summary rows of days before `before` (YYYY-MM-DD;
// empty for every day) and, when repository is set, of that repository only.
// It deletes one day at a time, so a large cleanup never holds the database
// for long, and returns how many rows it removed.
func (s *Store) ClearReliability(ctx context.Context, before, repository string) (int, error) {
	filter, args := "1=1", []any{}
	if before != "" {
		filter, args = filter+" AND day<?", append(args, before)
	}
	if repository != "" {
		filter, args = filter+" AND repository_key=?", append(args, build.NormalizeRepositoryURL(repository))
	}
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT day FROM reliability_daily WHERE `+filter+` ORDER BY day`, args...)
	if err != nil {
		return 0, fmt.Errorf("find reliability days to delete: %w", err)
	}
	var days []string
	for rows.Next() {
		var day string
		if err := rows.Scan(&day); err != nil {
			rows.Close()
			return 0, fmt.Errorf("find reliability days to delete: %w", err)
		}
		days = append(days, day)
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return 0, fmt.Errorf("find reliability days to delete: %w", err)
	}
	removed := 0
	for _, day := range days {
		result, err := s.db.ExecContext(ctx, `DELETE FROM reliability_daily WHERE day=? AND `+filter,
			append([]any{day}, args...)...)
		if err != nil {
			return removed, fmt.Errorf("delete reliability day %s: %w", day, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return removed, err
		}
		removed += int(n)
	}
	return removed, nil
}
