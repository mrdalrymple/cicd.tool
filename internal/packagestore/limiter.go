package packagestore

import (
	"bufio"
	"context"
	"io"
	"runtime"
	"slices"
	"sync"
)

// streamChunk is how much is compressed between turns, when sending a zip.
const streamChunk = 256 << 10

// DefaultConversions is how many conversions run at once when the control repo
// does not say: a quarter of the processors, to leave the rest for other work.
// GOMAXPROCS, unlike NumCPU, respects a container's CPU limit.
func DefaultConversions() int { return max(1, runtime.GOMAXPROCS(0)/4) }

// Limiter bounds how many conversions compress at the same time. Each uses
// about one core. Those waiting take turns in the order they asked. The limit
// is given with each request, so a changed setting applies without a restart.
// A nil Limiter bounds nothing.
type Limiter struct {
	mu      sync.Mutex
	limit   int
	active  int
	waiting []chan struct{}
}

// admit starts waiting work while there is room. The caller holds mu.
func (l *Limiter) admit() {
	for len(l.waiting) > 0 && l.active < l.limit {
		close(l.waiting[0])
		l.waiting = l.waiting[1:]
		l.active++
	}
}

// Hold waits for a turn and returns how to end it.
func (l *Limiter) Hold(ctx context.Context, limit int) (release func(), err error) {
	if l == nil {
		return func() {}, nil
	}
	if limit < 1 {
		limit = DefaultConversions()
	}
	turn := make(chan struct{})
	l.mu.Lock()
	l.limit = limit
	l.waiting = append(l.waiting, turn)
	l.admit()
	l.mu.Unlock()

	release = sync.OnceFunc(func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		l.active--
		l.admit()
	})
	select {
	case <-turn:
		return release, nil
	case <-ctx.Done():
	}
	l.mu.Lock()
	index := slices.Index(l.waiting, turn)
	if index >= 0 {
		l.waiting = slices.Delete(l.waiting, index, index+1)
	}
	l.mu.Unlock()
	// Admitted just as the caller gave up.
	if index < 0 {
		release()
	}
	return nil, ctx.Err()
}

// Stream runs work that writes its result to a receiver of unknown speed. It
// holds a turn only while work computes, not while the receiver is written to,
// so slow receivers do not keep others waiting.
func (l *Limiter) Stream(ctx context.Context, limit int, out io.Writer, work func(io.Writer) error) error {
	release, err := l.Hold(ctx, limit)
	if err != nil {
		return err
	}
	turns := &turnWriter{ctx: ctx, limiter: l, limit: limit, out: out, release: release}
	defer func() { turns.release() }()
	buffered := bufio.NewWriterSize(turns, streamChunk)
	if err := work(buffered); err != nil {
		return err
	}
	return buffered.Flush()
}

// turnWriter gives up the turn for as long as a write takes.
type turnWriter struct {
	ctx     context.Context
	limiter *Limiter
	limit   int
	out     io.Writer
	release func()
}

func (w *turnWriter) Write(data []byte) (int, error) {
	w.release()
	written, err := w.out.Write(data)
	if err != nil {
		return written, err
	}
	release, err := w.limiter.Hold(w.ctx, w.limit)
	if err != nil {
		return written, err
	}
	w.release = release
	return written, nil
}
