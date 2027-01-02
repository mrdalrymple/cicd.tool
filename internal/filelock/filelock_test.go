package filelock

import (
	"path/filepath"
	"testing"
)

func TestOnlyOneHasALock(t *testing.T) {
	path := filepath.Join(t.TempDir(), "locks", "one")
	unlock, locked, err := Try(path)
	if err != nil || !locked {
		t.Fatalf("first: %v, %v", locked, err)
	}
	if _, locked, err := Try(path); err != nil || locked {
		t.Fatalf("second: %v, %v; want it to be taken", locked, err)
	}
	unlock()
	unlock, locked, err = Try(path)
	if err != nil || !locked {
		t.Fatalf("after unlocking: %v, %v", locked, err)
	}
	unlock()
}
