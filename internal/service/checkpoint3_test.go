package service

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Uakks/sis-project/internal/task"
)

type contextAnalyzerFunc func(context.Context, string) (task.Result, error)

func (contextAnalyzerFunc) Analyze(string) (task.Result, error) {
	return task.Result{}, errors.New("expected a worker to use AnalyzeContext")
}

func (analyze contextAnalyzerFunc) AnalyzeContext(ctx context.Context, password string) (task.Result, error) {
	return analyze(ctx, password)
}

func shutdownWithinTestDeadline(t *testing.T, s *Service) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := s.Shutdown(ctx); err != nil {
		t.Errorf("wait for worker termination: %v", err)
	}
}

func TestCreateAndSubmitTaskRejectsDoneContextsWithoutStoringTask(t *testing.T) {
	s := NewService(fakeAnalyzer{})
	if err := s.Start(2, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownWithinTestDeadline(t, s) })

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	expired, cancelDeadline := context.WithTimeout(context.Background(), 0)
	defer cancelDeadline()

	for _, test := range []struct {
		name string
		ctx  context.Context
		want error
	}{
		{"canceled", canceled, context.Canceled},
		{"expired", expired, context.DeadlineExceeded},
	} {
		t.Run(test.name, func(t *testing.T) {
			item, err := s.CreateAndSubmitTask(test.ctx, "Example123!")
			if item != nil || !errors.Is(err, test.want) {
				t.Fatalf("submission returned task %+v and error %v, want nil task and %v", item, err, test.want)
			}
			if _, err := s.GetTask(1); !errors.Is(err, ErrNotFound) {
				t.Fatalf("retrieval after rejected submission returned %v, want ErrNotFound", err)
			}
		})
	}

	item, err := s.CreateAndSubmitTask(context.Background(), "Example123!")
	if err != nil || item == nil || item.ID != 1 || item.Status != task.Queued {
		t.Fatalf("valid submission returned task %+v and error %v, want first task queued", item, err)
	}
}

func TestWorkerAnalysisTimeoutRecordsFailure(t *testing.T) {
	observed := make(chan error, 1)
	release := make(chan struct{})
	s := NewService(contextAnalyzerFunc(func(ctx context.Context, password string) (task.Result, error) {
		select {
		case <-ctx.Done():
			observed <- ctx.Err()
			// Even an analyzer that reports success after its deadline must fail the task.
			return task.Result{Length: len(password)}, nil
		case <-release:
			return task.Result{}, errors.New("test ended before analysis timed out")
		}
	}))
	s.analysisTimeout = 100 * time.Millisecond
	if err := s.Start(2, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownWithinTestDeadline(t, s) })
	defer close(release)

	item, err := s.CreateAndSubmitTask(context.Background(), "Example123!")
	if err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-observed:
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("analyzer context ended with %v, want deadline exceeded", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("analyzer did not observe the task deadline")
	}

	shutdownWithinTestDeadline(t, s)
	assertFailedTask(t, s, item.ID, context.DeadlineExceeded)
}

func TestGracefulShutdownClosesAdmissionsAndDrainsAcceptedWork(t *testing.T) {
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	s := NewService(contextAnalyzerFunc(func(ctx context.Context, password string) (task.Result, error) {
		entered <- struct{}{}
		select {
		case <-release:
			return task.Result{Length: len(password)}, nil
		case <-ctx.Done():
			return task.Result{}, ctx.Err()
		}
	}))
	s.analysisTimeout = time.Minute
	if err := s.Start(2, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownWithinTestDeadline(t, s) })
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})

	ids := submitTwoRunningAndOneQueued(t, s, entered)
	pending, err := s.CreateTask("Example123!")
	if err != nil {
		t.Fatal(err)
	}

	s.BeginShutdown()
	if _, err := s.CreateAndSubmitTask(context.Background(), "Example456!"); !errors.Is(err, ErrStopped) {
		t.Errorf("new submission after shutdown began returned %v, want ErrStopped", err)
	}
	if err := s.SubmitTask(pending.ID); !errors.Is(err, ErrStopped) {
		t.Errorf("pending task submission after shutdown began returned %v, want ErrStopped", err)
	}
	queued, err := s.GetTask(ids[2])
	if err != nil || queued == nil || queued.Status != task.Queued {
		t.Fatalf("buffered task after shutdown began returned %+v and %v, want queued task", queued, err)
	}

	close(release)
	shutdownWithinTestDeadline(t, s)
	for _, id := range ids {
		item, err := s.GetTask(id)
		if err != nil || item == nil || item.Status != task.Completed || item.Result == nil || item.Error != "" {
			t.Errorf("task %d after graceful shutdown returned %+v and %v, want completed result", id, item, err)
		}
	}
}

func TestShutdownDeadlineCancelsRunningAndBufferedWork(t *testing.T) {
	entered := make(chan struct{}, 3)
	release := make(chan struct{})
	observed := make(chan error, 3)
	s := NewService(contextAnalyzerFunc(func(ctx context.Context, password string) (task.Result, error) {
		entered <- struct{}{}
		select {
		case <-ctx.Done():
			observed <- ctx.Err()
			return task.Result{Length: len(password)}, nil
		case <-release:
			return task.Result{}, errors.New("test ended before analysis was canceled")
		}
	}))
	s.analysisTimeout = time.Minute
	if err := s.Start(2, 1); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { shutdownWithinTestDeadline(t, s) })
	defer close(release)

	ids := submitTwoRunningAndOneQueued(t, s, entered)
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.Shutdown(ctx); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("shutdown returned %v, want deadline exceeded", err)
	}

	shutdownWithinTestDeadline(t, s)
	for i := 0; i < 2; i++ {
		select {
		case err := <-observed:
			if !errors.Is(err, context.Canceled) {
				t.Errorf("worker context ended with %v, want canceled", err)
			}
		default:
			t.Fatal("running analyzer did not observe shutdown cancellation")
		}
	}
	for _, id := range ids {
		assertFailedTask(t, s, id, context.Canceled)
	}
}

func submitTwoRunningAndOneQueued(t *testing.T, s *Service, entered <-chan struct{}) []int {
	t.Helper()
	ids := make([]int, 0, 3)
	for i, password := range []string{"First123!", "Second123!", "Third123!"} {
		item, err := s.CreateAndSubmitTask(context.Background(), password)
		if err != nil {
			t.Fatalf("submit task %d: %v", i+1, err)
		}
		ids = append(ids, item.ID)
		if i < 2 {
			waitForEntry(t, entered)
		}
	}
	return ids
}

func assertFailedTask(t *testing.T, s *Service, id int, cause error) {
	t.Helper()
	item, err := s.GetTask(id)
	if err != nil || item == nil || item.Status != task.Failed || item.Result != nil || !strings.Contains(item.Error, cause.Error()) {
		t.Errorf("task %d returned %+v and %v, want failed task with %q", id, item, err, cause)
	}
}
