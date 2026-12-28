package noodlewok

import (
	"context"
	"errors"
	"testing"
	"time"
)

func fastInterruptRetry(t *testing.T) {
	t.Helper()
	old := interruptRetry
	interruptRetry = 20 * time.Millisecond
	t.Cleanup(func() { interruptRetry = old })
}

func (f *fakeComfy) snapshot() (pending []string, running string, deleted, interrupted, cancels []string, jobsCalls int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	cp := func(s []string) []string { return append([]string(nil), s...) }
	return cp(f.pending), f.running, cp(f.deleted), cp(f.interrupted), cp(f.cancels), f.jobsCalls
}

func TestCancelPromptJobsAPI(t *testing.T) {
	fastInterruptRetry(t)
	ctx := context.Background()

	t.Run("pending", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.pending = []string{"a", "b"}
		ok, err := f.client(t).CancelPrompt(ctx, "b")
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		pending, _, deleted, interrupted, cancels, _ := f.snapshot()
		if len(pending) != 1 || pending[0] != "a" {
			t.Errorf("pending after cancel: %v", pending)
		}
		if len(cancels) != 1 || len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("calls: cancels %v, deletes %v, interrupts %v", cancels, deleted, interrupted)
		}
	})

	t.Run("running, first cancel dropped", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.running = "a"
		f.dropInterrupts = 2
		ok, err := f.client(t).CancelPrompt(ctx, "a")
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		_, running, deleted, interrupted, cancels, _ := f.snapshot()
		if running != "" {
			t.Errorf("still running after CancelPrompt returned")
		}
		if len(cancels) != 3 || len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("calls: cancels %v, deletes %v, interrupts %v", cancels, deleted, interrupted)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.running = "other"
		ok, err := f.client(t).CancelPrompt(ctx, "gone")
		if err != nil || ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		_, running, deleted, interrupted, cancels, _ := f.snapshot()
		if running != "other" || len(cancels) != 1 || len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("running %q, cancels %v, deletes %v, interrupts %v", running, cancels, deleted, interrupted)
		}
	})

	t.Run("server error is returned, no fallback", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.jobsCancelStatus = 500
		f.running = "a"
		c := f.client(t)
		ok, err := c.CancelPrompt(ctx, "a")
		var he *HTTPError
		if ok || !errors.As(err, &he) || he.StatusCode != 500 || errors.Is(err, ErrJobsUnsupported) {
			t.Fatalf("want the 500, got %v %v", ok, err)
		}
		_, _, deleted, interrupted, _, _ := f.snapshot()
		if len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("fell back on a 500: deletes %v, interrupts %v", deleted, interrupted)
		}
		if c.jobsCancel.Load() != cancelUnknown {
			t.Errorf("a 500 changed what the client knows about the server")
		}
	})

	t.Run("empty id", func(t *testing.T) {
		f := newFake(t)
		if _, err := f.client(t).CancelPrompt(ctx, ""); err == nil {
			t.Fatal("want an error")
		}
		if _, _, _, _, _, calls := f.snapshot(); calls != 0 {
			t.Errorf("sent %d requests for an empty id", calls)
		}
	})
}

