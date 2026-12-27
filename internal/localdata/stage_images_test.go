package localdata

import (
	"context"
	"testing"
	"time"
)

func TestStageImageIsForgottenOnlyWhileUnused(t *testing.T) {
	ctx := context.Background()
	store := openReliabilityStore(t)
	now := time.Date(2026, 12, 27, 12, 0, 0, 0, time.UTC)
	old, cutoff := now.AddDate(0, 0, -40), now.AddDate(0, 0, -30)
	record := func(at time.Time) {
		t.Helper()
		if err := store.RecordImageUse(ctx, "ci/app:1", "linux/amd64", at); err != nil {
			t.Fatal(err)
		}
	}
	record(old)
	unused, err := store.StageImagesUnusedSince(ctx, cutoff)
	if err != nil || len(unused) != 1 || unused[0] != (StageImage{"ci/app:1", "linux/amd64", old}) {
		t.Fatalf("unused = %+v, %v", unused, err)
	}
	record(now) // a build picks it up after cleanup listed it
	record(old) // and an earlier time never replaces a later one
	if forgotten, err := store.ForgetStageImage(ctx, "ci/app:1", cutoff); err != nil || forgotten {
		t.Fatalf("an image just used was forgotten (%v, %v)", forgotten, err)
	}
	if forgotten, err := store.ForgetStageImage(ctx, "ci/app:1", now.Add(time.Hour)); err != nil || !forgotten {
		t.Fatalf("an unused image was not forgotten (%v, %v)", forgotten, err)
	}
}
