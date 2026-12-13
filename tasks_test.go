package tasks

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testInterval     = 25 * time.Millisecond
	testStartDelay   = 75 * time.Millisecond
	testTimeout      = 2 * time.Second
	testNoRunTimeout = 150 * time.Millisecond
)

func TestAddValidation(t *testing.T) {
	tests := []struct {
		name     string
		task     *Task
		add      func(*Scheduler, *Task) (string, error)
		wantID   string
		wantErr  error
		lookupID string
	}{
		{
			name:    "Add nil task",
			add:     addTask,
			wantErr: ErrNilTask,
		},
		{
			name:     "AddWithID nil task",
			add:      addTaskWithID("nil-task"),
			wantID:   "nil-task",
			wantErr:  ErrNilTask,
			lookupID: "nil-task",
		},
		{
			name: "missing callback",
			task: &Task{
				Interval: time.Minute,
				ErrFunc:  func(_ error) {},
			},
			add:     addTask,
			wantErr: ErrMissingTaskFunc,
		},
		{
			name: "missing interval",
			task: &Task{
				TaskFunc: func() error { return nil },
				ErrFunc:  func(_ error) {},
			},
			add:     addTask,
			wantErr: ErrInvalidInterval,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := newTestScheduler(t)

			id, err := tc.add(scheduler, tc.task)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if id != tc.wantID {
				t.Fatalf("expected ID %q, got %q", tc.wantID, id)
			}

			lookupID := tc.lookupID
			if lookupID == "" {
				lookupID = id
			}
			if _, lookupErr := scheduler.Lookup(lookupID); !errors.Is(lookupErr, ErrTaskNotFound) {
				t.Fatalf("expected ErrTaskNotFound for lookup %q, got %v", lookupID, lookupErr)
			}
		})
	}
}

func TestAddAcceptsValidTaskShapes(t *testing.T) {
	tests := []struct {
		name string
		task *Task
		add  func(*Scheduler, *Task) (string, error)
	}{
		{
			name: "TaskFunc",
			task: validTask(),
			add:  addTask,
		},
		{
			name: "TaskFunc with custom ID",
			task: validTask(),
			add:  addTaskWithID("custom-task"),
		},
		{
			name: "ErrFunc",
			task: &Task{
				Interval: testInterval,
				TaskFunc: func() error { return nil },
				ErrFunc:  func(_ error) {},
			},
			add: addTask,
		},
		{
			name: "TaskContext",
			task: &Task{
				Interval:    testInterval,
				TaskFunc:    func() error { return nil },
				ErrFunc:     func(_ error) {},
				TaskContext: TaskContext{Context: context.Background()},
			},
			add: addTask,
		},
		{
			name: "FuncWithTaskContext with context",
			task: &Task{
				Interval:               testInterval,
				FuncWithTaskContext:    func(_ TaskContext) error { return nil },
				ErrFuncWithTaskContext: func(_ TaskContext, _ error) {},
				TaskContext:            TaskContext{Context: context.Background()},
			},
			add: addTask,
		},
		{
			name: "FuncWithTaskContext without context",
			task: &Task{
				Interval:               testInterval,
				FuncWithTaskContext:    func(_ TaskContext) error { return nil },
				ErrFuncWithTaskContext: func(_ TaskContext, _ error) {},
			},
			add: addTask,
		},
		{
			name: "future StartAfter",
			task: &Task{
				Interval:   testInterval,
				TaskFunc:   func() error { return nil },
				StartAfter: time.Now().Add(testInterval),
			},
			add: addTask,
		},
		{
			name: "past StartAfter",
			task: &Task{
				Interval:   testInterval,
				TaskFunc:   func() error { return nil },
				StartAfter: time.Now().Add(-time.Minute),
			},
			add: addTask,
		},
		{
			name: "RunOnce",
			task: &Task{
				Interval: testInterval,
				TaskFunc: func() error { return nil },
				RunOnce:  true,
			},
			add: addTask,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := newTestScheduler(t)

			id, err := tc.add(scheduler, tc.task)
			if err != nil {
				t.Fatalf("expected add to succeed, got %v", err)
			}
			t.Cleanup(func() { scheduler.Del(id) })

			if _, err := scheduler.Lookup(id); err != nil {
				t.Fatalf("expected task %q to be found, got %v", id, err)
			}
			if tasks := scheduler.Tasks(); len(tasks) != 1 {
				t.Fatalf("expected one scheduled task, got %d", len(tasks))
			}
		})
	}
}

