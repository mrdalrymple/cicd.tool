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
			problem := 0
			if event.Problem {
				problem = 1
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO activity
				(occurred_at,component,instance,problem,repository_url,repository_key,commit_sha,previous_sha,job_id,run_id,message)
				VALUES (?,?,?,?,?,?,?,?,?,?,?)`,
				storedTime(event.At), event.Component, event.Instance, problem, event.Repository, key,
				event.Commit, event.Previous, event.Job, event.Run, event.Message); err != nil {
				return fmt.Errorf("save activity: %w", err)
			}
		}
		return nil
	})
}

// likeLiteral makes text match only itself in a LIKE ... ESCAPE '!'.
var likeLiteral = strings.NewReplacer("!", "!!", "%", "!%", "_", "!_")

// Activity returns the events a query selects.
func (s *Store) Activity(ctx context.Context, query activity.Query) (activity.Page, error) {
	page := activity.Page{Events: []activity.Event{}}
	// The newest ID, read first: an event added meanwhile is left for the next
	// query instead of being skipped by it.
	if err := s.db.QueryRowContext(ctx, `SELECT COALESCE(MAX(id),0) FROM activity`).Scan(&page.Next); err != nil {
		return activity.Page{}, fmt.Errorf("find the newest activity: %w", err)
	}
	// The events the caller has seen may have been removed since.
	page.Next = max(page.Next, query.After)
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
		restrict(`lower(repository_key) LIKE ? ESCAPE '!'`, "%"+likeLiteral.Replace(
			strings.ToLower(strings.TrimSuffix(query.Repository, ".git")))+"%")
	}
	if query.Problems {
		restrict("problem=1")
	}
	order := "DESC"
	if forward {
		order = "ASC"
	}
	arguments = append(arguments, query.Limit+1)
	rows, err := s.db.QueryContext(ctx, `SELECT id,occurred_at,component,instance,problem,repository_url,
		commit_sha,previous_sha,job_id,run_id,message
		FROM activity WHERE `+strings.Join(where, " AND ")+` ORDER BY id `+order+` LIMIT ?`, arguments...)
	if err != nil {
		return activity.Page{}, fmt.Errorf("list activity: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var event activity.Event
		if err := rows.Scan(&event.ID, readTime(&event.At), &event.Component, &event.Instance, &event.Problem, &event.Repository,
			&event.Commit, &event.Previous, &event.Job, &event.Run, &event.Message); err != nil {
			return activity.Page{}, fmt.Errorf("read activity: %w", err)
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
	result, err := s.db.ExecContext(ctx, `DELETE FROM activity WHERE occurred_at<?`, storedTime(cutoff))
	if err != nil {
		return 0, fmt.Errorf("prune activity: %w", err)
	}
	removed, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("prune activity: %w", err)
	}
	return int(removed), nil
}
