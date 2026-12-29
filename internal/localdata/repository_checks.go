package localdata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"app/internal/build"
)

// checkTime has a fixed width, so that times sort as text.
const checkTime = "2006-01-02T15:04:05.000000000Z"

// RegisterRepositories makes the given repositories the registered ones. It
// adds the new ones without their branches, which their first check finds, and
// forgets the ones that are gone.
func (s *Store) RegisterRepositories(ctx context.Context, repositories []build.Repository) error {
	urls := make([]string, len(repositories))
	for index, repository := range repositories {
		urls[index] = repository.URL
	}
	if err := s.PruneRepositories(ctx, urls); err != nil {
		return err
	}
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		for _, repository := range repositories {
			if _, err := tx.ExecContext(ctx, `INSERT INTO repositories (id,url,full_name,branches_json,updated_at)
				VALUES (?,?,?,'[]',?) ON CONFLICT DO NOTHING`,
				repository.ID, repository.URL, repository.FullName, repository.UpdatedAt.UTC().Format(time.RFC3339Nano)); err != nil {
				return fmt.Errorf("register repository %q: %w", repository.URL, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO repository_checks (url,checked_at) VALUES (?,'')
				ON CONFLICT DO NOTHING`, repository.URL); err != nil {
				return fmt.Errorf("register repository %q for checks: %w", repository.URL, err)
			}
		}
		return nil
	})
}

// NextRepositoryCheck returns the registered repository that was checked the
// longest ago, when that was (zero for never), and how many there are. The URL
// is empty when there are none.
func (s *Store) NextRepositoryCheck(ctx context.Context) (url string, checkedAt time.Time, count int, err error) {
	var checked string
	err = s.db.QueryRowContext(ctx, `SELECT url,checked_at,(SELECT COUNT(*) FROM repository_checks)
		FROM repository_checks ORDER BY checked_at,url LIMIT 1`).Scan(&url, &checked, &count)
	if errors.Is(err, sql.ErrNoRows) {
		return "", time.Time{}, 0, nil
	}
	if err != nil {
		return "", time.Time{}, 0, fmt.Errorf("find the next repository to check: %w", err)
	}
	if checked != "" {
		if checkedAt, err = time.Parse(checkTime, checked); err != nil {
			return "", time.Time{}, 0, fmt.Errorf("parse the last check of %q: %w", url, err)
		}
	}
	return url, checkedAt, count, nil
}

// ClaimRepositoryCheck records that a repository is checked now, and reports
// whether it was still last checked at the given time. Of several servers, only
// one gets to check it.
func (s *Store) ClaimRepositoryCheck(ctx context.Context, url string, last, now time.Time) (bool, error) {
	was := ""
	if !last.IsZero() {
		was = last.UTC().Format(checkTime)
	}
	result, err := s.db.ExecContext(ctx, `UPDATE repository_checks SET checked_at=? WHERE url=? AND checked_at=?`,
		now.UTC().Format(checkTime), url, was)
	if err != nil {
		return false, fmt.Errorf("claim the check of %q: %w", url, err)
	}
	claimed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("claim the check of %q: %w", url, err)
	}
	return claimed == 1, nil
}

// CheckRepositorySoon puts a repository first in line for a check.
func (s *Store) CheckRepositorySoon(ctx context.Context, url string) error {
	if _, err := s.db.ExecContext(ctx, `UPDATE repository_checks SET checked_at='' WHERE url=?`, url); err != nil {
		return fmt.Errorf("ask for a check of %q: %w", url, err)
	}
	return nil
}

// PushQueued reports whether a push of a commit to a ref was queued before, by
// a webhook or a check, whatever became of the build.
func (s *Store) PushQueued(ctx context.Context, repositoryURL, ref, commit string) (bool, error) {
	var queued bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM build_queue
		WHERE repository_key=? AND commit_sha=? AND ref=? AND event_type='push')`,
		repositoryKey(repositoryURL), commit, ref).Scan(&queued); err != nil {
		return false, fmt.Errorf("look for an earlier push of %q to %q: %w", commit, ref, err)
	}
	return queued, nil
}

// RegisteredURL returns the URL a repository is registered with, which may be
// written in another way than the given one, or "" when it is not registered.
func (s *Store) RegisteredURL(ctx context.Context, repositoryURL string) (string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT url FROM repository_checks`)
	if err != nil {
		return "", fmt.Errorf("list registered repositories: %w", err)
	}
	defer rows.Close()
	key := repositoryKey(repositoryURL)
	for rows.Next() {
		var url string
		if err := rows.Scan(&url); err != nil {
			return "", fmt.Errorf("read registered repository: %w", err)
		}
		if repositoryKey(url) == key {
			return url, nil
		}
	}
	return "", rows.Err()
}
