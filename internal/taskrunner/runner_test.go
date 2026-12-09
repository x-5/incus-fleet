package taskrunner

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/mickeyzzc/incus-fleet/internal/store"
)

func openStore(t *testing.T) *store.SQLStore {
	t.Helper()
	st, err := store.Open(context.Background(), "sqlite", ":memory:")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return st
}

func createTask(t *testing.T, st *store.SQLStore, id, taskType string) {
	t.Helper()
	now := time.Now().UTC()
	if err := st.CreateHostTask(context.Background(), &store.HostTask{
		ID: id, Cluster: "c1", Member: "node-a", Type: taskType,
		State: store.HostTaskQueued, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
}

func testLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func TestRunOnceSuccess(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-1", "test.ok")
	runner := New(st, "worker-1", time.Minute, time.Second, testLogger())
	called := false
	runner.Register("test.ok", func(_ context.Context, task *store.HostTask) (string, error) {
		called = true
		if task.State != store.HostTaskRunning || task.LeaseOwner != "worker-1" {
			t.Fatalf("task during handler = %#v", task)
		}
		return "done", nil
	})

	finished, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if !called || finished.State != store.HostTaskSucceeded || finished.Progress != "done" {
		t.Fatalf("finished = %#v called=%v", finished, called)
	}
	events, err := st.ListHostTaskEvents(context.Background(), "task-1")
	if err != nil || len(events) != 2 {
		t.Fatalf("events = %#v, %v", events, err)
	}
	if _, err := runner.RunOnce(context.Background()); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("empty queue error = %v", err)
	}
}

func TestRunOnceFailures(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-fail", "test.fail")
	createTask(t, st, "task-missing", "test.missing")
	createTask(t, st, "task-panic", "test.panic")
	runner := New(st, "worker", time.Minute, time.Second, testLogger())
	runner.Register("test.fail", func(context.Context, *store.HostTask) (string, error) {
		return "", errors.New("boom")
	})
	runner.Register("test.panic", func(context.Context, *store.HostTask) (string, error) {
		panic("bad")
	})

	for _, id := range []string{"task-fail", "task-missing", "task-panic"} {
		finished, err := runner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("RunOnce(%s) error = %v", id, err)
		}
		if finished.ID != id || finished.State != store.HostTaskFailed || finished.Error == "" {
			t.Fatalf("finished = %#v", finished)
		}
	}
}

func TestRunStopsOnCancel(t *testing.T) {
	st := openStore(t)
	runner := New(st, "worker", time.Minute, 10*time.Millisecond, testLogger())
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		runner.Run(ctx)
		close(done)
	}()
	cancel()
	select {
	case <-done:
	case <-time.After(time.Second):
		t.Fatal("Run did not stop")
	}
}

func TestDefaults(t *testing.T) {
	runner := New(openStore(t), "", 0, 0, nil)
	if runner.Worker() != "worker" || runner.lease != 30*time.Second || runner.interval != 2*time.Second {
		t.Fatalf("defaults = %#v", runner)
	}
	runner.Register("", nil)
}

