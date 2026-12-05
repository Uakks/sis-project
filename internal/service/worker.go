package service

import (
	"context"
	"fmt"

	"github.com/Uakks/sis-project/internal/task"
)

// Start creates a fixed number (at least two) of reusable worker goroutines
// and a channel that holds at most queueCapacity waiting task IDs.
func (s *Service) Start(workers, queueCapacity int) error {
	if workers < 2 {
		return fmt.Errorf("workers must be at least 2 (got %d)", workers)
	}
	if queueCapacity < 1 {
		return fmt.Errorf("queue capacity must be positive (got %d)", queueCapacity)
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return ErrStopped
	}
	if s.started {
		return ErrAlreadyStarted
	}
	if s.analyzer == nil {
		return ErrNoAnalyzer
	}

	s.queue = make(chan int, queueCapacity)
	workerContext, cancel := context.WithCancel(context.Background())
	s.cancelWorkers = cancel
	s.started = true
	s.wg.Add(workers)
	for i := 0; i < workers; i++ {
		go s.worker(workerContext)
	}
	return nil
}

// SubmitTask attempts a non-blocking enqueue. If the queue is full,
// the operation fails and the task stays Pending.
// Locking the state change and channel send together prevents duplicates
// and protects against Stop closing the channel during submission.
func (s *Service) SubmitTask(id int) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.stopped {
		return ErrStopped
	}
	if !s.started {
		return ErrNotStarted
	}

	stored, ok := s.tasks[id]
	if !ok {
		return fmt.Errorf("task %d: %w", id, ErrNotFound)
	}
	if stored.Status != task.Pending {
		return fmt.Errorf("task %d is %s: %w", id, stored.Status, ErrInvalidState)
	}
	return s.enqueue(stored)
}

// enqueue updates the state of an accepted task while the caller holds mu.
func (s *Service) enqueue(stored *task.Task) error {
	select {
	case s.queue <- stored.ID:
		stored.Status = task.Queued
		return nil
	default:
		return ErrQueueFull
	}
}

// worker stays alive until the queue is closed and all queued IDs are read.
func (s *Service) worker(ctx context.Context) {
	defer s.wg.Done()
	for id := range s.queue {
		analysisContext, cancel := context.WithTimeout(ctx, s.analysisTimeout)
		// process records any analysis error on the task before we move on.
		_ = s.process(analysisContext, id, task.Queued, false)
		cancel()
	}
}

// BeginShutdown stops admissions and lets workers drain accepted tasks.
func (s *Service) BeginShutdown() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.stopped {
		return
	}
	s.stopped = true
	if !s.started {
		close(s.workersDone)
		return
	}

	close(s.queue)
	go func() {
		s.wg.Wait()
		s.cancelWorkers()
		close(s.workersDone)
	}()
}

// Shutdown waits for workers to exit. If ctx ends first, it cancels analysis
// and returns the context error. A later call can wait for workers to finish.
func (s *Service) Shutdown(ctx context.Context) error {
	s.BeginShutdown()
	select {
	case <-s.workersDone:
		return nil
	case <-ctx.Done():
	}

	// Prefer a finished shutdown if the deadline and completion race.
	select {
	case <-s.workersDone:
		return nil
	default:
	}
	if s.cancelWorkers != nil {
		s.cancelWorkers()
	}
	return ctx.Err()
}

// Stop waits for all accepted tasks and workers, as in Checkpoint 2.
func (s *Service) Stop() {
	_ = s.Shutdown(context.Background())
}
