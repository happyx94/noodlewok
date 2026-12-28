package noodlewok

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func setCleanupTimes(t *testing.T, budget, timeout, settle time.Duration) {
	t.Helper()
	obudget, otimeout, osettle := cleanupBudget, cleanupTimeout, cleanupSettle
	cleanupBudget, cleanupTimeout, cleanupSettle = budget, timeout, settle
	t.Cleanup(func() { cleanupBudget, cleanupTimeout, cleanupSettle = obudget, otimeout, osettle })
}

var cleanupWorkflow = []byte(`{"1": {"class_type": "SaveImage", "inputs": {}}}`)

// A server that stops answering during cleanup can't hold up Run past the cleanup budget, even though each
// single call would be allowed to wait much longer.
func TestRunCleanupStopsAtBudget(t *testing.T) {
	setCleanupTimes(t, 300*time.Millisecond, 5*time.Second, 10*time.Millisecond)
	var deletes atomic.Int32
	release := make(chan struct{})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/ws" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		// Reading the body first lets the server notice when the client hangs up.
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case r.URL.Path == "/api/prompt":
			// Cancel while the queue request is out, so cleanup surely runs.
			cancel()
		case r.URL.Path == "/api/queue" && r.Method == http.MethodPost,
			r.URL.Path == "/api/jobs/mine/cancel" && r.Method == http.MethodPost:
			deletes.Add(1)
		}
		// Everything hangs until the client gives up.
		select {
		case <-r.Context().Done():
		case <-release:
		}
	}))
	defer srv.Close()
	defer close(release) // runs before srv.Close, which waits for handlers
	c, _ := New(srv.URL)
	w, _ := ParseWorkflow(cleanupWorkflow)
	start := time.Now()
	_, err := c.Run(ctx, w, &RunOptions{PromptID: "mine"})
	took := time.Since(start)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("want context.Canceled, got %v", err)
	}
	if deletes.Load() < 1 {
		t.Fatal("cleanup never tried to cancel the prompt")
	}
	if took < cleanupBudget {
		t.Fatalf("Run took %v, less than the cleanup budget: cleanup didn't wait on the hung server", took)
	}
	// Without the budget this would take 20s.
	if took > 2*time.Second {
		t.Fatalf("Run took %v, cleanup ignored its budget", took)
	}
}

// Resending the interrupt also stops at the budget, on a server that keeps listing the prompt as running.
func TestRunCleanupInterruptResendStopsAtBudget(t *testing.T) {
	setCleanupTimes(t, 300*time.Millisecond, 5*time.Second, 10*time.Millisecond)
	old := interruptRetry
	interruptRetry = 20 * time.Millisecond
	defer func() { interruptRetry = old }()
	var interrupts atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		switch {
		case r.URL.Path == "/ws":
			w.WriteHeader(http.StatusNotFound)
		case r.URL.Path == "/api/prompt":
			io.WriteString(w, `{"prompt_id": "mine", "number": 1, "node_errors": {}}`)
		case r.URL.Path == "/api/system_stats":
			io.WriteString(w, `{"system": {"comfyui_version": "0.3.57"}, "devices": []}`)
		case r.URL.Path == "/api/interrupt":
			interrupts.Add(1)
			io.WriteString(w, `{}`)
		case r.URL.Path == "/api/queue" && r.Method == http.MethodGet:
			io.WriteString(w, `{"queue_running": [[1, "mine", {}, {}, []]], "queue_pending": []}`)
		case r.URL.Path == "/api/history/mine":
			io.WriteString(w, `{}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	w, _ := ParseWorkflow(cleanupWorkflow)
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, err := c.Run(ctx, w, &RunOptions{PromptID: "mine"})
	took := time.Since(start)
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("want context.DeadlineExceeded, got %v", err)
	}
	if n := interrupts.Load(); n < 2 {
		t.Fatalf("interrupts = %d, want resends", n)
	}
	// 200ms of running, then at most the 300ms budget. Without it the resend loop alone would run 5s.
	if took > 2*time.Second {
		t.Fatalf("Run took %v, interrupt resend ignored the cleanup budget", took)
	}
}

// A 4xx from /prompt means the request was turned away, so cleanup makes one pass with no wait. A 5xx (say a
// proxy timing out) leaves it unknown whether the prompt got through, so cleanup waits and checks twice.
func TestRunCleanupAfterQueueError(t *testing.T) {
	setCleanupTimes(t, 10*time.Second, 5*time.Second, time.Second)
	for _, tc := range []struct {
		status  int
		deletes int32
		slow    bool
	}{{http.StatusForbidden, 1, false}, {http.StatusRequestEntityTooLarge, 1, false}, {http.StatusBadGateway, 2, true}} {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			var deletes atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				switch {
				case r.URL.Path == "/ws":
					w.WriteHeader(http.StatusNotFound)
				case r.URL.Path == "/api/prompt":
					w.WriteHeader(tc.status)
					io.WriteString(w, "nope")
				case r.URL.Path == "/api/queue" && r.Method == http.MethodPost:
					deletes.Add(1)
					io.WriteString(w, `{}`)
				case r.URL.Path == "/api/queue":
					io.WriteString(w, `{"queue_running": [], "queue_pending": []}`)
				default:
					io.WriteString(w, `{}`)
				}
			}))
			defer srv.Close()
			c, _ := New(srv.URL)
			w, _ := ParseWorkflow(cleanupWorkflow)
			start := time.Now()
			_, err := c.Run(context.Background(), w, &RunOptions{PromptID: "mine"})
			took := time.Since(start)
			var he *HTTPError
			if !errors.As(err, &he) || he.StatusCode != tc.status {
				t.Fatalf("want HTTPError %d, got %v", tc.status, err)
			}
			if n := deletes.Load(); n != tc.deletes {
				t.Errorf("deletes = %d, want %d", n, tc.deletes)
			}
			if !tc.slow && took >= cleanupSettle {
				t.Errorf("4xx cleanup waited: took %v", took)
			}
			if tc.slow && took < 2*cleanupSettle {
				t.Errorf("5xx cleanup didn't wait between checks: took %v", took)
			}
		})
	}
}
