//go:build integration

package noodlewok

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

// lateQueueRequest holds back POST /prompt so it reaches the server only after cleanup's first pass. The
// request looks lost to the client (the context is cancelled and no answer comes back), and the held request is
// sent once cleanup's first /queue check has its answer. That puts it on the server between the two passes,
// which is the case the second pass is there for.
type lateQueueRequest struct {
	base   http.RoundTripper
	cancel context.CancelFunc

	mu        sync.Mutex
	held      *http.Request
	heldBody  []byte
	delivered bool
	status    int
	sendErr   error
	log       []string // cleanup's requests in order, plus "late prompt" where the held request landed
}

func (rt *lateQueueRequest) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.Method == http.MethodPost && req.URL.Path == "/api/prompt" {
		body, err := io.ReadAll(req.Body)
		req.Body.Close()
		if err != nil {
			return nil, err
		}
		rt.mu.Lock()
		rt.held, rt.heldBody = req, body
		rt.mu.Unlock()
		rt.cancel()
		return nil, context.Canceled
	}
	if req.URL.Path != "/api/queue" && req.URL.Path != "/api/interrupt" {
		return rt.base.RoundTrip(req)
	}
	resp, err := rt.base.RoundTrip(req)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	rt.log = append(rt.log, req.Method+" "+req.URL.Path)
	if req.Method == http.MethodGet && req.URL.Path == "/api/queue" && rt.held != nil && !rt.delivered {
		// Cleanup's first check is done. Land the held request now, before cleanup gets this answer, so it is
		// on the server when the second pass starts.
		rt.delivered = true
		late, lerr := http.NewRequestWithContext(context.Background(), http.MethodPost, rt.held.URL.String(),
			bytes.NewReader(rt.heldBody))
		if lerr == nil {
			late.Header = rt.held.Header.Clone()
			var lresp *http.Response
			if lresp, lerr = rt.base.RoundTrip(late); lerr == nil {
				rt.status = lresp.StatusCode
				lresp.Body.Close()
			}
		}
		rt.sendErr = lerr
		rt.log = append(rt.log, "late prompt")
	}
	return resp, err
}

// A queue request that reaches the server after cleanup's first pass must still be taken off the queue by the
// second pass: it never runs, no interrupt goes out (it was never running), and the prompt in front of it keeps
// running.
func TestIntegrationRunLateQueueRequest(t *testing.T) {
	base := itClient(t)
	needSleepNode(t, base)
	settle(t, base)
	defer settle(t, base)
	bg := context.Background()

	blocker, err := base.QueuePrompt(bg, sleepWorkflow(t, 120), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "the blocker to start", func(ctx context.Context) (bool, error) {
		q, err := base.Queue(ctx)
		return err == nil && q.running(blocker.PromptID), err
	})

	ctx, cancel := context.WithTimeout(bg, time.Minute)
	defer cancel()
	rt := &lateQueueRequest{base: http.DefaultTransport, cancel: cancel}
	c, err := New(base.BaseURL().String(), WithHTTPClient(&http.Client{Transport: rt}))
	if err != nil {
		t.Fatal(err)
	}
	id := newUUID()
	if _, err := c.Run(ctx, sleepWorkflow(t, 1), &RunOptions{PromptID: id}); !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}

	rt.mu.Lock()
	log := fmt.Sprint(rt.log)
	delivered, status, sendErr := rt.delivered, rt.status, rt.sendErr
	rt.mu.Unlock()
	if !delivered || sendErr != nil || status != http.StatusOK {
		t.Fatalf("held queue request not accepted by the server (status %d, err %v), so this test checked nothing; log %s",
			status, sendErr, log)
	}
	// One pass, the late request, then the second pass. Nothing else, and in particular no interrupt.
	if want := "[POST /api/queue GET /api/queue late prompt POST /api/queue GET /api/queue]"; log != want {
		t.Errorf("cleanup requests %s, want %s", log, want)
	}

	// A wrong interrupt or a late start takes a moment to show.
	time.Sleep(2 * time.Second)
	q, err := base.Queue(bg)
	if err != nil {
		t.Fatal(err)
	}
	if q.has(id) {
		t.Errorf("late prompt %s left in the queue", id)
	}
	if !q.running(blocker.PromptID) {
		t.Fatalf("cleanup stopped the other prompt %s", blocker.PromptID)
	}
	if h, err := base.HistoryFor(bg, blocker.PromptID); err != nil || h != nil {
		t.Fatalf("cleanup stopped the other prompt: %+v %v", h, err)
	}
	if h, err := base.HistoryFor(bg, id); err != nil || h != nil {
		t.Errorf("late prompt ran anyway: %+v %v", h, err)
	}
}
