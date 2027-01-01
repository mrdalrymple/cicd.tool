package localdata

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"

	"app/internal/build"
	"app/internal/packagestore"
)

// SaveRunPackage records a package a run consumed, declares or published.
func (s *Store) SaveRunPackage(ctx context.Context, record build.RunPackage) error {
	_, err := s.db.ExecContext(ctx, `INSERT INTO run_packages
		(run_id,role,alias,package,selector,digest,commit_sha,repository,producer_run_id,profile)
		VALUES (?,?,?,?,?,?,?,?,?,?) ON CONFLICT(run_id,role,alias,package) DO UPDATE SET
		selector=excluded.selector,digest=excluded.digest,commit_sha=excluded.commit_sha,
		repository=excluded.repository,producer_run_id=excluded.producer_run_id,profile=excluded.profile`,
		record.RunID, record.Role, record.Alias, record.Package, record.Selector,
		record.Digest, record.Commit, record.Repository, record.ProducerRunID,
		cmp.Or(record.Profile, packagestore.ProfileNone))
	if err != nil {
		return fmt.Errorf("record package %q for run %q: %w", record.Package, record.RunID, err)
	}
	return nil
}

// RunPackages returns what a run consumed, then what it declares, then what it
// published.
func (s *Store) RunPackages(ctx context.Context, runID string) ([]build.RunPackage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id,role,alias,package,selector,digest,commit_sha,repository,producer_run_id,profile
		FROM run_packages WHERE run_id=? ORDER BY role,alias,package`, runID)
	if err != nil {
		return nil, fmt.Errorf("list packages of run %q: %w", runID, err)
	}
	defer rows.Close()
	var result []build.RunPackage
	for rows.Next() {
		var record build.RunPackage
		if err := rows.Scan(&record.RunID, &record.Role, &record.Alias, &record.Package, &record.Selector,
			&record.Digest, &record.Commit, &record.Repository, &record.ProducerRunID, &record.Profile); err != nil {
			return nil, fmt.Errorf("read package of run %q: %w", runID, err)
		}
		result = append(result, record)
	}
	return result, rows.Err()
}

// PackageConsumers returns the builds that consumed what one commit published
// under a digest in a signing profile, newest first, and how many there are.
func (s *Store) PackageConsumers(ctx context.Context, name, digest, commit, profile string, limit, offset int) ([]build.PackageConsumer, int, error) {
	const from = ` FROM run_packages p JOIN runs r ON r.id=p.run_id
		WHERE p.package=? AND p.digest=? AND p.commit_sha=? AND p.profile=? AND p.role=?`
	arguments := []any{name, digest, commit, profile, build.PackageConsumed}
	var total int
	// A build may take one package under several aliases.
	if err := s.db.QueryRowContext(ctx, `SELECT COUNT(DISTINCT p.run_id)`+from, arguments...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count consumers of package %q: %w", name, err)
	}
	rows, err := s.db.QueryContext(ctx, `SELECT r.id,r.status,MIN(p.selector),r.started_at`+from+`
		GROUP BY r.id ORDER BY r.started_at DESC LIMIT ? OFFSET ?`,
		append(arguments, limit, offset)...)
	if err != nil {
		return nil, 0, fmt.Errorf("list consumers of package %q: %w", name, err)
	}
	defer rows.Close()
	result := []build.PackageConsumer{}
	for rows.Next() {
		var consumer build.PackageConsumer
		if err := rows.Scan(&consumer.RunID, &consumer.Status, &consumer.Selector, readTime(&consumer.StartedAt)); err != nil {
			return nil, 0, fmt.Errorf("read consumer of package %q: %w", name, err)
		}
		result = append(result, consumer)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, fmt.Errorf("iterate consumers of package %q: %w", name, err)
	}
	return result, total, nil
}

// IndexPackage replaces the cached record of one package with what the package
// store holds.
func (s *Store) IndexPackage(ctx context.Context, pkg packagestore.Package) error {
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`DELETE FROM packages WHERE name=?`,
			`DELETE FROM package_entries WHERE package=?`,
			`DELETE FROM package_set_labels WHERE package=?`,
		} {
			if _, err := tx.ExecContext(ctx, statement, pkg.Name); err != nil {
				return fmt.Errorf("index package %q: %w", pkg.Name, err)
			}
		}
		return insertPackage(ctx, tx, pkg)
	})
}

// ReplacePackageIndex makes the cached packages match the package store.
func (s *Store) ReplacePackageIndex(ctx context.Context, packages []packagestore.Package) error {
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`DELETE FROM packages`, `DELETE FROM package_entries`, `DELETE FROM package_set_labels`,
		} {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("clear package index: %w", err)
			}
		}
		for _, pkg := range packages {
			if err := insertPackage(ctx, tx, pkg); err != nil {
				return err
			}
		}
		return nil
	})
}

func (s *Store) inTransaction(ctx context.Context, work func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin package index update: %w", err)
	}
	defer tx.Rollback()
	if err := work(tx); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit package index update: %w", err)
	}
	return nil
}

func insertPackage(ctx context.Context, tx *sql.Tx, pkg packagestore.Package) error {
	if _, err := tx.ExecContext(ctx, `INSERT INTO packages (name,owner) VALUES (?,?)`, pkg.Name, pkg.Owner); err != nil {
		return fmt.Errorf("index package %q: %w", pkg.Name, err)
	}
	for _, entry := range pkg.Entries {
		if _, err := tx.ExecContext(ctx, `INSERT INTO package_entries
			(package,entry,digest,commit_sha,repository,run_id,published_at,profile) VALUES (?,?,?,?,?,?,?,?)`,
			pkg.Name, entry.Name, entry.Digest, entry.Commit, entry.Repository, entry.RunID,
			storedTime(entry.PublishedAt), entry.Profile); err != nil {
			return fmt.Errorf("index package %q entry %s: %w", pkg.Name, entry.Name, err)
		}
	}
	for _, label := range pkg.Labels {
		if _, err := tx.ExecContext(ctx, `INSERT INTO package_set_labels (package,label_set,label,entry) VALUES (?,?,?,?)`,
			pkg.Name, label.Set, label.Name, label.Entry); err != nil {
			return fmt.Errorf("index label %s@%s: %w", pkg.Name, label.Name, err)
		}
	}
	return nil
}
