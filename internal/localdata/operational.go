package localdata

import (
	"context"
	"fmt"
	"time"
)

// OperationalRetention says how long the small operational tables are kept,
// in days; 0 keeps that table forever.
type OperationalRetention struct {
	// EventsDays keeps control-repo update events.
	EventsDays int
	// WorkerDays keeps the health row of a worker that has not checked in,
	// and of a component that has not been checked.
	WorkerDays int
	// QueueDays keeps finished queue jobs and webhook delivery IDs.
	QueueDays int
}

// OperationalPruned counts the rows PruneOperational deleted.
type OperationalPruned struct {
	Events, Workers, Components, QueueJobs, Deliveries int
}

// PruneOperational deletes operational rows past their retention as of now.
// Jobs still queued, running or blocked are never deleted.
func (s *Store) PruneOperational(ctx context.Context, now time.Time, retention OperationalRetention) (OperationalPruned, error) {
	var pruned OperationalPruned
	for _, step := range []struct {
		days  int
		query string
		count *int
		what  string
	}{
		{retention.EventsDays, `DELETE FROM events WHERE occurred_at < ?`, &pruned.Events, "control-repo events"},
		{retention.WorkerDays, `DELETE FROM worker_health WHERE last_seen_at < ?`, &pruned.Workers, "worker health"},
		{retention.WorkerDays, `DELETE FROM component_health WHERE checked_at < ?`, &pruned.Components, "component health"},
		{retention.QueueDays, `DELETE FROM build_queue WHERE status IN ('succeeded','failed','cancelled')
			AND finished_at <> '' AND finished_at < ?`, &pruned.QueueJobs, "finished queue jobs"},
		{retention.QueueDays, `DELETE FROM webhook_deliveries WHERE received_at < ?`, &pruned.Deliveries, "webhook deliveries"},
	} {
		if step.days <= 0 {
			continue
		}
		cutoff := now.UTC().AddDate(0, 0, -step.days).Format(time.RFC3339Nano)
		result, err := s.db.ExecContext(ctx, step.query, cutoff)
		if err != nil {
			return pruned, fmt.Errorf("prune %s: %w", step.what, err)
		}
		n, err := result.RowsAffected()
		if err != nil {
			return pruned, fmt.Errorf("prune %s: %w", step.what, err)
		}
		*step.count = int(n)
	}
	return pruned, nil
}
