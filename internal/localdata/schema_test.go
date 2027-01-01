package localdata

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"testing/fstest"
)

func openRaw(t *testing.T, path string) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return db
}

func readTestMigrations(t *testing.T, files map[string]string) []migration {
	t.Helper()
	system := fstest.MapFS{}
	for name, content := range files {
		system["migrations/"+name] = &fstest.MapFile{Data: []byte(content)}
	}
	migrations, err := readMigrations(system)
	if err != nil {
		t.Fatal(err)
	}
	return migrations
}

func TestMigrationsAreAppliedOnceAndOnlyToADatabaseTheyMade(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t, filepath.Join(t.TempDir(), DatabaseFile))
	apply := func(files map[string]string) error {
		t.Helper()
		return migrate(ctx, db, readTestMigrations(t, files))
	}
	const one, two = "CREATE TABLE one (id TEXT);\nCREATE TABLE other (id TEXT);", "ALTER TABLE one ADD COLUMN name TEXT"
	// Applying them again would fail, as the table and the column exist.
	for range 2 {
		if err := apply(map[string]string{"0001_one.sql": one}); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if err := apply(map[string]string{"0001_one.sql": one, "0002_two.sql": two}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := db.Exec(`INSERT INTO one (id,name) VALUES ('a','b')`); err != nil {
		t.Fatal(err)
	}
	if err := apply(map[string]string{"0001_one.sql": "-- A comment.\r\n  CREATE TABLE one (id TEXT); -- Another.\r\nCREATE TABLE other (id TEXT);", "0002_two.sql": two}); err != nil {
		t.Errorf("comments and line endings changed: %v", err)
	}
	for what, files := range map[string]map[string]string{
		"a changed baseline": {"0001_one.sql": "CREATE TABLE one (id TEXT, name TEXT)", "0002_two.sql": two},
		"squashed":           {"0001_one.sql": one + two},
		"an older version":   {"0001_one.sql": one},
	} {
		if err := apply(files); !errors.Is(err, ErrSchemaMismatch) {
			t.Errorf("%s: %v, want a schema mismatch", what, err)
		}
	}
}

func TestAFailedMigrationLeavesNothingBehind(t *testing.T) {
	ctx := context.Background()
	db := openRaw(t, filepath.Join(t.TempDir(), DatabaseFile))
	if err := migrate(ctx, db, readTestMigrations(t, map[string]string{
		"0001_one.sql": "CREATE TABLE one (id TEXT)", "0002_two.sql": "CREATE TABLE two (id TEXT); nonsense",
	})); err == nil {
		t.Fatal("a migration with an error was applied")
	}
	if err := migrate(ctx, db, readTestMigrations(t, map[string]string{"0001_one.sql": "CREATE TABLE one (id TEXT)"})); err != nil {
		t.Fatalf("after a failed migration: %v", err)
	}
}

func TestOpenStoreRefusesADatabaseWithoutMigrations(t *testing.T) {
	path := filepath.Join(t.TempDir(), DatabaseFile)
	db := openRaw(t, path)
	if _, err := db.Exec(`CREATE TABLE runs (id TEXT PRIMARY KEY)`); err != nil {
		t.Fatal(err)
	}
	if store, err := OpenStore(context.Background(), path); !errors.Is(err, ErrSchemaMismatch) {
		if err == nil {
			store.Close()
		}
		t.Fatalf("opening a database of an earlier version: %v, want a schema mismatch", err)
	}
}

func TestProcessesThatStartTogetherMakeOneSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), DatabaseFile)
	var group sync.WaitGroup
	for range 8 {
		group.Go(func() {
			store, err := OpenStore(context.Background(), path)
			if err != nil {
				t.Error(err)
				return
			}
			store.Close()
		})
	}
	group.Wait()
}
