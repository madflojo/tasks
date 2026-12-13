package tasks

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestScheduledCallbackContracts(t *testing.T) {
	scheduler := newTestScheduler(t)
	wantErr := errors.New("callback error")
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	const id = "callback-contract"
	type result struct {
		task, handler             string
		taskContext, errorContext TaskContext
		err                       error
	}
	results := make(chan result, 2)
	fallback := make(chan string, 2)
	var got result
	task := &Task{
		Interval: testInterval, RunOnce: true, TaskContext: TaskContext{Context: ctx},
		TaskFunc: func() error {
			fallback <- "TaskFunc"
			return wantErr
		},
		FuncWithTaskContext: func(ctx TaskContext) error {
			got.task, got.taskContext = "context", ctx
			return wantErr
		},
		ErrFunc: func(err error) {
			fallback <- "ErrFunc"
		},
		ErrFuncWithTaskContext: func(ctx TaskContext, err error) {
			got.handler, got.errorContext, got.err = "context", ctx, err
			results <- got
		},
	}
	if err := scheduler.AddWithID(id, task); err != nil {
		t.Fatal(err)
	}
	eventually(t, testTimeout, func() bool {
		_, err := scheduler.Lookup(id)
		return errors.Is(err, ErrTaskNotFound)
	}, "RunOnce callback did not finish")
	select {
	case name := <-fallback:
		t.Fatalf("unexpected fallback callback %s", name)
	default:
	}
	select {
	case got := <-results:
		if got.task != "context" || got.handler != "context" {
			t.Errorf("callbacks = %s/%s, want context/context", got.task, got.handler)
		}
		if got.err != wantErr {
			t.Errorf("forwarded error = %v, want original error %v", got.err, wantErr)
		}
		if got.taskContext.Context != ctx || got.taskContext.ID() != id {
			t.Errorf("task context = %#v, want caller context and ID %q", got.taskContext, id)
		}
		if got.errorContext.Context != ctx || got.errorContext.ID() != id {
			t.Errorf("error context = %#v, want caller context and ID %q", got.errorContext, id)
		}
	default:
		t.Fatal("error handler did not receive callback result")
	}
}

func TestTaskCopiesPreserveConfiguration(t *testing.T) {
	for _, boundary := range []string{"Clone", "Lookup", "Tasks"} {
		t.Run(boundary, func(t *testing.T) {
			scheduler := newTestScheduler(t)
			ctx, cancel := context.WithCancel(context.Background())
			t.Cleanup(cancel)
			startAfter := time.Now().Add(time.Hour)
			wantErr := errors.New("copied callback error")
			var calls []string
			original := &Task{
				Interval: time.Minute, StartAfter: startAfter,
				RunOnce: true, RunSingleInstance: true,
				TaskContext:            TaskContext{Context: ctx},
				TaskFunc:               func() error { calls = append(calls, "TaskFunc"); return wantErr },
				FuncWithTaskContext:    func(TaskContext) error { calls = append(calls, "FuncWithTaskContext"); return wantErr },
				ErrFunc:                func(error) { calls = append(calls, "ErrFunc") },
				ErrFuncWithTaskContext: func(TaskContext, error) { calls = append(calls, "ErrFuncWithTaskContext") },
			}
			var copied *Task
			switch boundary {
			case "Clone":
				copied = original.Clone()
			case "Lookup", "Tasks":
				const id = "configuration-copy"
				if err := scheduler.AddWithID(id, original); err != nil {
					t.Fatal(err)
				}
				if boundary == "Lookup" {
					var err error
					copied, err = scheduler.Lookup(id)
					if err != nil {
						t.Fatal(err)
					}
				} else {
					copied = scheduler.Tasks()[id]
				}
			}
			if copied == nil {
				t.Fatal("copy is nil")
			}
			if copied.Interval != original.Interval || !copied.StartAfter.Equal(startAfter) ||
				!copied.RunOnce || !copied.RunSingleInstance || copied.TaskContext.Context != ctx {
				t.Errorf("configuration was not preserved: interval=%v startAfter=%v runOnce=%t singleInstance=%t context=%v",
					copied.Interval, copied.StartAfter, copied.RunOnce, copied.RunSingleInstance, copied.TaskContext.Context)
			}
			assertTaskHasNoRuntimeState(t, copied)
			if copied.TaskFunc == nil || copied.FuncWithTaskContext == nil ||
				copied.ErrFunc == nil || copied.ErrFuncWithTaskContext == nil {
				t.Fatal("copy lost a callback")
			}
			if err := copied.TaskFunc(); err != wantErr {
				t.Errorf("copied TaskFunc error = %v, want original error", err)
			}
			if err := copied.FuncWithTaskContext(copied.TaskContext); err != wantErr {
				t.Errorf("copied FuncWithTaskContext error = %v, want original error", err)
			}
			copied.ErrFunc(wantErr)
			copied.ErrFuncWithTaskContext(copied.TaskContext, wantErr)
			if got := strings.Join(calls, ","); got != "TaskFunc,FuncWithTaskContext,ErrFunc,ErrFuncWithTaskContext" {
				t.Errorf("copied callbacks invoked %q, want all four original callbacks", got)
			}
		})
	}
}
