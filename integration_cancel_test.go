//go:build integration

package noodlewok

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"testing"
	"time"
)

// These tests need the NoodlewokSleep node from testdata/comfyui in the server's custom_nodes folder.

var sleepSeed = time.Now().UnixNano() % (1 << 30)

// sleepWorkflow runs the test sleep node. Each call gets a new seed so the server never serves it from cache.
func sleepWorkflow(t *testing.T, seconds float64) Workflow {
	t.Helper()
	sleepSeed++
	w, err := ParseWorkflow([]byte(fmt.Sprintf(
		`{"1": {"class_type": "NoodlewokSleep", "inputs": {"seconds": %g, "seed": %d}}}`, seconds, sleepSeed)))
	if err != nil {
		t.Fatal(err)
	}
	return w
}

func needSleepNode(t *testing.T, c *Client) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	info, err := c.ObjectInfoFor(ctx, "NoodlewokSleep")
	if err != nil {
		t.Fatalf("object info: %v", err)
	}
	if info == nil {
		t.Fatal("server has no NoodlewokSleep node (copy testdata/comfyui into custom_nodes)")
	}
}

// waitUntil polls cond every 100ms until it returns true or d passes.
func waitUntil(t *testing.T, d time.Duration, what string, cond func(ctx context.Context) (bool, error)) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), d)
	defer cancel()
	for {
		ok, err := cond(ctx)
		if err == nil && ok {
			return
		}
		select {
		case <-ctx.Done():
			t.Fatalf("timed out waiting for %s (last error: %v)", what, err)
		case <-time.After(100 * time.Millisecond):
		}
	}
}

// settle stops whatever is still running or queued so the next test starts on an idle server.
func settle(t *testing.T, c *Client) {
	t.Helper()
	// Repeat the clear and interrupt on every poll: an interrupt can be dropped if it lands just as a prompt
	// starts.
	waitUntil(t, 30*time.Second, "an idle queue", func(ctx context.Context) (bool, error) {
		_ = c.ClearQueue(ctx)
		_ = c.Interrupt(ctx, "")
		q, err := c.Queue(ctx)
		return err == nil && len(q.Running) == 0 && len(q.Pending) == 0, err
	})
}

func interruptedInHistory(c *Client, id string) func(ctx context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		h, err := c.HistoryFor(ctx, id)
		if err != nil || h == nil {
			return false, err
		}
		for _, m := range h.Messages() {
			if m.Event == "execution_interrupted" {
				return true, nil
			}
		}
		return false, nil
	}
}

// Cancelling Run while its prompt runs must stop the prompt on the server, not just return.
func TestIntegrationRunCancelInterruptsRunning(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := newUUID()
	var cancelledAt time.Time
	_, err := c.Run(ctx, sleepWorkflow(t, 120), &RunOptions{PromptID: id, OnEvent: func(e Event) error {
		if ev, ok := e.(Executing); ok && ev.NodeID == "1" && cancelledAt.IsZero() {
			cancelledAt = time.Now()
			cancel()
		}
		return nil
	}})
	if cancelledAt.IsZero() {
		t.Fatalf("node never started: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if d := time.Since(cancelledAt); d > 15*time.Second {
		t.Errorf("Run took %v to return after cancel", d)
	}
	waitUntil(t, 20*time.Second, "the prompt to leave the queue", func(ctx context.Context) (bool, error) {
		q, err := c.Queue(ctx)
		return err == nil && !q.has(id), err
	})
	waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, id))
}

// An OnEvent error ends Run with that error and stops the prompt the same way.
func TestIntegrationRunOnEventErrorInterrupts(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := newUUID()
	stop := errors.New("stop here")
	_, err := c.Run(ctx, sleepWorkflow(t, 120), &RunOptions{PromptID: id, OnEvent: func(e Event) error {
		if ev, ok := e.(Executing); ok && ev.NodeID == "1" {
			return stop
		}
		return nil
	}})
	if !errors.Is(err, stop) {
		t.Fatalf("want the OnEvent error, got %v", err)
	}
	waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, id))
}