func TestAddWithIDRejectsDuplicateID(t *testing.T) {
	scheduler := newTestScheduler(t)
	id := mustAddTask(t, scheduler, validTask())

	err := scheduler.AddWithID(id, validTask())
	if !errors.Is(err, ErrIDInUse) {
		t.Fatalf("expected ErrIDInUse, got %v", err)
	}
	if _, err := scheduler.Lookup(id); err != nil {
		t.Fatalf("expected original task to remain scheduled, got %v", err)
	}
}

func TestTaskExecution(t *testing.T) {
	for _, tc := range []struct {
		name         string
		withContext  bool
		returnsError bool
	}{
		{"TaskFunc success", false, false},
		{"TaskFunc error", false, true},
		{"FuncWithTaskContext success", true, false},
		{"FuncWithTaskContext error", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			scheduler := newTestScheduler(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			const id = "execution"
			wantErr := errors.New("task failed")
			called := make(chan TaskContext, 1)
			handled := make(chan struct {
				ctx TaskContext
				err error
			}, 1)
			invoke := func(taskCtx TaskContext) error {
				select {
				case called <- taskCtx:
				default:
				}
				cancel()
				if tc.returnsError {
					return wantErr
				}
				return nil
			}
			handle := func(taskCtx TaskContext, err error) {
				select {
				case handled <- struct {
					ctx TaskContext
					err error
				}{taskCtx, err}:
				default:
				}
			}
			task := &Task{Interval: testInterval, RunOnce: true, TaskContext: TaskContext{Context: ctx}}
			if tc.withContext {
				task.FuncWithTaskContext = invoke
				task.ErrFuncWithTaskContext = handle
			} else {
				task.TaskFunc = func() error { return invoke(TaskContext{}) }
				task.ErrFunc = func(err error) { handle(TaskContext{}, err) }
			}
			if err := scheduler.AddWithID(id, task); err != nil {
				t.Fatal(err)
			}
			// RunOnce deletion follows both callbacks, so all observations are final.
			eventually(t, testTimeout, func() bool {
				_, err := scheduler.Lookup(id)
				return errors.Is(err, ErrTaskNotFound)
			}, "task execution lifecycle did not finish")
			select {
			case got := <-called:
				if tc.withContext && (got.Context != ctx || got.ID() != id) {
					t.Fatalf("callback context = %+v, want original context and ID %q", got, id)
				}
			default:
				t.Fatal("task callback did not run")
			}
			select {
			case got := <-handled:
				if !tc.returnsError || got.err != wantErr {
					t.Fatalf("error callback received %v, returnsError=%t", got.err, tc.returnsError)
				}
				if tc.withContext && (got.ctx.Context != ctx || got.ctx.ID() != id || got.ctx.Context.Err() != context.Canceled) {
					t.Fatalf("error callback did not receive canceled original context and ID %q", id)
				}
			default:
				if tc.returnsError {
					t.Fatal("error callback did not run")
				}
			}
		})
	}
}

func TestDuplicateIDDoesNotMutateCallerTask(t *testing.T) {
	scheduler := newTestScheduler(t)
	const id = "duplicate-id"

	if err := scheduler.AddWithID(id, validTask()); err != nil {
		t.Fatalf("expected initial add to succeed, got %v", err)
	}

	task := &Task{
		Interval:    time.Minute,
		TaskFunc:    func() error { return nil },
		TaskContext: TaskContext{Context: context.Background()},
	}

	err := scheduler.AddWithID(id, task)
	if !errors.Is(err, ErrIDInUse) {
		t.Fatalf("expected ErrIDInUse, got %v", err)
	}

	assertTaskHasNoRuntimeState(t, task)
}

func TestLookupReturnsReusableTaskDefinition(t *testing.T) {
	scheduler := newTestScheduler(t)
	const sourceID = "source-task"
	const targetID = "target-task"

	if err := scheduler.AddWithID(sourceID, validTask()); err != nil {
		t.Fatalf("expected source add to succeed, got %v", err)
	}

	sourceTask, err := scheduler.Lookup(sourceID)
	if err != nil {
		t.Fatalf("expected source lookup to succeed, got %v", err)
	}
	assertTaskHasNoRuntimeState(t, sourceTask)

	if err := scheduler.AddWithID(targetID, sourceTask); err != nil {
		t.Fatalf("expected lookup task to be reusable, got %v", err)
	}
}

