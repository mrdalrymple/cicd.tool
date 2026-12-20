package localdata

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"app/internal/credentials"
)

func openAuditStore(t *testing.T) *Store {
	t.Helper()
	path := filepath.Join(t.TempDir(), DatabaseFile)
	if err := Initialize(context.Background(), path, t.TempDir()); err != nil {
		t.Fatal(err)
	}
	store, err := OpenStore(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	return store
}

func record(t *testing.T, s *Store, at time.Time, name, outcome string, who string) {
	t.Helper()
	err := s.RecordCredentialEvent(context.Background(), credentials.Event{
		Time: at, Credential: name, Outcome: outcome, Consumer: credentials.Consumer{Role: who},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func count(t *testing.T, s *Store, query string, args ...any) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func TestPruneRollsUpOldResolvesAndKeepsLastUsed(t *testing.T) {
	s := openAuditStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	day := func(d int) time.Time { return now.AddDate(0, 0, -d) }
	record(t, s, day(40), "pub", credentials.OutcomeResolved, "old-a")
	record(t, s, day(40).Add(time.Hour), "pub", credentials.OutcomeResolved, "old-b")
	record(t, s, day(2), "pub", credentials.OutcomeResolved, "recent")
	record(t, s, day(100), "pub", "set", "admin")
	record(t, s, day(2), "pub", credentials.OutcomeDenied, "repo-x")

	pruned, err := s.PruneCredentialAudit(context.Background(), now, AuditRetention{ChangeDays: 365, ResolveDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Resolves != 2 || pruned.Changes != 0 {
		t.Fatalf("pruned = %+v", pruned)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM credential_events WHERE kind='resolve'`); n != 1 {
		t.Fatalf("detailed resolves left = %d, want 1", n)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM credential_events WHERE kind='change'`); n != 2 {
		t.Fatalf("change events left = %d, want both kept", n)
	}
	var resolves int
	var who string
	if err := s.db.QueryRow(`SELECT resolves, last_consumer FROM credential_usage WHERE credential='pub'`).Scan(&resolves, &who); err != nil {
		t.Fatal(err)
	}
	if resolves != 2 || !strings.Contains(who, "old-b") {
		t.Fatalf("rollup = %d resolves, last consumer %q", resolves, who)
	}
	used, err := s.CredentialLastUsed(context.Background())
	if err != nil || !used["pub"].Equal(day(2)) {
		t.Fatalf("last used = %v, %v; the detailed recent resolve should win", used, err)
	}
}

func TestPruneCapDropsOldestResolvesFirstAndKeepsTheirRollup(t *testing.T) {
	s := openAuditStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	for i := 0; i < 5; i++ {
		record(t, s, now.Add(time.Duration(i)*time.Minute), "pub", credentials.OutcomeResolved, "c"+string(rune('0'+i)))
	}
	pruned, err := s.PruneCredentialAudit(context.Background(), now.Add(time.Hour), AuditRetention{ResolveDays: 30, MaxResolveRows: 2})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Resolves != 3 {
		t.Fatalf("pruned = %+v, want 3 over the cap", pruned)
	}
	if n := count(t, s, `SELECT COUNT(*) FROM credential_events`); n != 2 {
		t.Fatalf("rows left = %d", n)
	}
	var rolled int
	_ = s.db.QueryRow(`SELECT SUM(resolves) FROM credential_usage`).Scan(&rolled)
	if rolled != 3 {
		t.Fatalf("rolled up %d resolves, want 3", rolled)
	}
}

func TestPruneDeletesOldChangesAndRollupsButNeverWhenRetentionIsNever(t *testing.T) {
	s := openAuditStore(t)
	now := time.Date(2026, 12, 20, 12, 0, 0, 0, time.UTC)
	record(t, s, now.AddDate(-2, 0, 0), "pub", "set", "admin")
	record(t, s, now.AddDate(-2, 0, 0), "pub", credentials.OutcomeResolved, "old")
	if _, err := s.PruneCredentialAudit(context.Background(), now, AuditRetention{ResolveDays: 30}); err != nil {
		t.Fatal(err)
	}
	if count(t, s, `SELECT COUNT(*) FROM credential_events WHERE kind='change'`) != 1 {
		t.Fatal("change event deleted although change retention is never")
	}
	if count(t, s, `SELECT COUNT(*) FROM credential_usage`) != 1 {
		t.Fatal("rollup missing")
	}
	pruned, err := s.PruneCredentialAudit(context.Background(), now, AuditRetention{ChangeDays: 365, ResolveDays: 30})
	if err != nil {
		t.Fatal(err)
	}
	if pruned.Changes != 1 || pruned.UsageRollups != 1 {
		t.Fatalf("pruned = %+v", pruned)
	}
}

func TestRecordedEventsCarryNoValue(t *testing.T) {
	s := openAuditStore(t)
	err := s.RecordCredentialEvent(context.Background(), credentials.Event{
		Credential: "pub", Outcome: credentials.OutcomeDenied, Detail: "not in allowed list",
		Consumer: credentials.Consumer{Repo: "r", Pipeline: "p", Stage: "s", RunID: "run1"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var consumer string
	_ = s.db.QueryRow(`SELECT consumer FROM credential_events`).Scan(&consumer)
	if !strings.Contains(consumer, "stage s") || !strings.Contains(consumer, "run run1") {
		t.Fatalf("consumer = %q", consumer)
	}
}
