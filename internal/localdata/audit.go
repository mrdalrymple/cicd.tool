package localdata

import (
	"context"
	"fmt"
	"time"

	"app/internal/credentials"
)

// Audit event kinds. Changes are rare and security-relevant (set, delete,
// denials, failures); routine resolves are frequent and are pruned sooner.
const (
	AuditChange  = "change"
	AuditResolve = "resolve"
)

// Operations the CLI records beyond what the resolver reports.
const (
	OutcomeSet     = "set"
	OutcomeDeleted = "deleted"
)

// AuditRetention says how long audit data is kept. A zero field keeps that
// kind without limit; the config layer only produces zero for an explicit "never".
type AuditRetention struct {
	ChangeDays     int
	ResolveDays    int
	MaxResolveRows int
}

// AuditPruned counts what a prune removed.
type AuditPruned struct {
	Changes      int // change events deleted
	Resolves     int // detailed resolves rolled up and deleted
	UsageRollups int // daily rollup rows deleted
}

// RecordCredentialEvent stores one audit event. It stores no value, and the
// detail is written by the resolver or CLI, never from a credential.
func (s *Store) RecordCredentialEvent(ctx context.Context, event credentials.Event) error {
	kind := AuditChange
	if event.Outcome == credentials.OutcomeResolved {
		kind = AuditResolve
	}
	when := event.Time
	if when.IsZero() {
		when = time.Now()
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO credential_events(kind, occurred_at, credential, consumer, outcome, detail) VALUES (?,?,?,?,?,?)`,
		kind, storedTime(when), event.Credential, event.Consumer.String(), event.Outcome, event.Detail)
	if err != nil {
		return fmt.Errorf("record credential event: %w", err)
	}
	return nil
}

// CredentialRecorder adapts the store to credentials.Recorder. The resolver's
// interface cannot return an error, so a failure is reported to OnError and
// never swallowed silently.
type CredentialRecorder struct {
	Store   *Store
	OnError func(error)
}

func (r CredentialRecorder) Record(event credentials.Event) {
	if err := r.Store.RecordCredentialEvent(context.Background(), event); err != nil && r.OnError != nil {
		r.OnError(err)
	}
}

// CredentialLastUsed returns when each credential was last resolved
// successfully, from detailed events and rollups together.
func (s *Store) CredentialLastUsed(ctx context.Context) (map[string]time.Time, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT credential, MAX(at) FROM (
			SELECT credential, occurred_at AS at FROM credential_events WHERE kind = ?
			UNION ALL SELECT credential, last_used_at AS at FROM credential_usage
		) AS used GROUP BY credential`, AuditResolve)
	if err != nil {
		return nil, fmt.Errorf("read credential usage: %w", err)
	}
	defer rows.Close()
	used := map[string]time.Time{}
	for rows.Next() {
		var name string
		var at time.Time
		if err := rows.Scan(&name, readTime(&at)); err != nil {
			return nil, err
		}
		used[name] = at
	}
	return used, rows.Err()
}

