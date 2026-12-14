package localdata

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"testing"
)

func TestInitializeCreatesSQLiteCacheAndArtifactDirectory(t *testing.T) {
	root := t.TempDir()
	databasePath := filepath.Join(root, "data", DatabaseFile)
	artifactDir := filepath.Join(root, "artifacts")

	if err := Initialize(context.Background(), databasePath, artifactDir); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(artifactDir); err != nil || !info.IsDir() {
		t.Fatalf("artifact directory missing or invalid: info=%v err=%v", info, err)
	}
	if _, err := os.Stat(databasePath); err != nil {
		t.Fatalf("database file missing: %v", err)
	}

	db, err := sql.Open("sqlite", databasePath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var table string
	if err := db.QueryRowContext(context.Background(),
		"SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'cache_meta'",
	).Scan(&table); err != nil {
		t.Fatalf("cache_meta table not initialized: %v", err)
	}
}
