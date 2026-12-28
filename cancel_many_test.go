package noodlewok

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestCancelPrompts(t *testing.T) {
	fastInterruptRetry(t)
	ctx := context.Background()

	t.Run("jobs API", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.pending = []string{"a", "b", "c"}
		f.running = "r"
		got, err := f.client(t).CancelPrompts(ctx, "r", "c", "gone", "a", "c")
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{"r", "c", "a"}; !reflect.DeepEqual(got, want) {
			t.Errorf("cancelled %v, want %v", got, want)
		}
		pending, running, deleted, interrupted, cancels, _ := f.snapshot()
		if !reflect.DeepEqual(pending, []string{"b"}) || running != "" {
			t.Errorf("queue after: pending %v, running %q", pending, running)
		}
		// Pending first in run order, then the unlisted id, the running one last; c only once.
		if want := []string{"a", "c", "gone", "r"}; !reflect.DeepEqual(cancels, want) {
			t.Errorf("jobs cancels %v, want %v", cancels, want)
		}
		if len(deleted) != 0 || len(interrupted) != 0 {
			t.Errorf("old calls used: deletes %v, interrupts %v", deleted, interrupted)
		}
	})

	t.Run("old server", func(t *testing.T) {
		const idA, idB, idR = "0a0a0a0a-0000-4000-8000-00000000000a", "0b0b0b0b-0000-4000-8000-00000000000b",
			"0c0c0c0c-0000-4000-8000-00000000000c"
		f := newFake(t)
		f.pending = []string{idA, idB}
		f.running = idR
		c := f.client(t)
		got, err := c.CancelPrompts(ctx, idR, idB, newUUID())
		if err != nil {
			t.Fatal(err)
		}
		if want := []string{idR, idB}; !reflect.DeepEqual(got, want) {
			t.Errorf("cancelled %v, want %v", got, want)
		}
		pending, running, deleted, interrupted, _, calls := f.snapshot()
		if !reflect.DeepEqual(pending, []string{idA}) || running != "" {
			t.Errorf("queue after: pending %v, running %q", pending, running)
		}
		if !reflect.DeepEqual(deleted, []string{idB}) || len(interrupted) == 0 || interrupted[0] != idR {
			t.Errorf("deletes %v, interrupts %v", deleted, interrupted)
		}
		if calls != 1 || c.jobsCancel.Load() != cancelLegacy {
			t.Errorf("jobs calls %d, cached %d", calls, c.jobsCancel.Load())
		}
		f.mu.Lock()
		log := append([]string(nil), f.log...)
		f.mu.Unlock()
		if len(log) < 2 || log[0] != "delete:"+idB || log[1] != "interrupt:"+idR {
			t.Errorf("want the pending prompt deleted before the running one is interrupted, got %v", log)
		}
	})

	t.Run("stops at the first error", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.jobsCancelStatus = 500
		f.pending = []string{"a", "b"}
		got, err := f.client(t).CancelPrompts(ctx, "b", "a")
		var he *HTTPError
		if len(got) != 0 || !errors.As(err, &he) || he.StatusCode != 500 || !strings.HasPrefix(err.Error(), "cancel a: ") {
			t.Fatalf("want the 500 for a, got %v %v", got, err)
		}
		if _, _, _, _, _, calls := f.snapshot(); calls != 1 {
			t.Errorf("kept going after the error: %d jobs calls", calls)
		}
	})

	t.Run("returns what was done before an error", func(t *testing.T) {
		f := newFake(t)
		f.jobsCancel = true
		f.pending = []string{"a"}
		c := f.client(t)
		// The first cancel works; then the server starts failing.
		f.onCancel = func(f *fakeComfy) { f.jobsCancelStatus = 500 }
		got, err := c.CancelPrompts(ctx, "zzz", "a")
		if err == nil || !reflect.DeepEqual(got, []string{"a"}) {
			t.Fatalf("got %v %v", got, err)
		}
	})

	t.Run("no ids, empty id", func(t *testing.T) {
		f := newFake(t)
		c := f.client(t)
		if got, err := c.CancelPrompts(ctx); err != nil || got == nil || len(got) != 0 {
			t.Errorf("no ids: %v %v", got, err)
		}
		if _, err := c.CancelPrompts(ctx, "a", ""); err == nil {
			t.Error("empty id: want an error")
		}
		if _, _, _, _, _, calls := f.snapshot(); calls != 0 {
			t.Errorf("sent %d jobs calls", calls)
		}
	})
}

func TestCancelOrder(t *testing.T) {
	q := &QueueState{
		Running: []QueueItem{{Number: 1, PromptID: "r"}},
		// Heap order, as ComfyUI sends it.
		Pending: []QueueItem{{Number: 2, PromptID: "p2"}, {Number: 5, PromptID: "p5"}, {Number: -1, PromptID: "front"},
			{Number: 3, PromptID: "p3"}},
	}
	got := cancelOrder(q, []string{"r", "p5", "x", "front", "p3"})
	if want := []string{"front", "p3", "p5", "x", "r"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}

	// An id listed twice in the queue, or both pending and running, still comes out once.
	q = &QueueState{
		Running: []QueueItem{{Number: 1, PromptID: "both"}},
		Pending: []QueueItem{{Number: 4, PromptID: "twice"}, {Number: 2, PromptID: "both"}, {Number: 3, PromptID: "twice"}},
	}
	got = cancelOrder(q, []string{"twice", "both"})
	if want := []string{"both", "twice"}; !reflect.DeepEqual(got, want) {
		t.Errorf("order %v, want %v", got, want)
	}
}
