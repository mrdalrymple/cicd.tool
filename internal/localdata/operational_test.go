package localdata

import (
	"context"
	"testing"
	"time"
)

func TestPruneOperationalKeepsRecentRowsAndActiveJobs(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	now := time.Date(2026, 12, 26, 12, 0, 0, 0, time.UTC)
	at := func(days int) string { return now.AddDate(0, 0, -days).Format(time.RFC3339Nano) }
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO events (kind,message,current_sha,updated_sha,occurred_at) VALUES ('sync','old','','',?)`, []any{at(100)}},
		{`INSERT INTO events (kind,message,current_sha,updated_sha,occurred_at) VALUES ('sync','new','','',?)`, []any{at(10)}},
		{`INSERT INTO worker_health (worker_id,status,detail,last_seen_at) VALUES ('pod-a-1','ready','',?)`, []any{at(8)}},
		{`INSERT INTO worker_health (worker_id,status,detail,last_seen_at) VALUES ('pod-b-1','ready','',?)`, []any{at(0)}},
		{`INSERT INTO webhook_deliveries (id,received_at) VALUES ('d1',?)`, []any{at(31)}},
		{`INSERT INTO build_queue (event_id,repository_url,ref,commit_sha,event_type,trigger_source,retry,status,created_at,finished_at)
			VALUES ('e1','u','main','c','push','poll',0,'succeeded',?,?)`, []any{at(40), at(40)}},
		{`INSERT INTO build_queue (event_id,repository_url,ref,commit_sha,event_type,trigger_source,retry,status,created_at)
			VALUES ('e2','u','main','c2','push','poll',0,'blocked',?)`, []any{at(40)}},
	} {
		if _, err := store.db.ExecContext(ctx, statement.query, statement.args...); err != nil {
			t.Fatal(err)
		}
	}
	pruned, err := store.PruneOperational(ctx, now, OperationalRetention{EventsDays: 90, WorkerDays: 7, QueueDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if pruned != (OperationalPruned{Events: 1, Workers: 1, QueueJobs: 1, Deliveries: 1}) {
		t.Fatalf("pruned = %+v, want one of each", pruned)
	}
	var left int
	if err := store.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM build_queue WHERE status='blocked'`).Scan(&left); err != nil || left != 1 {
		t.Fatalf("blocked jobs left = %d, %v; an active job must never be pruned", left, err)
	}
	if again, err := store.PruneOperational(ctx, now, OperationalRetention{}); err != nil || again != (OperationalPruned{}) {
		t.Fatalf("zero retention pruned %+v, %v; want nothing", again, err)
	}
}
