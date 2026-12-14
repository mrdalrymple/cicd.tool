package localdata

import (
	"context"
	"database/sql"
	"fmt"
	"time"

	"app/internal/build"
	"app/internal/packagestore"
)

// SaveRunPackage records a package a run consumed or published.
func (s *Store) SaveRunPackage(ctx context.Context, record build.RunPackage) error {
	_, err := s.db.ExecContext(ctx, `INSERT OR REPLACE INTO run_packages
		(run_id,role,alias,package,selector,digest,commit_sha,repository,producer_run_id)
		VALUES (?,?,?,?,?,?,?,?,?)`,
		record.RunID, record.Role, record.Alias, record.Package, record.Selector,
		record.Digest, record.Commit, record.Repository, record.ProducerRunID)
	if err != nil {
		return fmt.Errorf("record package %q for run %q: %w", record.Package, record.RunID, err)
	}
	return nil
}

// RunPackages returns what a run consumed, then what it published.
func (s *Store) RunPackages(ctx context.Context, runID string) ([]build.RunPackage, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT run_id,role,alias,package,selector,digest,commit_sha,repository,producer_run_id
		FROM run_packages WHERE run_id=? ORDER BY role,alias,package`, runID)
	if err != nil {
		return nil, fmt.Errorf("list packages of run %q: %w", runID, err)
	}
	defer rows.Close()
	var result []build.RunPackage
	for rows.Next() {
		var record build.RunPackage
		if err := rows.Scan(&record.RunID, &record.Role, &record.Alias, &record.Package, &record.Selector,
			&record.Digest, &record.Commit, &record.Repository, &record.ProducerRunID); err != nil {
			return nil, fmt.Errorf("read package of run %q: %w", runID, err)
		}
		result = append(result, record)
	}
	return result, rows.Err()
}

// IndexPackage replaces the cached record of one package with what the package
// store holds.
func (s *Store) IndexPackage(ctx context.Context, pkg packagestore.Package) error {
	return s.inTransaction(ctx, func(tx *sql.Tx) error {
		for _, statement := range []string{
			`DELETE FROM packages WHERE name=?`,
			`DELETE FROM package_entries WHERE package=?`,
			`DELETE FROM package_labels WHERE package=?`,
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
			`DELETE FROM packages`, `DELETE FROM package_entries`, `DELETE FROM package_labels`,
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
			(package,entry,digest,commit_sha,repository,run_id,published_at) VALUES (?,?,?,?,?,?,?)`,
			pkg.Name, entry.Name, entry.Digest, entry.Commit, entry.Repository, entry.RunID,
			entry.PublishedAt.UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("index package %q entry %s: %w", pkg.Name, entry.Name, err)
		}
	}
	for label, entry := range pkg.Labels {
		if _, err := tx.ExecContext(ctx, `INSERT INTO package_labels (package,label,entry) VALUES (?,?,?)`,
			pkg.Name, label, entry); err != nil {
			return fmt.Errorf("index label %s@%s: %w", pkg.Name, label, err)
		}
	}
	return nil
}