// Cancelling Run while its prompt waits behind someone else's must drop it from the queue and leave the other
// prompt running.
func TestIntegrationRunCancelWhilePending(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	bg := context.Background()

	blocker, err := c.QueuePrompt(bg, sleepWorkflow(t, 120), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "the blocker to start", func(ctx context.Context) (bool, error) {
		q, err := c.Queue(ctx)
		return err == nil && q.running(blocker.PromptID), err
	})

	ctx, cancel := context.WithTimeout(bg, 2*time.Minute)
	defer cancel()
	id := newUUID()
	go func() {
		// Cancel once the server lists our prompt as pending. This ends with ctx, so it can't outlive the test.
		waitCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		for waitCtx.Err() == nil {
			if q, err := c.Queue(waitCtx); err == nil && containsPrompt(q.Pending, id) {
				cancel()
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
	}()
	_, err = c.Run(ctx, sleepWorkflow(t, 1), &RunOptions{PromptID: id})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	// A wrong interrupt takes a moment to show, so wait before checking the blocker is untouched.
	time.Sleep(2 * time.Second)
	q, err := c.Queue(bg)
	if err != nil {
		t.Fatal(err)
	}
	if q.has(id) {
		t.Errorf("cancelled prompt still queued: %+v", q)
	}
	if !q.running(blocker.PromptID) {
		t.Fatalf("cleanup stopped the other prompt: %+v", q)
	}
	if h, err := c.HistoryFor(bg, blocker.PromptID); err != nil || h != nil {
		t.Fatalf("cleanup stopped the other prompt: %+v %v", h, err)
	}
	if h, err := c.HistoryFor(bg, id); err != nil || h != nil {
		t.Errorf("cancelled prompt ran anyway: %+v %v", h, err)
	}

	// Plain DeleteFromQueue on a pending prompt.
	p2, err := c.QueuePrompt(bg, sleepWorkflow(t, 1), nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteFromQueue(bg, p2.PromptID); err != nil {
		t.Fatal(err)
	}
	if q, err = c.Queue(bg); err != nil {
		t.Fatal(err)
	}
	if q.has(p2.PromptID) || !q.running(blocker.PromptID) {
		t.Errorf("after DeleteFromQueue: %+v", q)
	}

	// A targeted interrupt for a prompt that isn't running must not touch the one that is.
	if err := c.Interrupt(bg, p2.PromptID); err != nil {
		t.Fatal(err)
	}
	time.Sleep(2 * time.Second)
	if q, err = c.Queue(bg); err != nil || !q.running(blocker.PromptID) {
		t.Fatalf("targeted interrupt hit the wrong prompt: %+v %v", q, err)
	}
	if h, err := c.HistoryFor(bg, blocker.PromptID); err != nil || h != nil {
		t.Fatalf("targeted interrupt hit the wrong prompt: %+v %v", h, err)
	}
	if err := c.Interrupt(bg, blocker.PromptID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, "the blocker to be interrupted", interruptedInHistory(c, blocker.PromptID))
}

// Ending the context must close the socket and wake a Next that's blocked waiting for events.
func TestIntegrationEventsCloseOnCancel(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	// The server sends a status right after connecting; after that an idle socket stays quiet.
	if e, err := s.Next(); err != nil {
		t.Fatal(err)
	} else if _, ok := e.(Status); !ok {
		t.Fatalf("first event %T", e)
	}
	done := make(chan error, 1)
	go func() {
		for {
			if _, err := s.Next(); err != nil {
				done <- err
				return
			}
		}
	}()
	// Most likely Next is blocked by now; the check holds either way.
	time.Sleep(300 * time.Millisecond)
	cancel()
	select {
	case err := <-done:
		if !errors.Is(err, ErrStreamClosed) {
			t.Errorf("want ErrStreamClosed, got %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Next still blocked 5s after cancel")
	}
	if err := s.Close(); err != nil {
		t.Errorf("second Close: %v", err)
	}
}

// Cancelling at any point, including while the queue request is in flight, must not leave the prompt queued or
// let it run on after Run returned.
func TestIntegrationRunCancelAnyTime(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	bg := context.Background()
	reached := 0
	var delays []time.Duration
	for ms := 0; ms <= 45; ms++ {
		if ms <= 10 || ms%5 == 0 {
			delays = append(delays, time.Duration(ms)*time.Millisecond)
		}
	}
	for _, delay := range delays {
		id := newUUID()
		ctx, cancel := context.WithCancel(bg)
		timer := time.AfterFunc(delay, cancel)
		_, err := c.Run(ctx, sleepWorkflow(t, 60), &RunOptions{PromptID: id})
		timer.Stop()
		cancel()
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("delay %v: want context.Canceled, got %v", delay, err)
		}
		// Give a late queue request time to land, then make sure nothing of ours is left.
		time.Sleep(time.Second)
		q, err := c.Queue(bg)
		if err != nil {
			t.Fatal(err)
		}
		if q.has(id) {
			t.Fatalf("delay %v: prompt left behind in the queue: %+v", delay, q)
		}
		if h, err := c.HistoryFor(bg, id); err != nil {
			t.Fatal(err)
		} else if h != nil {
			ok, _ := interruptedInHistory(c, id)(bg)
			if !ok {
				t.Fatalf("delay %v: prompt finished without being interrupted: %+v", delay, h.Raw["status"])
			}
			reached++
		}
	}
	t.Logf("%d of %d cancelled runs reached the server", reached, len(delays))
	if reached == 0 {
		t.Fatal("no cancelled run reached the server, so this test checked nothing")
	}
}

// cancelAtPrompt cancels a context at a chosen point around the POST /prompt call.
type cancelAtPrompt struct {
	base   http.RoundTripper
	when   string // "before", "lost" (the server got it, the answer is lost) or "after"
	cancel context.CancelFunc
}

func (rt *cancelAtPrompt) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method != http.MethodPost || req.URL.Path != "/api/prompt" {
		return rt.base.RoundTrip(req)
	}
	switch rt.when {
	case "before":
		rt.cancel()
		return nil, context.Canceled
	case "lost":
		// Deliver the request no matter what, then act as if the connection died before the answer arrived.
		resp, err := rt.base.RoundTrip(req.WithContext(context.WithoutCancel(req.Context())))
		if err == nil {
			resp.Body.Close()
		}
		rt.cancel()
		return nil, context.Canceled
	default:
		resp, err := rt.base.RoundTrip(req)
		rt.cancel()
		return resp, err
	}
}

// Cancelling around the queue request itself, including when the server got the prompt but the answer never
// came back, must not leave the prompt queued or let it run on.
func TestIntegrationRunCancelDuringQueueRequest(t *testing.T) {
	base := itClient(t)
	needSleepNode(t, base)
	settle(t, base)
	defer settle(t, base)
	bg := context.Background()
	for _, when := range []string{"before", "lost", "after"} {
		t.Run(when, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(bg, time.Minute)
			defer cancel()
			rt := &cancelAtPrompt{base: http.DefaultTransport, when: when, cancel: cancel}
			c, err := New(base.BaseURL().String(), WithHTTPClient(&http.Client{Transport: rt}))
			if err != nil {
				t.Fatal(err)
			}
			id := newUUID()
			if _, err := c.Run(ctx, sleepWorkflow(t, 60), &RunOptions{PromptID: id}); !errors.Is(err, context.Canceled) {
				t.Fatalf("want context.Canceled, got %v", err)
			}
			waitUntil(t, 20*time.Second, "the prompt to be gone from the queue", func(ctx context.Context) (bool, error) {
				q, err := base.Queue(ctx)
				return err == nil && !q.has(id), err
			})
			h, err := base.HistoryFor(bg, id)
			if err != nil {
				t.Fatal(err)
			}
			if when == "before" && h != nil {
				t.Fatalf("prompt reached the server though the request was never sent: %+v", h.Raw["status"])
			}
			if h != nil {
				if ok, _ := interruptedInHistory(base, id)(bg); !ok {
					t.Fatalf("prompt finished without being interrupted: %+v", h.Raw["status"])
				}
			}
		})
	}
}

// CancelPrompt drops a pending prompt without touching the one in front of it and stops a running one. Finished
// and unknown ids give false. It also stops a prompt cancelled the moment the server lists it as running, when
// a single interrupt can be dropped. The legacy variant forces the path older servers take (queue delete plus a
// targeted interrupt).
func TestIntegrationCancelPrompt(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "jobs API"
		if legacy {
			name = "old calls"
		}
		t.Run(name, func(t *testing.T) {
			c := itClient(t)
			needSleepNode(t, c)
			settle(t, c)
			defer settle(t, c)
			if legacy {
				c.jobsCancel.Store(cancelLegacy)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			blocker, err := c.QueuePrompt(ctx, sleepWorkflow(t, 120), nil)
			if err != nil {
				t.Fatal(err)
			}
			waiting, err := c.QueuePrompt(ctx, sleepWorkflow(t, 1), nil)
			if err != nil {
				t.Fatal(err)
			}
			waitUntil(t, 30*time.Second, "the blocker to be listed as running", func(ctx context.Context) (bool, error) {
				q, err := c.Queue(ctx)
				return err == nil && q.running(blocker.PromptID), err
			})

			ok, err := c.CancelPrompt(ctx, waiting.PromptID)
			if err != nil || !ok {
				t.Fatalf("cancel pending: %v %v", ok, err)
			}
			time.Sleep(2 * time.Second)
			q, err := c.Queue(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if q.has(waiting.PromptID) || !q.running(blocker.PromptID) {
				t.Fatalf("after cancelling the pending prompt: %+v", q)
			}
			if h, err := c.HistoryFor(ctx, blocker.PromptID); err != nil || h != nil {
				t.Fatalf("cancelling the pending prompt stopped the running one: %+v %v", h, err)
			}

			ok, err = c.CancelPrompt(ctx, blocker.PromptID)
			if err != nil || !ok {
				t.Fatalf("cancel running: %v %v", ok, err)
			}
			if q, err := c.Queue(ctx); err != nil || q.running(blocker.PromptID) {
				t.Fatalf("still running after CancelPrompt returned: %+v %v", q, err)
			}
			waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, blocker.PromptID))
			if legacy && c.jobsCancel.Load() != cancelLegacy {
				t.Errorf("legacy path switched to the jobs API")
			}
			if !legacy && c.jobsCancel.Load() != cancelJobsAPI {
				t.Errorf("server's jobs cancel call wasn't used")
			}

			if ok, err := c.CancelPrompt(ctx, blocker.PromptID); err != nil || ok {
				t.Errorf("cancel finished prompt: %v %v", ok, err)
			}
			if ok, err := c.CancelPrompt(ctx, newUUID()); err != nil || ok {
				t.Errorf("cancel unknown prompt: %v %v", ok, err)
			}
			if h, err := c.HistoryFor(ctx, waiting.PromptID); err != nil || h != nil {
				t.Errorf("cancelled pending prompt ran anyway: %+v %v", h, err)
			}

			// Right as it starts.
			fresh, err := c.QueuePrompt(ctx, sleepWorkflow(t, 60), nil)
			if err != nil {
				t.Fatal(err)
			}
			pollCtx, stopPoll := context.WithTimeout(ctx, 30*time.Second)
			for {
				if q, err := c.Queue(pollCtx); err == nil && q.running(fresh.PromptID) {
					break
				}
				if pollCtx.Err() != nil {
					stopPoll()
					t.Fatal("the fresh prompt never started")
				}
				time.Sleep(10 * time.Millisecond)
			}
			stopPoll()
			ok, err = c.CancelPrompt(ctx, fresh.PromptID)
			if err != nil || !ok {
				t.Fatalf("cancel right as it starts: %v %v", ok, err)
			}
			if q, err := c.Queue(ctx); err != nil || q.running(fresh.PromptID) {
				t.Fatalf("still running after CancelPrompt returned: %+v %v", q, err)
			}
			waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, fresh.PromptID))
		})
	}
}

