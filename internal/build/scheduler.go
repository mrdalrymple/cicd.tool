package build

import (
	"context"
	"errors"
	"sync"
)

var ErrQueueFull = errors.New("build queue is full")

type TriggerFunc func(context.Context, TriggerRequest) (Run, error)

type Scheduler struct {
	trigger   TriggerFunc
	jobs      chan TriggerRequest
	stop      chan struct{}
	once      sync.Once
	mu        sync.Mutex
	running   int
	done      int
	failed    int
	cancelled int
	active    map[uint64]context.CancelFunc
	nextJob   uint64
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
		active:  make(map[uint64]context.CancelFunc),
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

func (s *Scheduler) CancelledCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.cancelled
}

func (s *Scheduler) CancelAll() {
	s.mu.Lock()
	cancels := make([]context.CancelFunc, 0, len(s.active))
	for _, cancel := range s.active {
		cancels = append(cancels, cancel)
	}
	s.mu.Unlock()
	for _, cancel := range cancels {
		cancel()
	}
}

func (s *Scheduler) worker() {
	for {
		select {
		case <-s.stop:
			return
		case request := <-s.jobs:
			s.mu.Lock()
			s.running++
			s.nextJob++
			jobID := s.nextJob
			s.mu.Unlock()
			jobContext, cancel := context.WithCancel(context.Background())
			s.mu.Lock()
			s.active[jobID] = cancel
			s.mu.Unlock()
			_, err := s.trigger(jobContext, request)
			cancel()
			s.mu.Lock()
			delete(s.active, jobID)
			s.running--
			if err != nil {
				if jobContext.Err() != nil {
					s.cancelled++
				} else {
					s.failed++
				}
			} else {
				s.done++
			}
			s.mu.Unlock()
		}
	}
}
