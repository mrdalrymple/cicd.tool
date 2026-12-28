package localdata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"app/internal/build"
)

const detachedColumns = `d.run_id,d.stage,d.event_id,d.platform,d.handle,d.started_at`

func scanDetached(scan func(...any) error, more ...any) (build.DetachedStage, error) {
	var stage build.DetachedStage
	var started string
	if err := scan(append([]any{&stage.RunID, &stage.Stage, &stage.EventID, &stage.Platform, &stage.Handle, &started}, more...)...); err != nil {
		return stage, err
	}
	var err error
	stage.StartedAt, err = time.Parse(time.RFC3339Nano, started)
	return stage, err
}

// SaveDetachedStage records a stage whose steps are about to run on their own.
func (s *Store) SaveDetachedStage(ctx context.Context, stage build.DetachedStage) error {
	if _, err := s.db.ExecContext(ctx, `INSERT INTO detached_stages (run_id,stage,event_id,platform,handle,started_at)
		VALUES (?,?,?,?,?,?) ON CONFLICT(run_id,stage) DO UPDATE SET event_id=excluded.event_id,
		platform=excluded.platform,handle=excluded.handle,started_at=excluded.started_at`,
		stage.RunID, stage.Stage, stage.EventID, stage.Platform, stage.Handle,
		stage.StartedAt.UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("record the container of stage %q of run %q: %w", stage.Stage, stage.RunID, err)
	}
	return nil
}

// DetachedStage returns the newest stage recorded for a queue job.
func (s *Store) DetachedStage(ctx context.Context, eventID string) (build.DetachedStage, bool, error) {
	stage, err := scanDetached(s.db.QueryRowContext(ctx, `SELECT `+detachedColumns+` FROM detached_stages d
		WHERE d.event_id=? ORDER BY julianday(d.started_at) DESC, d.rowid DESC LIMIT 1`, eventID).Scan)
	if errors.Is(err, sql.ErrNoRows) {
		return build.DetachedStage{}, false, nil
	}
	if err != nil {
		return build.DetachedStage{}, false, fmt.Errorf("find the stage left running for job %q: %w", eventID, err)
	}
	return stage, true, nil
}

// DeleteDetachedStage forgets a stage whose container is gone.
func (s *Store) DeleteDetachedStage(ctx context.Context, runID, stage string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM detached_stages WHERE run_id=? AND stage=?`, runID, stage); err != nil {
		return fmt.Errorf("forget the container of stage %q of run %q: %w", stage, runID, err)
	}
	return nil
}

// AbandonedStages returns the recorded stages whose job is no longer queued,
// running or blocked, so that no worker will come back for them. A job whose
// lease has expired is first given back to the queue, or ended if it was
// cancelled or belonged to a run command, as claiming a job does.
func (s *Store) AbandonedStages(ctx context.Context) ([]build.AbandonedStage, error) {
	if err := s.recoverExpiredLeases(ctx, time.Now().UTC()); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+detachedColumns+`,COALESCE(q.status,'')='cancelled'
		FROM detached_stages d LEFT JOIN build_queue q ON q.event_id=d.event_id
		WHERE COALESCE(q.status,'') NOT IN ('queued','running','blocked') ORDER BY d.rowid`)
	if err != nil {
		return nil, fmt.Errorf("find abandoned stages: %w", err)
	}
	defer rows.Close()
	var abandoned []build.AbandonedStage
	for rows.Next() {
		var stage build.AbandonedStage
		if stage.DetachedStage, err = scanDetached(rows.Scan, &stage.Cancelled); err != nil {
			return nil, fmt.Errorf("read abandoned stage: %w", err)
		}
		abandoned = append(abandoned, stage)
	}
	return abandoned, rows.Err()
}