// CancelPrompts takes several pending prompts off the queue and stops the running one, leaving a prompt that
// wasn't listed alone. It reports exactly the ids it cancelled, in the order given.
func TestIntegrationCancelPrompts(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		name := "jobs API"
		if legacy {
			name = "old calls"
		}
		t.Run(name, func(t *testing.T) {
			c := itClient(t)
			needSleepNode(t, c)
			settle(t, c)
			defer settle(t, c)
			if legacy {
				c.jobsCancel.Store(cancelLegacy)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()

			blocker, err := c.QueuePrompt(ctx, sleepWorkflow(t, 120), nil)
			if err != nil {
				t.Fatal(err)
			}
			var waiting []string
			for i := 0; i < 3; i++ {
				p, err := c.QueuePrompt(ctx, sleepWorkflow(t, 1), nil)
				if err != nil {
					t.Fatal(err)
				}
				waiting = append(waiting, p.PromptID)
			}
			waitUntil(t, 30*time.Second, "the blocker to be listed as running", func(ctx context.Context) (bool, error) {
				q, err := c.Queue(ctx)
				return err == nil && q.running(blocker.PromptID), err
			})

			unknown := newUUID()
			got, err := c.CancelPrompts(ctx, blocker.PromptID, waiting[2], unknown, waiting[0])
			if err != nil {
				t.Fatal(err)
			}
			if want := []string{blocker.PromptID, waiting[2], waiting[0]}; !reflect.DeepEqual(got, want) {
				t.Fatalf("cancelled %v, want %v", got, want)
			}
			q, err := c.Queue(ctx)
			if err != nil {
				t.Fatal(err)
			}
			if q.has(blocker.PromptID) || q.has(waiting[0]) || q.has(waiting[2]) {
				t.Fatalf("a cancelled prompt is still queued or running: %+v", q)
			}
			waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, blocker.PromptID))
			// The one left out runs to the end.
			waitUntil(t, 30*time.Second, "the unlisted prompt to finish", jobStatusIs(c, waiting[1], JobCompleted))
			for _, id := range []string{waiting[0], waiting[2]} {
				if h, err := c.HistoryFor(ctx, id); err != nil || h != nil {
					t.Errorf("cancelled pending prompt %s ran anyway: %+v %v", id, h, err)
				}
			}
			if legacy && c.jobsCancel.Load() != cancelLegacy {
				t.Errorf("legacy path switched to the jobs API")
			}
			if !legacy && c.jobsCancel.Load() != cancelJobsAPI {
				t.Errorf("server's jobs cancel call wasn't used")
			}
			if got, err := c.CancelPrompts(ctx, blocker.PromptID, unknown); err != nil || len(got) != 0 {
				t.Errorf("cancel finished and unknown prompts: %v %v", got, err)
			}
		})
	}
}