func TestCancelPromptOldServer(t *testing.T) {
	fastInterruptRetry(t)
	ctx := context.Background()

	const idA, idB = "0a0a0a0a-0000-4000-8000-00000000000a", "0b0b0b0b-0000-4000-8000-00000000000b"
	t.Run("pending", func(t *testing.T) {
		f := newFake(t)
		f.pending = []string{idA, idB}
		f.running = "r"
		c := f.client(t)
		ok, err := c.CancelPrompt(ctx, idB)
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		pending, running, deleted, interrupted, _, calls := f.snapshot()
		if len(pending) != 1 || pending[0] != idA || running != "r" {
			t.Errorf("queue after cancel: pending %v, running %q", pending, running)
		}
		if len(deleted) != 1 || deleted[0] != idB || len(interrupted) != 0 {
			t.Errorf("deletes %v, interrupts %v", deleted, interrupted)
		}
		if calls != 1 || c.jobsCancel.Load() != cancelLegacy {
			t.Errorf("jobs calls %d, cached %d", calls, c.jobsCancel.Load())
		}
		// The 404 is remembered: the next cancel goes straight to the old calls.
		if ok, err := c.CancelPrompt(ctx, idA); err != nil || !ok {
			t.Fatalf("second CancelPrompt: %v %v", ok, err)
		}
		if _, _, _, _, _, calls = f.snapshot(); calls != 1 {
			t.Errorf("jobs cancel tried again after a 404: %d calls", calls)
		}
	})

	// An id that isn't a UUID may simply not fit the route, so its 404 says nothing about the server.
	t.Run("404 for a non-UUID id isn't remembered", func(t *testing.T) {
		f := newFake(t)
		f.pending = []string{"a/b"}
		c := f.client(t)
		if ok, err := c.CancelPrompt(ctx, "a/b"); err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		if c.jobsCancel.Load() != cancelUnknown {
			t.Errorf("a non-UUID 404 switched the client to the old calls")
		}
	})

	t.Run("running, targeted interrupt resent", func(t *testing.T) {
		f := newFake(t)
		f.running = "a"
		f.dropInterrupts = 1
		ok, err := f.client(t).CancelPrompt(ctx, "a")
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		_, running, deleted, interrupted, _, _ := f.snapshot()
		if running != "" || len(interrupted) != 2 || interrupted[0] != "a" || len(deleted) != 0 {
			t.Errorf("running %q, interrupts %v, deletes %v", running, interrupted, deleted)
		}
	})

	t.Run("running on a server that ignores prompt_id", func(t *testing.T) {
		f := newFake(t)
		f.version = "0.3.10"
		f.running = "a"
		f.dropInterrupts = 1
		ok, err := f.client(t).CancelPrompt(ctx, "a")
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		// One interrupt only: a resend could stop the next prompt on such a server.
		if _, _, _, interrupted, _, _ := f.snapshot(); len(interrupted) != 1 {
			t.Errorf("interrupts %v", interrupted)
		}
	})

	t.Run("started before the delete", func(t *testing.T) {
		f := newFake(t)
		f.pending = []string{"a"}
		f.startOnDelete = true
		ok, err := f.client(t).CancelPrompt(ctx, "a")
		if err != nil || !ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		_, running, deleted, interrupted, _, _ := f.snapshot()
		if running != "" || len(deleted) != 1 || len(interrupted) != 1 || interrupted[0] != "a" {
			t.Errorf("running %q, deletes %v, interrupts %v", running, deleted, interrupted)
		}
	})

	t.Run("unknown", func(t *testing.T) {
		f := newFake(t)
		f.running = "other"
		ok, err := f.client(t).CancelPrompt(ctx, "gone")
		if err != nil || ok {
			t.Fatalf("CancelPrompt: %v %v", ok, err)
		}
		_, running, deleted, interrupted, _, _ := f.snapshot()
		if running != "other" || len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("running %q, deletes %v, interrupts %v", running, deleted, interrupted)
		}
	})
}

// Run's cleanup uses the jobs cancel call when the server has it, and resends it while the prompt is still
// listed as running.
func TestRunCleanupUsesJobsCancel(t *testing.T) {
	fastInterruptRetry(t)
	const mine = "4f0e6c1a-8d2b-4c3e-9a7f-0b1c2d3e4f5a"
	f := newFake(t)
	f.jobsCancel = true
	f.dropInterrupts = 1
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	f.onPrompt = func(f *fakeComfy, id string, _ *fakeSock) {
		f.start(id)
		cancel()
	}
	w, _ := ParseWorkflow(cleanupWorkflow)
	_, err := f.client(t).Run(ctx, w, &RunOptions{PromptID: mine})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	_, running, deleted, interrupted, cancels, _ := f.snapshot()
	if running != "" {
		t.Errorf("prompt still running after Run returned")
	}
	// One dropped cancel plus its resend. If the queue answer was cut off by the cancel, a second cleanup round
	// sends one more that finds nothing left; which one happens depends on timing.
	for _, id := range cancels {
		if id != mine {
			t.Errorf("cancel for the wrong id: %v", cancels)
		}
	}
	if len(cancels) < 2 || len(cancels) > 3 || len(deleted) != 0 || len(interrupted) != 0 {
		t.Errorf("cancels %v, deletes %v, interrupts %v", cancels, deleted, interrupted)
	}
}
