package localdata

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"time"

	"app/internal/release"
)

const releaseTagColumns = `repository_url,promotion,tag,commit_sha,object_sha,status,detail,event_id,run_id,updated_at`

// ReleaseTags lists the release tags of a repository, or of all for "".
func (s *Store) ReleaseTags(ctx context.Context, repositoryURL string) ([]release.Tag, error) {
	key := ""
	if repositoryURL != "" {
		key = repositoryKey(repositoryURL)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT `+releaseTagColumns+` FROM release_tags
		WHERE ?='' OR repository_key=? ORDER BY repository_key,tag,promotion`, key, key)
	if err != nil {
		return nil, fmt.Errorf("list release tags: %w", err)
	}
	defer rows.Close()
	tags := []release.Tag{}
	for rows.Next() {
		var tag release.Tag
		var updated string
		if err := rows.Scan(&tag.RepositoryURL, &tag.Promotion, &tag.Name, &tag.Commit, &tag.Object,
			&tag.Status, &tag.Detail, &tag.EventID, &tag.RunID, &updated); err != nil {
			return nil, fmt.Errorf("read release tag: %w", err)
		}
		if tag.UpdatedAt, err = time.Parse(time.RFC3339Nano, updated); err != nil {
			return nil, fmt.Errorf("parse the time of release tag %q: %w", tag.Name, err)
		}
		tags = append(tags, tag)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate release tags: %w", err)
	}
	return tags, nil
}

type execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

func insertReleaseTag(ctx context.Context, db execer, tag release.Tag) (sql.Result, error) {
	return db.ExecContext(ctx, `INSERT INTO release_tags (repository_key,`+releaseTagColumns+`)
		VALUES (?,?,?,?,?,?,?,?,?,?,?) ON CONFLICT DO NOTHING`,
		repositoryKey(tag.RepositoryURL), tag.RepositoryURL, tag.Promotion, tag.Name, tag.Commit, tag.Object,
		tag.Status, tag.Detail, tag.EventID, tag.RunID, tag.UpdatedAt.UTC().Format(time.RFC3339Nano))
}

// SaveReleaseTag replaces a release tag that is still as it was read, or adds
// one when was is zero, and reports whether it did.
func (s *Store) SaveReleaseTag(ctx context.Context, was, tag release.Tag) (bool, error) {
	var result sql.Result
	var err error
	if was.Name == "" {
		result, err = insertReleaseTag(ctx, s.db, tag)
	} else {
		result, err = s.db.ExecContext(ctx, `UPDATE release_tags SET commit_sha=?,object_sha=?,status=?,detail=?,event_id=?,run_id=?,updated_at=?
			WHERE repository_key=? AND promotion=? AND tag=? AND status=? AND object_sha=? AND event_id=?`,
			tag.Commit, tag.Object, tag.Status, tag.Detail, tag.EventID, tag.RunID, tag.UpdatedAt.UTC().Format(time.RFC3339Nano),
			repositoryKey(was.RepositoryURL), was.Promotion, was.Name, was.Status, was.Object, was.EventID)
	}
	if err != nil {
		return false, fmt.Errorf("save release tag %q: %w", tag.Name, err)
	}
	saved, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check release tag %q: %w", tag.Name, err)
	}
	return saved == 1, nil
}

// RetryReleaseTag lets a refused or failed release tag be tried again, and
// reports whether it was one.
func (s *Store) RetryReleaseTag(ctx context.Context, repositoryURL, promotion, name string) (bool, error) {
	result, err := s.db.ExecContext(ctx, `UPDATE release_tags SET status=?,detail='',event_id='',run_id='',updated_at=?
		WHERE repository_key=? AND promotion=? AND tag=? AND status IN (?,?)`,
		release.StatusWaiting, time.Now().UTC().Format(time.RFC3339Nano),
		repositoryKey(repositoryURL), promotion, name, release.StatusRefused, release.StatusFailed)
	if err != nil {
		return false, fmt.Errorf("retry release tag %q: %w", name, err)
	}
	changed, err := result.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("check retry of release tag %q: %w", name, err)
	}
	return changed > 0, nil
}

// ReleasePatterns returns the pattern the tags of each promotion of a
// repository were last looked for with.
func (s *Store) ReleasePatterns(ctx context.Context, repositoryURL string) (map[string]string, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT promotion,pattern FROM release_patterns WHERE repository_key=?`, repositoryKey(repositoryURL))
	if err != nil {
		return nil, fmt.Errorf("list release tag patterns: %w", err)
	}
	defer rows.Close()
	patterns := map[string]string{}
	for rows.Next() {
		var promotion, pattern string
		if err := rows.Scan(&promotion, &pattern); err != nil {
			return nil, fmt.Errorf("read release tag pattern: %w", err)
		}
		patterns[promotion] = pattern
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate release tag patterns: %w", err)
	}
	return patterns, nil
}