func TestLookupMissingTaskReturnsErrTaskNotFound(t *testing.T) {
	scheduler := newTestScheduler(t)
	const missingID = "missing-task"

	_, err := scheduler.Lookup(missingID)
	if !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound, got %v", err)
	}
	if !strings.Contains(err.Error(), missingID) {
		t.Errorf("expected error message to contain task ID %q, got %q", missingID, err.Error())
	}
}

func TestAddWithIDRejectsEmptyID(t *testing.T) {
	scheduler := newTestScheduler(t)

	err := scheduler.AddWithID("", validTask())
	if !errors.Is(err, ErrInvalidID) {
		t.Fatalf("expected ErrInvalidID, got %v", err)
	}
	if tasks := scheduler.Tasks(); len(tasks) != 0 {
		t.Fatalf("expected no scheduled tasks, got %d", len(tasks))
	}
	if _, err := scheduler.Lookup(""); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected Lookup(\"\") to return ErrTaskNotFound, got %v", err)
	}
}

func TestDelUnknownIDIsNoOp(t *testing.T) {
	scheduler := newTestScheduler(t)

	// Add a real task so we can confirm Del on an unrelated ID leaves it untouched.
	keptID := mustAddTask(t, scheduler, validTask())

	// Deleting an ID that was never added must not panic and must not affect other tasks.
	scheduler.Del("never-added-id")

	if _, err := scheduler.Lookup(keptID); err != nil {
		t.Fatalf("expected unrelated task to remain scheduled, got %v", err)
	}
	if tasks := scheduler.Tasks(); len(tasks) != 1 {
		t.Fatalf("expected 1 scheduled task, got %d", len(tasks))
	}
}

func TestDelIsIdempotent(t *testing.T) {
	scheduler := newTestScheduler(t)

	id, err := scheduler.Add(validTask())
	if err != nil {
		t.Fatalf("expected add to succeed, got %v", err)
	}

	scheduler.Del(id)
	if _, err := scheduler.Lookup(id); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound after first Del, got %v", err)
	}

	// Calling Del again on an already-deleted ID must be safe and not panic.
	scheduler.Del(id)
	if _, err := scheduler.Lookup(id); !errors.Is(err, ErrTaskNotFound) {
		t.Fatalf("expected ErrTaskNotFound after second Del, got %v", err)
	}
}

func TestScheduler(t *testing.T) {
	for _, withContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("recurring context=%t", withContext), func(t *testing.T) {
			scheduler := newTestScheduler(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			ran := make(chan TaskContext, 6)
			signal := func(taskCtx TaskContext) {
				select {
				case ran <- taskCtx:
				default:
				}
			}
			task := &Task{Interval: testInterval}
			if withContext {
				task.TaskContext.Context = ctx
				task.FuncWithTaskContext = func(TaskContext) error {
					cancel()
					return errors.New("recurring error")
				}
				task.ErrFuncWithTaskContext = func(taskCtx TaskContext, _ error) { signal(taskCtx) }
			} else {
				task.TaskFunc = func() error { signal(TaskContext{}); return nil }
			}
			id := mustAddTask(t, scheduler, task)
			for i := 0; i < 6; i++ {
				select {
				case got := <-ran:
					if withContext && (got.Context != ctx || got.ID() != id || got.Context.Err() != context.Canceled) {
						t.Fatalf("run %d did not preserve canceled user context and task ID", i+1)
					}
				case <-time.After(testTimeout):
					t.Fatalf("received %d of 6 recurring executions", i)
				}
			}
		})
	}

	t.Run("StartAfter starts the interval schedule", func(t *testing.T) {
		scheduler := newTestScheduler(t)
		startAfter := time.Now().Add(testStartDelay)
		ran := make(chan time.Time, 1)
		mustAddTask(t, scheduler, &Task{
			Interval: testInterval, StartAfter: startAfter, RunOnce: true,
			TaskFunc: func() error { ran <- time.Now(); return nil },
		})
		select {
		case at := <-ran:
			if earliest := startAfter.Add(testInterval); at.Before(earliest) {
				t.Fatalf("task ran at %s, before StartAfter plus interval %s", at, earliest)
			}
		case <-time.After(testTimeout):
			t.Fatal("delayed task did not execute")
		}
	})
}

