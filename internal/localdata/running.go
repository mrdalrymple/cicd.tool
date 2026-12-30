package localdata

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"app/internal/activity"
)

// SaveRunning replaces what a process said it is doing. Processes that ended
// without saying so are removed on the way.
func (s *Store) SaveRunning(ctx context.Context, process string, at time.Time, running []activity.Event) error {
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		if _, err := tx.ExecContext(ctx, `DELETE FROM activity_running WHERE process=? OR seen_at_ms<?`,
			process, at.Add(-time.Hour).UnixMilli()); err != nil {
			return fmt.Errorf("remove what is no longer running: %w", err)
		}
		if len(running) == 0 {
			return nil
		}
		encoded, err := json.Marshal(running)
		if err != nil {
			return fmt.Errorf("encode what is running: %w", err)
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO activity_running (process,seen_at_ms,running_json) VALUES (?,?,?)`,
			process, at.UnixMilli(), string(encoded)); err != nil {
			return fmt.Errorf("save what is running: %w", err)
		}
		return nil
	})
}

// Running returns what all servers are doing: the builds their workers hold,
// and what else they said, such as clones.
func (s *Store) Running(ctx context.Context, now time.Time) (activity.Now, error) {
	result := activity.Now{At: now, Running: []activity.Event{}}
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_queue WHERE status='queued'`).Scan(&result.Queued); err != nil {
		return activity.Now{}, fmt.Errorf("count queued builds: %w", err)
	}
	// The job keeps its first start when another worker takes it over, so the
	// build says better since when it is running.
	rows, err := s.db.QueryContext(ctx, `SELECT q.id,q.repository_url,q.commit_sha,q.worker_id,q.trigger_source,q.promotion,q.inline,
		COALESCE(r.id,''),COALESCE(r.started_at,q.started_at)
		FROM build_queue q LEFT JOIN runs r ON r.id=(SELECT run.id FROM runs run JOIN repositories repo ON repo.id=run.repository_id
			WHERE repo.url=q.repository_url AND run.commit_sha=q.commit_sha AND run.status='running'
			ORDER BY run.started_at DESC LIMIT 1)
		WHERE q.status='running' AND q.lease_until_ms>?`, now.UnixMilli())
	if err != nil {
		return activity.Now{}, fmt.Errorf("list running builds: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		event := activity.Event{Component: activity.Worker}
		var trigger, promotion, started string
		var inline bool
		if err := rows.Scan(&event.Job, &event.Repository, &event.Commit, &event.Instance, &trigger, &promotion, &inline,
			&event.Run, &started); err != nil {
			return activity.Now{}, fmt.Errorf("read a running build: %w", err)
		}
		if event.At, err = time.Parse(time.RFC3339Nano, started); err != nil {
			return activity.Now{}, fmt.Errorf("parse the start of job %d: %w", event.Job, err)
		}
		event.Message = "Building, queued by " + trigger + "."
		if promotion != "" {
			event.Message = "Releasing (" + promotion + "), queued by " + trigger + "."
		}
		if inline {
			// The holder is "inline:<host>:<process ID>".
			event.Message = "Building from the command line."
			if parts := strings.Split(event.Instance, ":"); len(parts) == 3 {
				event.Instance = parts[1]
			}
		}
		result.Running = append(result.Running, event)
	}
	if err := rows.Err(); err != nil {
		return activity.Now{}, fmt.Errorf("list running builds: %w", err)
	}
	if err := rows.Close(); err != nil {
		return activity.Now{}, fmt.Errorf("list running builds: %w", err)
	}
	rows, err = s.db.QueryContext(ctx, `SELECT running_json FROM activity_running WHERE seen_at_ms>=?`,
		now.Add(-activity.RunningFor).UnixMilli())
	if err != nil {
		return activity.Now{}, fmt.Errorf("list what is running: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var encoded string
		if err := rows.Scan(&encoded); err != nil {
			return activity.Now{}, fmt.Errorf("read what is running: %w", err)
		}
		var running []activity.Event
		if err := json.Unmarshal([]byte(encoded), &running); err != nil {
			return activity.Now{}, fmt.Errorf("read what is running: %w", err)
		}
		result.Running = append(result.Running, running...)
	}
	if err := rows.Err(); err != nil {
		return activity.Now{}, fmt.Errorf("list what is running: %w", err)
	}
	activity.SortByAge(result.Running)
	return result, nil
}
