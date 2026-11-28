package build

import (
	"context"
	"errors"
	"sync"
)

var ErrQueueFull = errors.New("build queue is full")

type TriggerFunc func(context.Context, TriggerRequest) (Run, error)

type Scheduler struct {
	trigger TriggerFunc
	jobs    chan TriggerRequest
	stop    chan struct{}
	once    sync.Once
	mu      sync.Mutex
	running int
	done    int
	failed  int
}

func NewScheduler(trigger TriggerFunc, concurrency, queueSize int) *Scheduler {
	if concurrency < 1 {
		concurrency = 1
	}
	if queueSize < 1 {
		queueSize = 1
	}
	s := &Scheduler{
		trigger: trigger,
		jobs:    make(chan TriggerRequest, queueSize),
		stop:    make(chan struct{}),
	}
	for i := 0; i < concurrency; i++ {
		go s.worker()
	}
	return s
}

func (s *Scheduler) Enqueue(ctx context.Context, request TriggerRequest) error {
	select {
	case s.jobs <- request:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	default:
		return ErrQueueFull
	}
}

// TriggerRequest implements a provider-neutral asynchronous trigger adapter.
// The build service assigns a run identity when the queued request executes.
func (s *Scheduler) TriggerRequest(ctx context.Context, request TriggerRequest) (Run, error) {
	if err := s.Enqueue(ctx, request); err != nil {
		return Run{}, err
	}
	return Run{Status: "queued", Trigger: request.Trigger}, nil
}

func (s *Scheduler) Close() {
	s.once.Do(func() { close(s.stop) })
}

func (s *Scheduler) Stats() (running, queued, completed, failed int) {
	s.mu.Lock()
	running = s.running
	completed = s.done
	failed = s.failed
	s.mu.Unlock()
	return running, len(s.jobs), completed, failed
}

func (s *Scheduler) worker() {
	for {
		select {
		case <-s.stop:
			return
		case request := <-s.jobs:
			s.mu.Lock()
			s.running++
			s.mu.Unlock()
			_, err := s.trigger(context.Background(), request)
			s.mu.Lock()
			s.running--
			if err != nil {
				s.failed++
			} else {
				s.done++
			}
			s.mu.Unlock()
		}
	}
}