func TestSchedulerDoesntRun(t *testing.T) {
	// Create a base scheduler to use
	scheduler := New()
	defer scheduler.Stop()

	t.Run("Verify Cancelling a StartAfter works as expected", func(t *testing.T) {
		// Channel for orchestrating when the task ran
		doneCh := make(chan struct{}, 1)

		// Create a Start time
		sa := time.Now().Add(testStartDelay)

		// Setup A task
		id, err := scheduler.Add(&Task{
			Interval:   testInterval,
			StartAfter: sa,
			TaskFunc: func() error {
				doneCh <- struct{}{}
				return nil
			},
			ErrFunc: func(_ error) {},
		})
		if err != nil {
			t.Errorf("Unexpected errors when scheduling a valid task - %s", err)
		}

		// Remove task before it can be scheduled
		scheduler.Del(id)

		assertNoSignal(t, doneCh, testNoRunTimeout, "Task executed it was supposed to be cancelled")
	})

	t.Run("Verify Tasks Dont run when Deleted", func(t *testing.T) {
		ran := make(chan struct{}, 6)
		id := mustAddTask(t, scheduler, &Task{
			Interval: testInterval,
			TaskFunc: func() error {
				select {
				case ran <- struct{}{}:
				default:
				}
				return nil
			},
		})
		for i := 0; i < 3; i++ {
			waitForSignal(t, ran, testTimeout, "task did not complete three runs before deletion")
		}
		scheduler.Del(id)
		assertNoSignal(t, ran, testNoRunTimeout, "task executed after deletion")
	})

	t.Run("Verify Tasks Dont run when Deleted during execution", func(t *testing.T) {
		startedCtx, started := context.WithCancel(context.Background())
		releaseCtx, release := context.WithCancel(context.Background())
		defer release()
		finishedCtx, finished := context.WithCancel(context.Background())
		errCh := make(chan error, 1)

		var runCount int32
		var deleted uint32

		id, err := scheduler.Add(&Task{
			Interval: testInterval,
			TaskFunc: func() error {
				currentRun := atomic.AddInt32(&runCount, 1)

				if currentRun == 1 {
					started()
					<-releaseCtx.Done()
					finished()
					return nil
				}

				if atomic.LoadUint32(&deleted) == 1 {
					return fmt.Errorf("task executed after delete, run=%d", currentRun)
				}

				return nil
			},
			ErrFunc: func(err error) {
				select {
				case errCh <- err:
				default:
				}
			},
		})
		if err != nil {
			t.Fatalf("Unexpected errors when scheduling a valid task - %s", err)
		}
		defer scheduler.Del(id)

		select {
		case <-startedCtx.Done():
		case <-time.After(testTimeout):
			t.Fatalf("Scheduler failed to start the scheduled task")
		}

		atomic.StoreUint32(&deleted, 1)
		scheduler.Del(id)
		release()

		select {
		case <-finishedCtx.Done():
		case <-time.After(testTimeout):
			t.Fatalf("Task did not finish after delete")
		}

		select {
		case err := <-errCh:
			t.Fatalf("Task executed again after delete: %v", err)
		case <-time.After(testNoRunTimeout):
		}
	})
}

