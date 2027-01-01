package localdata

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"strings"
	"time"
)

// The migrations build the schema, applied once each in the order of their
// names. Until the first release there is no upgrade to support, so change
// 0001_baseline.sql itself, or fold later files into it. A database that was
// made from other files than these is then refused, and has to be deleted.
//
//go:embed migrations/*.sql
var migrationFiles embed.FS

// ErrSchemaMismatch is returned for a database whose tables these migrations
// did not make, and so cannot bring up to date.
var ErrSchemaMismatch = errors.New("the database was made by another version, which this one cannot upgrade")

type migration struct {
	name, statements, checksum string
}

func readMigrations(files fs.FS) ([]migration, error) {
	names, err := fs.Glob(files, "migrations/*.sql") // in the order of their names
	if err != nil {
		return nil, fmt.Errorf("list database migrations: %w", err)
	}
	migrations := make([]migration, len(names))
	for index, name := range names {
		content, err := fs.ReadFile(files, name)
		if err != nil {
			return nil, fmt.Errorf("read database migration %q: %w", name, err)
		}
		migrations[index] = migration{name: strings.TrimPrefix(name, "migrations/"),
			statements: string(content), checksum: checksum(string(content))}
	}
	return migrations, nil
}

// checksum identifies what statements do: comments, indentation and line
// endings may change without making databases unusable.
func checksum(statements string) string {
	hash := sha256.New()
	for line := range strings.Lines(statements) {
		line, _, _ = strings.Cut(line, "--")
		if line = strings.TrimSpace(line); line != "" {
			fmt.Fprintln(hash, line)
		}
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// migrate applies the migrations a database does not have yet.
func migrate(ctx context.Context, db *sql.DB, migrations []migration) (returnErr error) {
	// One connection, because the transaction is not the sql package's own:
	// that would take the write lock too late to keep two processes that start
	// together from both finding an empty database.
	conn, err := db.Conn(ctx)
	if err != nil {
		return fmt.Errorf("connect to migrate the database: %w", err)
	}
	defer conn.Close()
	if pending, err := pendingMigrations(ctx, conn, migrations); err != nil || len(pending) == 0 {
		return err
	}
	if _, err := conn.ExecContext(ctx, `BEGIN IMMEDIATE`); err != nil {
		return fmt.Errorf("begin database migration: %w", err)
	}
	defer func() {
		if returnErr != nil {
			if _, err := conn.ExecContext(context.WithoutCancel(ctx), `ROLLBACK`); err != nil {
				returnErr = errors.Join(returnErr, fmt.Errorf("roll back database migration: %w", err))
			}
		}
	}()
	pending, err := pendingMigrations(ctx, conn, migrations)
	if err != nil {
		return err
	}
	if _, err := conn.ExecContext(ctx, `CREATE TABLE IF NOT EXISTS schema_migrations (
		name TEXT PRIMARY KEY, checksum TEXT NOT NULL, applied_at BIGINT NOT NULL
	)`); err != nil {
		return fmt.Errorf("create the list of database migrations: %w", err)
	}
	for _, migration := range pending {
		if _, err := conn.ExecContext(ctx, migration.statements); err != nil {
			return fmt.Errorf("apply database migration %q: %w", migration.name, err)
		}
		if _, err := conn.ExecContext(ctx, `INSERT INTO schema_migrations (name,checksum,applied_at) VALUES (?,?,?)`,
			migration.name, migration.checksum, time.Now().UnixMilli()); err != nil {
			return fmt.Errorf("record database migration %q: %w", migration.name, err)
		}
	}
	if _, err := conn.ExecContext(ctx, `COMMIT`); err != nil {
		return fmt.Errorf("commit database migration: %w", err)
	}
	return nil
}

// pendingMigrations returns the migrations to apply. What was applied before
// must be the first of them, unchanged.
func pendingMigrations(ctx context.Context, conn *sql.Conn, migrations []migration) ([]migration, error) {
	var tables, recorded int
	if err := conn.QueryRowContext(ctx, `SELECT COUNT(*),COUNT(CASE WHEN name='schema_migrations' THEN 1 END)
		FROM sqlite_master WHERE type='table' AND name NOT LIKE 'sqlite_%'`).Scan(&tables, &recorded); err != nil {
		return nil, fmt.Errorf("look for database tables: %w", err)
	}
	if tables == 0 {
		return migrations, nil
	}
	if recorded == 0 {
		return nil, ErrSchemaMismatch
	}
	rows, err := conn.QueryContext(ctx, `SELECT name,checksum FROM schema_migrations ORDER BY name`)
	if err != nil {
		return nil, fmt.Errorf("list applied database migrations: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var name, sum string
		if err := rows.Scan(&name, &sum); err != nil {
			return nil, fmt.Errorf("read applied database migration: %w", err)
		}
		if len(migrations) == 0 || migrations[0].name != name || migrations[0].checksum != sum {
			return nil, ErrSchemaMismatch
		}
		migrations = migrations[1:]
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("list applied database migrations: %w", err)
	}
	return migrations, nil
}