func TestRunProcessesQueuedTask(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-run", "test.run")
	runner := New(st, "worker", time.Minute, 10*time.Millisecond, testLogger())
	runner.Register("test.run", func(context.Context, *store.HostTask) (string, error) {
		return "ok", nil
	})
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	go runner.Run(ctx)
	deadline := time.Now().Add(400 * time.Millisecond)
	for time.Now().Before(deadline) {
		task, err := st.GetHostTask(context.Background(), "task-run")
		if err == nil && task.State == store.HostTaskSucceeded {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	task, _ := st.GetHostTask(context.Background(), "task-run")
	t.Fatalf("task = %#v", task)
}

func TestRunLogsClaimError(t *testing.T) {
	st := openStore(t)
	runner := New(st, "worker", time.Minute, 10*time.Millisecond, testLogger())
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 80*time.Millisecond)
	defer cancel()
	runner.Run(ctx)
}

func TestRunOnceAbortsHandlerAndFencesOnLeaseLoss(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-lost", "test.slow")

	// Short lease so worker-2 can reclaim once worker-1 fails to renew.
	// Use a store wrapper that lets worker-2 steal the lease before worker-1's
	// first renewal fires.
	started := make(chan struct{})
	handlerCanceled := make(chan error, 1)

	runner1 := New(st, "worker-1", 40*time.Millisecond, time.Second, testLogger())
	runner1.Register("test.slow", func(ctx context.Context, _ *store.HostTask) (string, error) {
		close(started)
		<-ctx.Done()
		handlerCanceled <- ctx.Err()
		return "", ctx.Err()
	})

	// Delay the first renewal in a thin wrapper so the lease naturally expires
	// and worker-2 reclaims the running task via ClaimHostTask.
	renewBlock := make(chan struct{})
	wrappedStore := &hookStore{
		Store: st,
		onRenew: func(ctx context.Context, id, worker string, until time.Time) error {
			<-renewBlock
			return st.RenewHostTaskLease(ctx, id, worker, until)
		},
	}
	runner1.store = wrappedStore

	done1 := make(chan error, 1)
	go func() {
		_, err := runner1.RunOnce(context.Background())
		done1 <- err
	}()

	<-started
	// Wait past worker-1's 40ms lease so worker-2 reclaims the running task.
	time.Sleep(60 * time.Millisecond)

	reclaimed, err := st.ClaimHostTask(context.Background(), "worker-2", time.Minute)
	if err != nil {
		close(renewBlock)
		t.Fatalf("worker-2 ClaimHostTask() error = %v", err)
	}
	if reclaimed.LeaseOwner != "worker-2" || reclaimed.Attempt != 2 {
		close(renewBlock)
		t.Fatalf("reclaimed = %#v", reclaimed)
	}
	reclaimed.State = store.HostTaskRunning
	if err := st.UpdateHostTaskOwned(context.Background(), reclaimed, "worker-2"); err != nil {
		close(renewBlock)
		t.Fatalf("worker-2 UpdateHostTaskOwned() error = %v", err)
	}

	// Unblock worker-1's renewal: it sees ErrConflict and must hard-cancel the handler.
	close(renewBlock)

	select {
	case err := <-handlerCanceled:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("handler ctx err = %v, want context.Canceled", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("handler was not canceled after lease renewal failed")
	}

	select {
	case err := <-done1:
		if !errors.Is(err, store.ErrConflict) {
			t.Fatalf("worker-1 RunOnce() error = %v, want store.ErrConflict", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("worker-1 RunOnce() did not return")
	}

	// worker-2's state must remain untouched by worker-1's aborted completion.
	stored, err := st.GetHostTask(context.Background(), "task-lost")
	if err != nil {
		t.Fatal(err)
	}
	if stored.LeaseOwner != "worker-2" || stored.State != store.HostTaskRunning || stored.Attempt != 2 {
		t.Fatalf("stored task after lease loss = %#v", stored)
	}
}

func TestRunOnceFencesTerminalWriteIfHandlerIgnoresCancel(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-fence", "test.ignore")

	started := make(chan struct{})
	release := make(chan struct{})

	runner1 := New(st, "worker-1", 40*time.Millisecond, time.Second, testLogger())
	runner1.Register("test.ignore", func(context.Context, *store.HostTask) (string, error) {
		close(started)
		<-release
		return "stale-summary", nil
	})
	// Block renewals so the lease expires and worker-2 reclaims.
	renewRelease := make(chan struct{})
	runner1.store = &hookStore{
		Store: st,
		onRenew: func(ctx context.Context, id, worker string, until time.Time) error {
			<-renewRelease
			return st.RenewHostTaskLease(ctx, id, worker, until)
		},
	}

	done1 := make(chan error, 1)
	go func() {
		_, err := runner1.RunOnce(context.Background())
		done1 <- err
	}()

	<-started
	time.Sleep(60 * time.Millisecond)

	runner2 := New(st, "worker-2", time.Minute, time.Second, testLogger())
	runner2.Register("test.ignore", func(context.Context, *store.HostTask) (string, error) {
		return "winner-summary", nil
	})
	finished2, err := runner2.RunOnce(context.Background())
	if err != nil || finished2.State != store.HostTaskSucceeded || finished2.Progress != "winner-summary" {
		close(renewRelease)
		close(release)
		t.Fatalf("worker-2 RunOnce() = %#v, %v", finished2, err)
	}

	close(renewRelease)
	close(release)

	if err := <-done1; !errors.Is(err, store.ErrConflict) {
		t.Fatalf("worker-1 RunOnce() error = %v, want store.ErrConflict", err)
	}

	stored, err := st.GetHostTask(context.Background(), "task-fence")
	if err != nil {
		t.Fatal(err)
	}
	if stored.LeaseOwner != "worker-2" || stored.State != store.HostTaskSucceeded || stored.Progress != "winner-summary" {
		t.Fatalf("stored task = %#v, want worker-2 winner state", stored)
	}
}

func TestRunOnceAbortsBeforeHandlerOnStartConflict(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-start-conflict", "test.ok")

	called := false
	runner := New(&hookStore{
		Store: st,
		onUpdateOwned: func(context.Context, *store.HostTask, string) error {
			return store.ErrConflict
		},
	}, "worker-1", time.Minute, time.Second, testLogger())
	runner.Register("test.ok", func(context.Context, *store.HostTask) (string, error) {
		called = true
		return "ok", nil
	})

	if _, err := runner.RunOnce(context.Background()); !errors.Is(err, store.ErrConflict) {
		t.Fatalf("RunOnce() error = %v, want store.ErrConflict", err)
	}
	if called {
		t.Fatal("handler must not run when start transition loses lease")
	}
}

func TestRunOnceRenewsActiveLease(t *testing.T) {
	st := openStore(t)
	createTask(t, st, "task-renew", "test.long")

	runner := New(st, "worker-1", 40*time.Millisecond, time.Second, testLogger())
	runner.Register("test.long", func(ctx context.Context, _ *store.HostTask) (string, error) {
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(90 * time.Millisecond):
			return "renewed", nil
		}
	})

	finished, err := runner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("RunOnce() error = %v", err)
	}
	if finished.State != store.HostTaskSucceeded || finished.Progress != "renewed" {
		t.Fatalf("finished = %#v", finished)
	}
}

type hookStore struct {
	Store
	onRenew       func(ctx context.Context, id, worker string, until time.Time) error
	onUpdateOwned func(ctx context.Context, task *store.HostTask, owner string) error
}

func (h *hookStore) RenewHostTaskLease(ctx context.Context, id, worker string, until time.Time) error {
	if h.onRenew != nil {
		return h.onRenew(ctx, id, worker, until)
	}
	return h.Store.RenewHostTaskLease(ctx, id, worker, until)
}

func (h *hookStore) UpdateHostTaskOwned(ctx context.Context, task *store.HostTask, owner string) error {
	if h.onUpdateOwned != nil {
		return h.onUpdateOwned(ctx, task, owner)
	}
	return h.Store.UpdateHostTaskOwned(ctx, task, owner)
}