func TestStartAfterTimerLifecycle(t *testing.T) {
	tests := []struct {
		name string
		stop func(*Scheduler, string)
	}{
		{
			name: "Del",
			stop: func(scheduler *Scheduler, id string) {
				scheduler.Del(id)
			},
		},
		{
			name: "Stop",
			stop: func(scheduler *Scheduler, _ string) {
				scheduler.Stop()
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name+" stops delayed StartAfter timer", func(t *testing.T) {
			scheduler := New()
			defer scheduler.Stop()

			id, err := scheduler.Add(&Task{
				Interval:   testInterval,
				StartAfter: time.Now().Add(time.Hour),
				TaskFunc:   func() error { return nil },
			})
			if err != nil {
				t.Fatalf("Unexpected errors when scheduling a valid task - %s", err)
			}

			task := scheduledTask(t, scheduler, id)
			timer := taskTimer(t, task)

			tc.stop(scheduler, id)

			if timer.Stop() {
				t.Fatalf("expected %s to stop delayed StartAfter timer", tc.name)
			}
			if _, err := scheduler.Lookup(id); !errors.Is(err, ErrTaskNotFound) {
				t.Fatalf("expected stopped task lookup to return ErrTaskNotFound, got %v", err)
			}
		})
	}
}

func TestSchedulerExtras(t *testing.T) {
	scheduler := newTestScheduler(t)
	ran := make(chan struct{}, 2)
	id := mustAddTask(t, scheduler, &Task{
		Interval: testInterval, RunOnce: true,
		TaskFunc: func() error {
			select {
			case ran <- struct{}{}:
			default:
			}
			return nil
		},
	})
	waitForSignal(t, ran, testTimeout, "RunOnce task did not execute")
	eventually(t, testTimeout, func() bool {
		_, err := scheduler.Lookup(id)
		return errors.Is(err, ErrTaskNotFound)
	}, "RunOnce task did not self delete")
	assertNoSignal(t, ran, testNoRunTimeout, "RunOnce task executed more than once")
}

func TestSingleInstance(t *testing.T) {
	scheduler := newTestScheduler(t)
	started := make(chan struct{}, 1)
	release := make(chan struct{})
	var releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	var runs int32
	ran := make(chan struct{}, 4)
	mustAddTask(t, scheduler, &Task{
		Interval: testInterval, RunSingleInstance: true,
		TaskFunc: func() error {
			if atomic.AddInt32(&runs, 1) == 1 {
				started <- struct{}{}
				<-release
			}
			select {
			case ran <- struct{}{}:
			default:
			}
			return nil
		},
	})
	waitForSignal(t, started, testTimeout, "first single-instance execution did not start")
	assertNoSignal(t, ran, testNoRunTimeout, "another execution ran while the first was blocked")
	if got := atomic.LoadInt32(&runs); got != 1 {
		t.Fatalf("expected one blocked execution, got %d", got)
	}
	releaseOnce.Do(func() { close(release) })
	for i := 0; i < 4; i++ {
		waitForSignal(t, ran, testTimeout, "single-instance task did not continue after release")
	}
}

func TestSingleInstanceWaitsForErrorHandler(t *testing.T) {
	scheduler := New()
	defer scheduler.Stop()

	errStarted := make(chan struct{})
	releaseErr := make(chan struct{})
	var runCount int32
	errStartedOnce := sync.Once{}
	releaseErrOnce := sync.Once{}
	t.Cleanup(func() {
		releaseErrOnce.Do(func() {
			close(releaseErr)
		})
	})

	id, err := scheduler.Add(&Task{
		Interval:          testInterval,
		RunSingleInstance: true,
		TaskFunc: func() error {
			atomic.AddInt32(&runCount, 1)
			return fmt.Errorf("task failed")
		},
		ErrFunc: func(error) {
			errStartedOnce.Do(func() {
				close(errStarted)
			})
			<-releaseErr
		},
	})
	if err != nil {
		t.Fatalf("Unexpected errors when scheduling task - %s", err)
	}
	defer scheduler.Del(id)

	waitForSignal(t, errStarted, testTimeout, "Error handler did not run")

	<-time.After(testNoRunTimeout)

	if got := atomic.LoadInt32(&runCount); got != 1 {
		t.Fatalf("expected single task run while error handler is running, got %d", got)
	}

	releaseErrOnce.Do(func() {
		close(releaseErr)
	})
}

func TestRunOncePreservesReplacement(t *testing.T) {
	for _, replaceInErrorHandler := range []bool{false, true} {
		t.Run(fmt.Sprintf("error handler=%t", replaceInErrorHandler), func(t *testing.T) {
			scheduler := newTestScheduler(t)
			const id = "replaceable"
			replaced := make(chan error, 1)
			ran := make(chan struct{}, 1)
			replace := func() {
				scheduler.Del(id)
				replaced <- scheduler.AddWithID(id, &Task{
					Interval: testInterval,
					TaskFunc: func() error {
						select {
						case ran <- struct{}{}:
						default:
						}
						return nil
					},
				})
			}
			task := &Task{
				Interval: testInterval,
				RunOnce:  true,
				TaskFunc: func() error {
					if replaceInErrorHandler {
						return errors.New("retry with a replacement")
					}
					replace()
					return nil
				},
				ErrFunc: func(_ error) { replace() },
			}
			if err := scheduler.AddWithID(id, task); err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-replaced:
				if err != nil {
					t.Fatal(err)
				}
			case <-time.After(testTimeout):
				t.Fatal("original task did not register its replacement")
			}
			waitForSignal(t, ran, testTimeout, "replacement task did not run")
			if _, err := scheduler.Lookup(id); err != nil {
				t.Fatalf("replacement task was removed: %v", err)
			}
		})
	}
}