// SetReleasePattern forgets the tags of a promotion of a repository and starts
// again from the given ones, unless the pattern is set already. "" removes it.
func (s *Store) SetReleasePattern(ctx context.Context, repositoryURL, promotion, pattern string, tags []release.Tag) error {
	key := repositoryKey(repositoryURL)
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		var current string
		err := tx.QueryRowContext(ctx, `SELECT pattern FROM release_patterns WHERE repository_key=? AND promotion=?`, key, promotion).Scan(&current)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return fmt.Errorf("read release tag pattern: %w", err)
		}
		if err == nil && current == pattern {
			return nil
		}
		for _, table := range []string{"release_patterns", "release_tags"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repository_key=? AND promotion=?`, key, promotion); err != nil {
				return fmt.Errorf("forget release tags of promotion %q: %w", promotion, err)
			}
		}
		if pattern == "" {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO release_patterns (repository_key,promotion,pattern) VALUES (?,?,?)`, key, promotion, pattern); err != nil {
			return fmt.Errorf("save release tag pattern: %w", err)
		}
		for _, tag := range tags {
			if _, err := insertReleaseTag(ctx, tx, tag); err != nil {
				return fmt.Errorf("save release tag %q: %w", tag.Name, err)
			}
		}
		return nil
	})
}

// JobOutcome returns the state of the queue job of an event, and its error.
func (s *Store) JobOutcome(ctx context.Context, eventID string) (status, lastError string, found bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT status,last_error FROM build_queue WHERE event_id=?`, eventID).Scan(&status, &lastError)
	if errors.Is(err, sql.ErrNoRows) {
		return "", "", false, nil
	}
	if err != nil {
		return "", "", false, fmt.Errorf("read queue job of event %q: %w", eventID, err)
	}
	return status, lastError, true, nil
}

// pruneReleaseTags forgets the tags of repositories that are not registered.
func pruneReleaseTags(ctx context.Context, tx *sql.Tx, registered []string) error {
	keys := make([]string, len(registered))
	for index, repositoryURL := range registered {
		keys[index] = repositoryKey(repositoryURL)
	}
	rows, err := tx.QueryContext(ctx, `SELECT DISTINCT repository_key FROM release_patterns`)
	if err != nil {
		return fmt.Errorf("list repositories with release tags: %w", err)
	}
	var gone []string
	for rows.Next() {
		var key string
		if err := rows.Scan(&key); err != nil {
			rows.Close()
			return fmt.Errorf("read repository with release tags: %w", err)
		}
		if !slices.Contains(keys, key) {
			gone = append(gone, key)
		}
	}
	if err := errors.Join(rows.Close(), rows.Err()); err != nil {
		return fmt.Errorf("list repositories with release tags: %w", err)
	}
	for _, key := range gone {
		for _, table := range []string{"release_patterns", "release_tags"} {
			if _, err := tx.ExecContext(ctx, `DELETE FROM `+table+` WHERE repository_key=?`, key); err != nil {
				return fmt.Errorf("forget release tags of %q: %w", key, err)
			}
		}
	}
	return nil
}