// PruneCredentialAudit applies retention as of now. Detailed resolves older
// than ResolveDays, or beyond MaxResolveRows (oldest first), are first rolled
// up into one row per credential per day (count, last consumer, last use) and
// then deleted. Change events and rollups older than ChangeDays are deleted.
// It never touches stored credential values.
func (s *Store) PruneCredentialAudit(ctx context.Context, now time.Time, retention AuditRetention) (AuditPruned, error) {
	var pruned AuditPruned
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return pruned, fmt.Errorf("begin audit prune: %w", err)
	}
	defer tx.Rollback()

	rollUp := func(where string, args ...any) (int, error) {
		rows, err := tx.QueryContext(ctx,
			`SELECT occurred_at, credential, consumer FROM credential_events WHERE kind = ? AND (`+where+`) ORDER BY id`,
			append([]any{AuditResolve}, args...)...)
		if err != nil {
			return 0, err
		}
		type usage struct {
			count   int
			lastAt  time.Time
			lastWho string
		}
		groups := map[[2]string]*usage{}
		total := 0
		for rows.Next() {
			var at time.Time
			var name, who string
			if err := rows.Scan(readTime(&at), &name, &who); err != nil {
				rows.Close()
				return 0, err
			}
			key := [2]string{at.Format(time.DateOnly), name}
			g := groups[key]
			if g == nil {
				g = &usage{}
				groups[key] = g
			}
			g.count++
			if !at.Before(g.lastAt) {
				g.lastAt, g.lastWho = at, who
			}
			total++
		}
		if err := rows.Close(); err != nil {
			return 0, err
		}
		if err := rows.Err(); err != nil {
			return 0, err
		}
		for key, g := range groups {
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO credential_usage(day, credential, resolves, last_consumer, last_used_at) VALUES (?,?,?,?,?)
				ON CONFLICT(day, credential) DO UPDATE SET
					resolves = credential_usage.resolves + excluded.resolves,
					last_consumer = CASE WHEN excluded.last_used_at >= credential_usage.last_used_at
						THEN excluded.last_consumer ELSE credential_usage.last_consumer END,
					last_used_at = CASE WHEN excluded.last_used_at >= credential_usage.last_used_at
						THEN excluded.last_used_at ELSE credential_usage.last_used_at END`,
				key[0], key[1], g.count, g.lastWho, storedTime(g.lastAt)); err != nil {
				return 0, err
			}
		}
		if _, err := tx.ExecContext(ctx, `DELETE FROM credential_events WHERE kind = ? AND (`+where+`)`,
			append([]any{AuditResolve}, args...)...); err != nil {
			return 0, err
		}
		return total, nil
	}

	if retention.ResolveDays > 0 {
		cutoff := storedTime(now.UTC().AddDate(0, 0, -retention.ResolveDays))
		n, err := rollUp(`occurred_at < ?`, cutoff)
		if err != nil {
			return pruned, fmt.Errorf("prune old credential resolves: %w", err)
		}
		pruned.Resolves += n
	}
	if retention.MaxResolveRows > 0 {
		var boundary int64
		err := tx.QueryRowContext(ctx,
			`SELECT COALESCE((SELECT id FROM credential_events WHERE kind = ? ORDER BY id DESC LIMIT 1 OFFSET ?), 0)`,
			AuditResolve, retention.MaxResolveRows).Scan(&boundary)
		if err != nil {
			return pruned, fmt.Errorf("find credential resolve row cap: %w", err)
		}
		if boundary > 0 {
			n, err := rollUp(`id <= ?`, boundary)
			if err != nil {
				return pruned, fmt.Errorf("cap credential resolves: %w", err)
			}
			pruned.Resolves += n
		}
	}
	if retention.ChangeDays > 0 {
		cutoff := now.UTC().AddDate(0, 0, -retention.ChangeDays)
		result, err := tx.ExecContext(ctx, `DELETE FROM credential_events WHERE kind = ? AND occurred_at < ?`,
			AuditChange, storedTime(cutoff))
		if err != nil {
			return pruned, fmt.Errorf("prune credential change events: %w", err)
		}
		n, _ := result.RowsAffected()
		pruned.Changes = int(n)
		result, err = tx.ExecContext(ctx, `DELETE FROM credential_usage WHERE day < ?`, cutoff.Format(time.DateOnly))
		if err != nil {
			return pruned, fmt.Errorf("prune credential usage rollups: %w", err)
		}
		n, _ = result.RowsAffected()
		pruned.UsageRollups = int(n)
	}
	if err := tx.Commit(); err != nil {
		return AuditPruned{}, fmt.Errorf("commit audit prune: %w", err)
	}
	return pruned, nil
}

// CredentialEvent is a stored audit event.
type CredentialEvent struct {
	Kind       string
	OccurredAt time.Time
	Credential string
	Consumer   string
	Outcome    string
	Detail     string
}

// CredentialEvents returns the newest detailed events first, at most limit.
func (s *Store) CredentialEvents(ctx context.Context, limit int) ([]CredentialEvent, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT kind, occurred_at, credential, consumer, outcome, detail FROM credential_events ORDER BY id DESC LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("read credential events: %w", err)
	}
	defer rows.Close()
	var events []CredentialEvent
	for rows.Next() {
		var e CredentialEvent
		if err := rows.Scan(&e.Kind, readTime(&e.OccurredAt), &e.Credential, &e.Consumer, &e.Outcome, &e.Detail); err != nil {
			return nil, err
		}
		events = append(events, e)
	}
	return events, rows.Err()
}