func TestRunOnceDeletesAfterErrorHandler(t *testing.T) {
	scheduler := New()
	defer scheduler.Stop()

	errStarted := make(chan struct{})
	releaseErr := make(chan struct{})
	errStartedOnce := sync.Once{}
	releaseErrOnce := sync.Once{}
	t.Cleanup(func() {
		releaseErrOnce.Do(func() {
			close(releaseErr)
		})
	})

	id, err := scheduler.Add(&Task{
		Interval: testInterval,
		RunOnce:  true,
		TaskFunc: func() error {
			return fmt.Errorf("task failed")
		},
		ErrFunc: func(error) {
			errStartedOnce.Do(func() {
				close(errStarted)
			})
			<-releaseErr
		},
	})
	if err != nil {
		t.Fatalf("Unexpected errors when scheduling task - %s", err)
	}
	defer scheduler.Del(id)

	waitForSignal(t, errStarted, testTimeout, "Error handler did not run")

	if _, err := scheduler.Lookup(id); err != nil {
		t.Fatalf("expected RunOnce task to remain scheduled while error handler is running: %v", err)
	}

	releaseErrOnce.Do(func() {
		close(releaseErr)
	})

	eventually(t, testTimeout, func() bool {
		_, err := scheduler.Lookup(id)
		return errors.Is(err, ErrTaskNotFound)
	}, "expected RunOnce task to self delete after error handler returns")
}

func TestTaskPanicsReturnSentinelError(t *testing.T) {
	for _, withContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("with context=%t", withContext), func(t *testing.T) {
			scheduler := newTestScheduler(t)
			const detail = "task callback panic"
			ctx := context.Background()
			type panicResult struct {
				err error
				ctx context.Context
			}
			result := make(chan panicResult, 1)
			task := &Task{Interval: testInterval, RunOnce: true}
			if withContext {
				task.TaskContext = TaskContext{Context: ctx}
				task.FuncWithTaskContext = func(TaskContext) error { panic(detail) }
				task.ErrFuncWithTaskContext = func(taskCtx TaskContext, err error) {
					select {
					case result <- panicResult{err: err, ctx: taskCtx.Context}:
					default:
					}
				}
			} else {
				task.TaskFunc = func() error { panic(detail) }
				task.ErrFunc = func(err error) {
					select {
					case result <- panicResult{err: err}:
					default:
					}
				}
			}
			id := mustAddTask(t, scheduler, task)
			select {
			case got := <-result:
				assertTaskPanicError(t, got.err, detail)
				if withContext && got.ctx != ctx {
					t.Errorf("expected error handler context %v, got %v", ctx, got.ctx)
				}
			case <-time.After(testTimeout):
				t.Fatal("expected panic to be reported through error callback")
			}
			eventually(t, testTimeout, func() bool {
				_, err := scheduler.Lookup(id)
				return errors.Is(err, ErrTaskNotFound)
			}, "panic callback lifecycle did not complete")
		})
	}
}

func TestErrFuncPanicsAreRecovered(t *testing.T) {
	for _, withContext := range []bool{false, true} {
		t.Run(fmt.Sprintf("with context=%t", withContext), func(t *testing.T) {
			scheduler := newTestScheduler(t)
			wantErr := errors.New("task failed")
			errHandled := make(chan error, 1)
			handler := func(err error) {
				select {
				case errHandled <- err:
				default:
				}
				panic("error handler panic")
			}
			task := &Task{Interval: testInterval, RunOnce: true}
			if withContext {
				task.TaskContext = TaskContext{Context: context.Background()}
				task.FuncWithTaskContext = func(TaskContext) error { return wantErr }
				task.ErrFuncWithTaskContext = func(_ TaskContext, err error) { handler(err) }
			} else {
				task.TaskFunc = func() error { return wantErr }
				task.ErrFunc = handler
			}
			id := mustAddTask(t, scheduler, task)
			select {
			case got := <-errHandled:
				if !errors.Is(got, wantErr) {
					t.Fatalf("expected error handler to receive %v, got %v", wantErr, got)
				}
			case <-time.After(testTimeout):
				t.Fatal("expected error handler to run")
			}
			// RunOnce deletion follows the recovered handler, so notification alone is insufficient.
			eventually(t, testTimeout, func() bool {
				_, err := scheduler.Lookup(id)
				return errors.Is(err, ErrTaskNotFound)
			}, "panicking error handler lifecycle did not complete")

			followUpRan := make(chan struct{}, 1)
			mustAddTask(t, scheduler, &Task{
				Interval: testInterval,
				RunOnce:  true,
				TaskFunc: func() error {
					select {
					case followUpRan <- struct{}{}:
					default:
					}
					return nil
				},
			})
			waitForSignal(t, followUpRan, testTimeout, "expected scheduler to keep running after recovered panic")
		})
	}
}

