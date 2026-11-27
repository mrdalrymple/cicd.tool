package localdata

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"

	_ "modernc.org/sqlite"
)

func Initialize(ctx context.Context, databasePath, artifactDir string) (returnErr error) {
	if err := os.MkdirAll(artifactDir, 0o700); err != nil {
		return fmt.Errorf("create artifact directory %q: %w", artifactDir, err)
	}
	if err := os.MkdirAll(filepath.Dir(databasePath), 0o700); err != nil {
		return fmt.Errorf("create database directory: %w", err)
	}

	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		return fmt.Errorf("open SQLite database %q: %w", databasePath, err)
	}
	defer func() {
		if err := db.Close(); err != nil && returnErr == nil {
			returnErr = fmt.Errorf("close SQLite database: %w", err)
		}
	}()
	if err := db.PingContext(ctx); err != nil {
		return fmt.Errorf("connect to SQLite database %q: %w", databasePath, err)
	}
	if _, err := db.ExecContext(ctx, `
		CREATE TABLE IF NOT EXISTS cache_meta (
			key TEXT PRIMARY KEY,
			value TEXT NOT NULL
		)
	`); err != nil {
		return fmt.Errorf("initialize SQLite cache schema: %w", err)
	}
	return nil
}
