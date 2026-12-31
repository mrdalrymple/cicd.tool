package localdata

import (
	"context"
	"encoding/json"
	"fmt"

	"app/internal/build"
)

var _ build.LiveLogStore = (*Store)(nil)

// SaveLiveLogs adds output of running phases, and drops what is no longer to be
// kept of them. It only appends, so its cost does not grow with a log's length.
// Output of a stage that has ended is ignored: its whole output is saved, and a
// server that lost the stage to another one may only notice later.
func (s *Store) SaveLiveLogs(ctx context.Context, chunks []build.LiveLogChunk) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin saving live output: %w", err)
	}
	defer tx.Rollback()
	for _, chunk := range chunks {
		if _, err := tx.ExecContext(ctx, `INSERT INTO live_logs (run_id,stage,phase,seq,output) SELECT ?,?,?,?,?
			WHERE EXISTS (SELECT 1 FROM stage_runs WHERE run_id=? AND name=? AND status='running')
			ON CONFLICT(run_id,stage,phase,seq) DO NOTHING`,
			chunk.RunID, chunk.Stage, chunk.Phase, chunk.Seq, chunk.Text, chunk.RunID, chunk.Stage); err != nil {
			return fmt.Errorf("save live output of stage %q of run %q: %w", chunk.Stage, chunk.RunID, err)
		}
		if chunk.KeepFrom <= 1 {
			continue
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM live_logs WHERE run_id=? AND stage=? AND phase=? AND seq<?`,
			chunk.RunID, chunk.Stage, chunk.Phase, chunk.KeepFrom); err != nil {
			return fmt.Errorf("drop old live output of stage %q of run %q: %w", chunk.Stage, chunk.RunID, err)
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit live output: %w", err)
	}
	return nil
}

// StageLogs returns a stage's collected output by phase name, with what a phase
// that is running, or was when its server stopped, has written so far. The
// boolean is false when the run has no such stage.
func (s *Store) StageLogs(ctx context.Context, runID, name string) (map[string]string, bool, error) {
	logs, _, found, err := s.StageLogsNow(ctx, runID, name)
	return logs, found, err
}

// StageLogsNow is StageLogs, and also returns the number of the last chunk of
// live output it has of each phase, to go on from with LiveLogAfter.
func (s *Store) StageLogsNow(ctx context.Context, runID, name string) (map[string]string, map[string]int, bool, error) {
	fail := func(err error) (map[string]string, map[string]int, bool, error) {
		return nil, nil, false, fmt.Errorf("read logs for stage %q of run %q: %w", name, runID, err)
	}
	// One statement, so that a stage saved meanwhile is seen before or after,
	// not in between. The stage's own row comes first.
	rows, err := s.db.QueryContext(ctx, `SELECT '' AS phase, 0 AS seq, logs_json AS output FROM stage_runs WHERE run_id=? AND name=?
		UNION ALL SELECT phase, seq, output FROM live_logs WHERE run_id=? AND stage=?
		ORDER BY 1,2`, runID, name, runID, name)
	if err != nil {
		return fail(err)
	}
	defer rows.Close()
	logs, found := map[string]string(nil), false
	live := map[string][]build.LiveLogChunk{}
	for rows.Next() {
		var chunk build.LiveLogChunk
		if err := rows.Scan(&chunk.Phase, &chunk.Seq, &chunk.Text); err != nil {
			return fail(err)
		}
		if chunk.Phase != "" {
			live[chunk.Phase] = append(live[chunk.Phase], chunk)
			continue
		}
		found = true
		if err := json.Unmarshal([]byte(chunk.Text), &logs); err != nil {
			return fail(err)
		}
	}
	if err := rows.Err(); err != nil {
		return fail(err)
	}
	if !found {
		return nil, nil, false, nil
	}
	if logs == nil {
		logs = map[string]string{}
	}
	last := make(map[string]int, len(live))
	for phase, chunks := range live {
		var text string
		text, last[phase] = build.JoinLiveLog(chunks, 0)
		logs[phase] = build.AppendLog(logs[phase], text)
	}
	return logs, last, true, nil
}

// LiveLogAfter returns what a running phase has written since the given chunk,
// and the number of the last one. There is nothing once the stage is saved.
func (s *Store) LiveLogAfter(ctx context.Context, runID, stage, phase string, after int) (string, int, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT seq, output FROM live_logs
		WHERE run_id=? AND stage=? AND phase=? AND seq>? ORDER BY seq`, runID, stage, phase, after)
	if err != nil {
		return "", after, fmt.Errorf("read live output of stage %q of run %q: %w", stage, runID, err)
	}
	defer rows.Close()
	var chunks []build.LiveLogChunk
	for rows.Next() {
		var chunk build.LiveLogChunk
		if err := rows.Scan(&chunk.Seq, &chunk.Text); err != nil {
			return "", after, fmt.Errorf("read live output of stage %q of run %q: %w", stage, runID, err)
		}
		chunks = append(chunks, chunk)
	}
	if err := rows.Err(); err != nil {
		return "", after, fmt.Errorf("read live output of stage %q of run %q: %w", stage, runID, err)
	}
	text, last := build.JoinLiveLog(chunks, after)
	return text, last, nil
}