func scheduledTask(t *testing.T, scheduler *Scheduler, id string) *Task {
	t.Helper()

	scheduler.mu.RLock()
	defer scheduler.mu.RUnlock()

	task, ok := scheduler.tasks[id]
	if !ok {
		t.Fatalf("expected scheduler to contain task %q", id)
	}
	return task
}

func taskTimer(t *testing.T, task *Task) *time.Timer {
	t.Helper()

	task.mu.RLock()
	defer task.mu.RUnlock()

	if task.timer == nil {
		t.Fatalf("expected scheduled task to have a timer")
	}
	return task.timer
}

func eventually(t *testing.T, timeout time.Duration, condition func() bool, failure string) {
	t.Helper()

	deadline := time.After(timeout)
	ticker := time.NewTicker(testInterval)
	defer ticker.Stop()

	for {
		if condition() {
			return
		}

		select {
		case <-deadline:
			t.Fatal(failure)
		case <-ticker.C:
		}
	}
}

func waitForSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, failure string) {
	t.Helper()

	select {
	case <-ch:
	case <-time.After(timeout):
		t.Fatal(failure)
	}
}

func assertNoSignal(t *testing.T, ch <-chan struct{}, timeout time.Duration, failure string) {
	t.Helper()

	select {
	case <-ch:
		t.Fatal(failure)
	case <-time.After(timeout):
	}
}

func newTestScheduler(t *testing.T) *Scheduler {
	t.Helper()

	scheduler := New()
	t.Cleanup(scheduler.Stop)
	return scheduler
}

func validTask() *Task {
	return &Task{
		Interval: testInterval,
		TaskFunc: func() error { return nil },
	}
}

func addTask(scheduler *Scheduler, task *Task) (string, error) {
	return scheduler.Add(task)
}

func addTaskWithID(id string) func(*Scheduler, *Task) (string, error) {
	return func(scheduler *Scheduler, task *Task) (string, error) {
		return id, scheduler.AddWithID(id, task)
	}
}

func mustAddTask(t *testing.T, scheduler *Scheduler, task *Task) string {
	t.Helper()

	id, err := scheduler.Add(task)
	if err != nil {
		t.Fatalf("expected add to succeed, got %v", err)
	}
	t.Cleanup(func() { scheduler.Del(id) })
	return id
}

func assertTaskHasNoRuntimeState(t *testing.T, task *Task) {
	t.Helper()

	if task.id != "" {
		t.Errorf("expected task id to remain empty, got %q", task.id)
	}
	if task.TaskContext.ID() != "" {
		t.Errorf("expected task context id to remain empty, got %q", task.TaskContext.ID())
	}
	if task.ctx != nil {
		t.Errorf("expected task ctx to remain nil")
	}
	if task.cancel != nil {
		t.Errorf("expected task cancel to remain nil")
	}
	if task.timer != nil {
		t.Errorf("expected task timer to remain nil")
	}
}

func assertTaskPanicError(t *testing.T, err error, wantDetail string) {
	t.Helper()

	if !errors.Is(err, ErrTaskPanic) {
		t.Fatalf("expected ErrTaskPanic, got %v", err)
	}
	if !strings.Contains(err.Error(), wantDetail) {
		t.Errorf("expected panic detail in error, got %q", err.Error())
	}
}

// timerArmingContext signals cancellation checks made while holding the task lock.
type timerArmingContext struct {
	context.Context
	checks chan struct{}
}

func (ctx timerArmingContext) Err() error {
	ctx.checks <- struct{}{}
	return ctx.Context.Err()
}

func TestStartAfterIntervalTimerOwnership(t *testing.T) {
	for _, stop := range []struct {
		name string
		fn   func(*Scheduler, string)
	}{
		{"Del", (*Scheduler).Del},
		{"Stop", func(s *Scheduler, _ string) { s.Stop() }},
	} {
		t.Run(stop.name, func(t *testing.T) {
			scheduler := New()
			defer scheduler.Stop()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			checks := make(chan struct{}, 4)
			task := &Task{
				id: "delayed", Interval: time.Hour,
				StartAfter: time.Now().Add(time.Hour),
				ctx:        timerArmingContext{Context: ctx, checks: checks}, cancel: cancel,
				TaskFunc: func() error { return nil },
			}
			scheduler.tasks[task.id] = task
			scheduler.scheduleTask(task)
			if !taskTimer(t, task).Reset(0) {
				t.Fatal("delay timer was not active before triggering its callback")
			}
			timeout := time.NewTimer(testTimeout)
			defer timeout.Stop()
			// Wait for both the delay publication and the interval arming check.
			for i := 0; i < 2; i++ {
				select {
				case <-checks:
				case <-timeout.C:
					t.Fatal("interval timer was not armed")
				}
			}
			timer := taskTimer(t, task)
			if !timer.Reset(time.Hour) {
				t.Fatal("task retained an expired delay timer instead of the active interval timer")
			}
			stop.fn(scheduler, task.id)
			if timer.Stop() {
				t.Fatal("cancellation did not stop the interval timer")
			}
			scheduler.armIntervalTimer(task)
			if taskTimer(t, task) != timer {
				t.Fatal("canceled delay callback replaced the stopped timer")
			}
		})
	}
}

