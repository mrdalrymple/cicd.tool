package localdata

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"time"

	"app/internal/activity"
)

// SaveActivity adds events to the activity log.
func (s *Store) SaveActivity(ctx context.Context, events []activity.Event) error {
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		for _, event := range events {
			key := ""
			if event.Repository != "" {
				key = repositoryKey(event.Repository)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO activity
				(occurred_at,component,instance,problem,repository_url,repository_key,commit_sha,job_id,run_id,message)
				VALUES (?,?,?,?,?,?,?,?,?,?)`,
				event.At.UTC().Format(checkTime), event.Component, event.Instance, event.Problem, event.Repository, key,
				event.Commit, event.Job, event.Run, event.Message); err != nil {
				return fmt.Errorf("save activity: %w", err)
			}
		}
		return nil
	})
}

// Activity returns the events a query selects.
func (s *Store) Activity(ctx context.Context, query activity.Query) (activity.Page, error) {
	page := activity.Page{Events: []activity.Event{}}
	// The newest ID ever given, read first: an event added meanwhile is left
	// for the next query instead of being skipped by it.
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE((SELECT seq FROM sqlite_sequence WHERE name='activity'),0)`).
		Scan(&page.Next); err != nil {
		return activity.Page{}, fmt.Errorf("find the newest activity: %w", err)
	}
	where, arguments := []string{"id<=?"}, []any{page.Next}
	restrict := func(condition string, values ...any) {
		where, arguments = append(where, condition), append(arguments, values...)
	}
	forward := query.After > 0
	if forward {
		restrict("id>?", query.After)
	}
	if query.Before > 0 {
		restrict("id<?", query.Before)
	}
	if query.Component != "" {
		restrict("component=?", query.Component)
	}
	if query.Instance != "" {
		restrict("instance=?", query.Instance)
	}
	if query.Repository != "" {
		restrict("instr(lower(repository_key),lower(?))>0", strings.TrimSuffix(query.Repository, ".git"))
	}
	if query.Problems {
		restrict("problem=1")
	}
	order := "DESC"
	if forward {
		order = "ASC"
	}
	arguments = append(arguments, query.Limit+1)
	// The control repo may write the URL in another way than the event does.
	rows, err := s.db.QueryContext(ctx, `SELECT id,occurred_at,component,instance,problem,repository_url,
		CASE WHEN repository_url='' THEN '' ELSE COALESCE((SELECT r.id FROM repositories r
			WHERE r.url IN (repository_url,repository_key,repository_key||'.git') LIMIT 1),'') END,
		commit_sha,job_id,run_id,message
		FROM activity WHERE `+strings.Join(where, " AND ")+` ORDER BY id `+order+` LIMIT ?`, arguments...)
	if err != nil {
		return activity.Page{}, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var event activity.Event
		var at string
		if err := rows.Scan(&event.ID, &at, &event.Component, &event.Instance, &event.Problem, &event.Repository,
			&event.RepositoryID, &event.Commit, &event.Job, &event.Run, &event.Message); err != nil {
			return activity.Page{}, fmt.Errorf("read activity: %w", err)
		}
		if event.At, err = time.Parse(checkTime, at); err != nil {
			return activity.Page{}, fmt.Errorf("parse the time of activity %d: %w", event.ID, err)
		}
		page.Events = append(page.Events, event)
	}
	if err := rows.Err(); err != nil {
		return activity.Page{}, fmt.Errorf("list activity: %w", err)
	}
	if page.More = len(page.Events) > query.Limit; page.More {
		page.Events = page.Events[:query.Limit]
	}
	if !forward {
		slices.Reverse(page.Events)
	} else if page.More {
		page.Next = page.Events[len(page.Events)-1].ID
	}
	if query.After > 0 || query.Before > 0 {
		return page, nil
	}
	for column, into := range map[string]*[]string{"component": &page.Components, "instance": &page.Instances} {
		if *into, err = s.activityValues(ctx, column); err != nil {
			return activity.Page{}, err
		}
	}
	return page, nil
}

func (s *Store) activityValues(ctx context.Context, column string) ([]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT DISTINCT `+column+` FROM activity ORDER BY 1`)
	if err != nil {
		return nil, fmt.Errorf("list activity by %s: %w", column, err)
	}
	defer rows.Close()
	var values []string
	for rows.Next() {
		var value string
		if err := rows.Scan(&value); err != nil {
			return nil, fmt.Errorf("list activity by %s: %w", column, err)
		}
		values = append(values, value)
	}
	return values, rows.Err()
}

// PruneActivity deletes events from before the cutoff and returns how many.
func (s *Store) PruneActivity(ctx context.Context, cutoff time.Time) (int, error) {
	result, err := s.db.ExecContext(ctx, `DELETE FROM activity WHERE occurred_at<?`, cutoff.UTC().Format(checkTime))
	if err != nil {
		return 0, fmt.Errorf("prune activity: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune activity: %w", err)
	}
	return int(removed), nil
}
