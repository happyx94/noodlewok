//go:build integration

package noodlewok

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// noUpgrade refuses websocket upgrades the way a proxy without websocket support would, so Run has to poll.
type noUpgrade struct {
	base    http.RoundTripper
	refused atomic.Int32
}

func (rt *noUpgrade) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.EqualFold(req.Header.Get("Upgrade"), "websocket") {
		rt.refused.Add(1)
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Status:     "403 Forbidden",
			Proto:      "HTTP/1.1",
			ProtoMajor: 1,
			ProtoMinor: 1,
			Header:     http.Header{},
			Body:       io.NopCloser(strings.NewReader("")),
			Request:    req,
		}, nil
	}
	return rt.base.RoundTrip(req)
}

// pollingClient talks to the same server as itClient but can't open a websocket.
func pollingClient(t *testing.T) (*Client, *noUpgrade) {
	t.Helper()
	base := itClient(t)
	rt := &noUpgrade{base: http.DefaultTransport}
	c, err := New(base.BaseURL().String(), WithHTTPClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	return c, rt
}

func checkPolled(t *testing.T, rt *noUpgrade, events int) {
	t.Helper()
	if rt.refused.Load() == 0 {
		t.Fatal("Run never tried the websocket, so this didn't test the polling path")
	}
	if events != 0 {
		t.Fatalf("got %d websocket events with the socket refused", events)
	}
}

// Without a websocket, Run still finishes by polling history.
func TestIntegrationPollingRunCompletes(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	pc, rt := pollingClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	events := 0
	h, err := pc.Run(ctx, sleepWorkflow(t, 1), &RunOptions{PollInterval: 200 * time.Millisecond,
		OnEvent: func(Event) error { events++; return nil }})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Completed() {
		t.Fatalf("history entry not completed: %+v", h)
	}
	checkPolled(t, rt, events)
}

// Cancelling a polling Run while its prompt runs must still stop the prompt on the server.
func TestIntegrationPollingRunCancelInterruptsRunning(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	pc, rt := pollingClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := newUUID()
	var cancelledAt atomic.Int64
	go func() {
		// Cancel as soon as the server lists the prompt as running, which is also the moment an interrupt is
		// most likely to be dropped.
		waitCtx, stop := context.WithTimeout(ctx, 30*time.Second)
		defer stop()
		for waitCtx.Err() == nil {
			if q, err := c.Queue(waitCtx); err == nil && q.running(id) {
				cancelledAt.Store(time.Now().UnixNano())
				cancel()
				return
			}
			time.Sleep(50 * time.Millisecond)
		}
	}()
	events := 0
	_, err := pc.Run(ctx, sleepWorkflow(t, 120), &RunOptions{PromptID: id,
		OnEvent: func(Event) error { events++; return nil }})
	at := cancelledAt.Load()
	if at == 0 {
		t.Fatalf("prompt never started: %v", err)
	}
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if d := time.Since(time.Unix(0, at)); d > 15*time.Second {
		t.Errorf("Run took %v to return after cancel", d)
	}
	checkPolled(t, rt, events)
	waitUntil(t, 20*time.Second, "the prompt to leave the queue", func(ctx context.Context) (bool, error) {
		q, err := c.Queue(ctx)
		return err == nil && !q.has(id), err
	})
	waitUntil(t, 20*time.Second, "an interrupted history entry", interruptedInHistory(c, id))
}

// Cancelling a polling Run while its prompt waits behind another must drop it and leave the other one running.
func TestIntegrationPollingRunCancelWhilePending(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	pc, rt := pollingClient(t)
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
	events := 0
	_, err = pc.Run(ctx, sleepWorkflow(t, 1), &RunOptions{PromptID: id,
		OnEvent: func(Event) error { events++; return nil }})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	checkPolled(t, rt, events)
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
	if err := c.Interrupt(bg, blocker.PromptID); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 20*time.Second, "the blocker to be interrupted", interruptedInHistory(c, blocker.PromptID))
}

// When someone else interrupts the prompt, a polling Run sees it in history and returns ExecutionInterrupted.
func TestIntegrationPollingRunInterruptedElsewhere(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)
	pc, rt := pollingClient(t)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	id := newUUID()
	go func() {
		// Keep interrupting until the prompt is gone: one sent right as it starts can be dropped.
		waitCtx, stop := context.WithTimeout(ctx, 60*time.Second)
		defer stop()
		seen := false
		for waitCtx.Err() == nil {
			q, err := c.Queue(waitCtx)
			if err == nil && q.running(id) {
				seen = true
				_ = c.Interrupt(waitCtx, id)
			} else if err == nil && seen && !q.has(id) {
				return
			}
			time.Sleep(200 * time.Millisecond)
		}
	}()
	events := 0
	start := time.Now()
	_, err := pc.Run(ctx, sleepWorkflow(t, 120), &RunOptions{PromptID: id, PollInterval: 500 * time.Millisecond,
		OnEvent: func(Event) error { events++; return nil }})
	var ie *ExecutionInterrupted
	if !errors.As(err, &ie) {
		t.Fatalf("want *ExecutionInterrupted, got %v", err)
	}
	if ie.PromptID != id {
		t.Errorf("interrupted prompt id %q, want %q", ie.PromptID, id)
	}
	if d := time.Since(start); d > 60*time.Second {
		t.Errorf("Run took %v to notice the interrupt", d)
	}
	checkPolled(t, rt, events)
}