func TestScheduleTaskSkipsCanceledDelayedTask(t *testing.T) {
	scheduler := New()
	defer scheduler.Stop()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	task := &Task{
		id: "canceled", Interval: testInterval,
		StartAfter: time.Now().Add(time.Hour),
		ctx:        ctx, cancel: cancel,
		TaskFunc: func() error { return nil },
	}

	scheduler.scheduleTask(task)

	task.safeOps(func() {
		if task.timer != nil {
			task.timer.Stop()
			t.Error("canceled task must not publish a delay timer")
		}
	})
}

func TestExecTaskSkipsCanceledTask(t *testing.T) {
	schd := New()
	defer schd.Stop()

	var runs atomic.Int32
	task := (&Task{
		Interval: time.Hour,
		TaskFunc: func() error {
			runs.Add(1)
			return nil
		},
	}).cloneForScheduling("canceled")
	task.cancel()

	schd.execTask(task)

	time.Sleep(50 * time.Millisecond)
	if got := runs.Load(); got != 0 {
		t.Fatalf("canceled task executed %d times, want 0", got)
	}
}

func TestTasksReturnsIsolatedSnapshot(t *testing.T) {
	scheduler := newTestScheduler(t)
	id := mustAddTask(t, scheduler, validTask())

	snapshot := scheduler.Tasks()
	if len(snapshot) != 1 {
		t.Fatalf("expected 1 task in snapshot, got %d", len(snapshot))
	}
	assertTaskHasNoRuntimeState(t, snapshot[id])

	snapshot[id].Interval = time.Hour
	delete(snapshot, id)
	snapshot["injected"] = validTask()

	got, err := scheduler.Lookup(id)
	if err != nil {
		t.Fatalf("expected task to remain scheduled after snapshot mutation, got %v", err)
	}
	if got.Interval != testInterval {
		t.Errorf("expected interval %v to be unchanged, got %v", testInterval, got.Interval)
	}
	if _, err := scheduler.Lookup("injected"); !errors.Is(err, ErrTaskNotFound) {
		t.Errorf("expected injected snapshot entry to stay out of scheduler, got %v", err)
	}
	if n := len(scheduler.Tasks()); n != 1 {
		t.Errorf("expected scheduler to still hold 1 task, got %d", n)
	}
}

func TestStopRemovesAllTasksAndPreventsRuns(t *testing.T) {
	scheduler := newTestScheduler(t)

	var runs atomic.Int32
	counter := func() error {
		runs.Add(1)
		return nil
	}

	ids := []string{
		mustAddTask(t, scheduler, &Task{Interval: testInterval, StartAfter: time.Now().Add(testStartDelay), TaskFunc: counter}),
		mustAddTask(t, scheduler, &Task{Interval: testInterval, StartAfter: time.Now().Add(testStartDelay), RunOnce: true, TaskFunc: counter}),
		mustAddTask(t, scheduler, &Task{Interval: testInterval, StartAfter: time.Now().Add(testStartDelay), RunSingleInstance: true, TaskFunc: counter}),
	}

	scheduler.Stop()

	if n := len(scheduler.Tasks()); n != 0 {
		t.Errorf("expected no tasks after Stop, got %d", n)
	}
	for _, id := range ids {
		if _, err := scheduler.Lookup(id); !errors.Is(err, ErrTaskNotFound) {
			t.Errorf("expected ErrTaskNotFound for %s after Stop, got %v", id, err)
		}
	}

	time.Sleep(testStartDelay + testNoRunTimeout)
	if got := runs.Load(); got != 0 {
		t.Errorf("expected no runs after Stop, got %d", got)
	}

	if _, err := scheduler.Add(validTask()); err != nil {
		t.Errorf("expected scheduler to remain usable after Stop, got %v", err)
	}
}
