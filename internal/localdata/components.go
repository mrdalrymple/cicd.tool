package localdata

import (
	"context"
	"fmt"
	"time"

	"app/internal/build"
)

// SaveComponentHealth records a check, in place of the reporter's last one.
func (s *Store) SaveComponentHealth(ctx context.Context, item build.ComponentHealth) error {
	checked, lastOnline := item.CheckedAt.UTC().Format(time.RFC3339Nano), ""
	if item.State == build.ComponentOnline {
		lastOnline = checked
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO component_health
		(name,reporter,label,state,summary,detail,url,version,version_url,checked_at,last_online_at,stale_after_ms)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)
		ON CONFLICT(name,reporter) DO UPDATE SET label=excluded.label,state=excluded.state,
		summary=excluded.summary,detail=excluded.detail,url=excluded.url,version=excluded.version,
		version_url=excluded.version_url,checked_at=excluded.checked_at,
		last_online_at=CASE WHEN excluded.last_online_at='' THEN last_online_at ELSE excluded.last_online_at END,
		stale_after_ms=excluded.stale_after_ms`,
		item.Name, item.Reporter, item.Label, item.State, item.Summary, item.Detail, item.URL,
		item.Version, item.VersionURL, checked, lastOnline, item.StaleAfter.Milliseconds())
	if err != nil {
		return fmt.Errorf("save health of component %q: %w", item.Name, err)
	}
	return nil
}

// RemoveComponentHealth forgets what a reporter that is stopping has checked.
func (s *Store) RemoveComponentHealth(ctx context.Context, reporter string) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM component_health WHERE reporter=?`, reporter); err != nil {
		return fmt.Errorf("remove component health of %q: %w", reporter, err)
	}
	return nil
}

// ComponentHealth returns the current state of each component that was checked.
// Checks that are too old only count when a component has no newer one, and then
// its state is unknown: containers that are gone leave their checks behind.
func (s *Store) ComponentHealth(ctx context.Context, now time.Time) ([]build.ComponentHealth, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT name,reporter,label,state,summary,detail,url,version,version_url,
		checked_at,last_online_at,stale_after_ms FROM component_health ORDER BY julianday(checked_at) DESC,reporter`)
	if err != nil {
		return nil, fmt.Errorf("read component health: %w", err)
	}
	defer rows.Close()
	current := make(map[string][]build.ComponentHealth)
	for rows.Next() {
		var item build.ComponentHealth
		var checked, lastOnline string
		var staleMS int64
		if err := rows.Scan(&item.Name, &item.Reporter, &item.Label, &item.State, &item.Summary, &item.Detail, &item.URL,
			&item.Version, &item.VersionURL, &checked, &lastOnline, &staleMS); err != nil {
			return nil, fmt.Errorf("read component health: %w", err)
		}
		if item.CheckedAt, err = time.Parse(time.RFC3339Nano, checked); err != nil {
			return nil, fmt.Errorf("parse check time of component %q: %w", item.Name, err)
		}
		if lastOnline != "" {
			if item.LastOnlineAt, err = time.Parse(time.RFC3339Nano, lastOnline); err != nil {
				return nil, fmt.Errorf("parse last online time of component %q: %w", item.Name, err)
			}
		}
		item.StaleAfter = time.Duration(staleMS) * time.Millisecond
		if item.StaleAfter > 0 && now.Sub(item.CheckedAt) > item.StaleAfter {
			// Newest first, so anything already listed is a better answer.
			if len(current[item.Name]) > 0 {
				continue
			}
			item.State = build.ComponentUnknown
		} else if len(current[item.Name]) > 0 && current[item.Name][0].State == build.ComponentUnknown {
			current[item.Name] = nil
		}
		current[item.Name] = append(current[item.Name], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate component health: %w", err)
	}
	result := make([]build.ComponentHealth, 0, len(build.Components))
	for _, name := range build.Components {
		result = append(result, current[name]...)
	}
	return result, nil
}

// componentOverview is ComponentHealth with the workers summed up, and a row for
// the control repo even before its first check.
func (s *Store) componentOverview(ctx context.Context, workers []build.WorkerHealth) ([]build.ComponentHealth, error) {
	checked, err := s.ComponentHealth(ctx, time.Now())
	if err != nil {
		return nil, err
	}
	result := make([]build.ComponentHealth, 0, len(checked)+2)
	if len(checked) == 0 || checked[0].Name != build.ComponentControlRepo {
		result = append(result, build.ComponentHealth{Name: build.ComponentControlRepo, Label: "Control repository",
			State: build.ComponentUnknown, Summary: "Not configured, or not checked yet"})
	} else {
		result, checked = append(result, checked[0]), checked[1:]
	}
	result = append(result, build.WorkersComponent(workers))
	return append(result, checked...), nil
}
