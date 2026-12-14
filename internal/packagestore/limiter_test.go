package packagestore

import (
	"context"
	"io"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestLimiterBoundsWorkAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := &Limiter{}
		var active, most atomic.Int32
		var work sync.WaitGroup
		for range 10 {
			work.Go(func() {
				release, err := limiter.Hold(context.Background(), 3)
				if err != nil {
					t.Error(err)
					return
				}
				defer release()
				now := active.Add(1)
				for seen := most.Load(); now > seen && !most.CompareAndSwap(seen, now); seen = most.Load() {
				}
				time.Sleep(time.Second)
				active.Add(-1)
			})
		}
		work.Wait()
		if most.Load() != 3 {
			t.Fatalf("most at once = %d, want 3", most.Load())
		}
	})
}

type blockedWriter struct{ unblock chan struct{} }

func (w blockedWriter) Write(data []byte) (int, error) {
	<-w.unblock
	return len(data), nil
}

func TestSlowReceiverDoesNotKeepOthersWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		limiter := &Limiter{}
		slow := blockedWriter{make(chan struct{})}
		finished := make(chan error)
		go func() {
			finished <- limiter.Stream(context.Background(), 1, slow, func(out io.Writer) error {
				_, err := out.Write(make([]byte, 2*streamChunk))
				return err
			})
		}()
		// The first is now stuck sending, so the only turn is free.
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		release, err := limiter.Hold(ctx, 1)
		if err != nil {
			t.Fatal("a slow download kept the turn:", err)
		}
		release()
		close(slow.unblock)
		if err := <-finished; err != nil {
			t.Fatal(err)
		}
	})
}

func TestGivingUpLeavesNoTurnTaken(t *testing.T) {
	limiter := &Limiter{}
	release, err := limiter.Hold(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := limiter.Hold(ctx, 1); err == nil {
		t.Fatal("got a turn while the limit was reached")
	}
	release()
	again, err := limiter.Hold(context.Background(), 1)
	if err != nil {
		t.Fatal(err)
	}
	again()
}
