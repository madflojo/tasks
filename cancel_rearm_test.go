package tasks

import (
	"testing"
	"time"
)

func TestCancellationBeforeTimerRearm(t *testing.T) {
	s := newTestScheduler(t)
	started := make(chan struct{})
	task := (&Task{Interval: time.Hour, TaskFunc: func() error {
		close(started)
		return nil
	}}).cloneForScheduling("canceled-between-run-and-rearm")
	defer task.cancel()
	task.timer = time.AfterFunc(time.Hour, func() {})
	task.timer.Stop()
	defer task.timer.Stop()

	// Hold the timer lock until the callback has passed the initial cancellation check.
	done := make(chan struct{})
	task.mu.Lock()
	go func() {
		s.execTask(task)
		close(done)
	}()
	select {
	case <-started:
		task.cancel()
		task.mu.Unlock()
	case <-time.After(testTimeout):
		task.mu.Unlock()
		t.Fatal("callback did not start")
	}
	waitForSignal(t, done, testTimeout, "timer rearm did not finish")
	if task.timer.Stop() {
		t.Fatal("canceled task rearmed its stopped timer")
	}
}
