package noodlewok

import (
	"context"
	"errors"
	"fmt"
	"sort"
)

// jobsCancel values: whether the server has POST /api/jobs/{id}/cancel.
const (
	cancelUnknown int32 = iota
	cancelJobsAPI
	cancelLegacy
)

// CancelPrompt stops a prompt whether it's waiting in the queue or running, on any server version. It reports
// whether there was anything to cancel right then: a finished or unknown id gives false, not an error.
//
// On ComfyUI 0.26.0 and newer it uses the jobs API's cancel call, which checks and acts on the server in one
// step, so it can't stop another prompt that started in the meantime. On older servers it takes the prompt off
// the queue with POST /api/queue and, if /api/queue lists it as running, interrupts it by id. Servers older than
// 0.3.57 ignore the id on /api/interrupt and stop whatever runs, so there is a small window where a prompt that
// just started could be hit. A 404 or 405 from the jobs cancel call for a UUID prompt id switches this client to
// the older calls for good.
//
// On servers that check the id (0.26.0 and newer, or 0.3.57 and newer on the older calls), a running prompt is
// waited on: CancelPrompt returns once the server no longer lists it as running, resending the cancel meanwhile
// (ComfyUI lists a prompt as running a moment before it can be interrupted). That wait is capped at about 5s and
// ends early with ctx. A node that doesn't check for interrupts (a long VAE decode, say) keeps the prompt
// running, so the call then takes the full 5s. Older servers get a single interrupt and no wait.
//
// A true result means the server took the cancel; the prompt's history shows it as interrupted when it was
// already running. An error doesn't mean nothing was cancelled: a later step may have failed after an earlier
// one went through.
func (c *Client) CancelPrompt(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, errors.New("noodlewok: empty prompt id")
	}
	if c.jobsCancel.Load() != cancelLegacy {
		ok, err := c.CancelJob(ctx, id)
		switch {
		case err == nil:
			c.jobsCancel.Store(cancelJobsAPI)
			if ok {
				c.stopRunning(ctx, id, func(ctx context.Context) error { _, err := c.CancelJob(ctx, id); return err })
			}
			return ok, nil
		case errors.Is(err, ErrJobsUnsupported):
			// Only a UUID is sure to fit the route; any other id (ComfyUI takes any prompt id) can miss it on a
			// server that has the call.
			if isJobID(id) {
				c.jobsCancel.Store(cancelLegacy)
			}
		default:
			return false, err
		}
	}
	return c.cancelOld(ctx, id)
}

// cancelOld is CancelPrompt for servers without the jobs cancel call.
func (c *Client) cancelOld(ctx context.Context, id string) (bool, error) {
	q, err := c.Queue(ctx)
	if err != nil {
		return false, err
	}
	pending, running := containsPrompt(q.Pending, id), q.running(id)
	if pending {
		if err := c.DeleteFromQueue(ctx, id); err != nil {
			return false, err
		}
		// It may have started between the snapshot and the delete.
		if q, err = c.Queue(ctx); err != nil {
			return false, err
		}
		running = q.running(id)
	}
	if !running {
		return pending, nil
	}
	if err := c.Interrupt(ctx, id); err != nil {
		return false, err
	}
	// Resending only makes sense where the server checks the id; elsewhere a resend could hit the next prompt.
	if c.targetedInterrupt(ctx) {
		c.stopRunning(ctx, id, func(ctx context.Context) error { return c.Interrupt(ctx, id) })
	}
	return true, nil
}

// stopRunning waits while /queue lists the prompt as running, calling again every interruptRetry, for up to
// cleanupTimeout (less if base ends first). Errors end the wait quietly; the cancel itself already went out.
// again must only act on this prompt.
func (c *Client) stopRunning(base context.Context, id string, again func(context.Context) error) {
	ctx, cancel := context.WithTimeout(base, cleanupTimeout)
	defer cancel()
	if q, err := c.Queue(ctx); err != nil || !q.running(id) {
		return
	}
	for {
		if sleep(ctx, interruptRetry) != nil {
			return
		}
		if q, err := c.Queue(ctx); err != nil || !q.running(id) {
			return
		}
		_ = again(ctx)
	}
}

// CancelPrompts cancels several prompts, pending or running, on any server version, and returns the ids that had
// something to cancel, in the order given. Finished and unknown ids are left out, not errors. Repeated ids count
// once.
//
// Each id goes through [Client.CancelPrompt], so every cancel is checked on the server for that id alone (on
// ComfyUI 0.26.0 and newer) and a running prompt is waited on the same way. ComfyUI's batch call
// (POST /api/jobs/cancel, see [Client.CancelJobs]) only answers whether any of the ids was cancelled, which is why
// this doesn't use it: if you don't need to know which ones, CancelJobs is a single request.
//
// The order is picked from one /api/queue snapshot: pending prompts first, in the order they would run, then ids the
// snapshot didn't list, then a running one last, so stopping one doesn't hand the worker to another prompt from
// the list. If the queue moves after the snapshot, a listed prompt can still start; it's then cancelled as running.
//
// An empty id is an error before any request. If the queue snapshot fails, that error is returned as is.
// Otherwise it stops at the first failed cancel and returns the ids cancelled before it, with the error naming
// the id it failed on. As with CancelPrompt, an error doesn't prove that id wasn't cancelled.
func (c *Client) CancelPrompts(ctx context.Context, ids ...string) ([]string, error) {
	seen := make(map[string]bool, len(ids))
	var uniq []string
	for _, id := range ids {
		if id == "" {
			return nil, errors.New("noodlewok: empty prompt id")
		}
		if !seen[id] {
			seen[id] = true
			uniq = append(uniq, id)
		}
	}
	if len(uniq) == 0 {
		return []string{}, nil
	}
	q, err := c.Queue(ctx)
	if err != nil {
		return nil, err
	}
	cancelled := make(map[string]bool, len(uniq))
	for _, id := range cancelOrder(q, uniq) {
		ok, err := c.CancelPrompt(ctx, id)
		if err != nil {
			return inOrder(uniq, cancelled), fmt.Errorf("cancel %s: %w", id, err)
		}
		if ok {
			cancelled[id] = true
		}
	}
	return inOrder(uniq, cancelled), nil
}

// cancelOrder sorts ids for CancelPrompts: pending in queue order, then ids the snapshot doesn't list, then
// running ones.
func cancelOrder(q *QueueState, ids []string) []string {
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	out := make([]string, 0, len(ids))
	placed := make(map[string]bool, len(ids))
	// ComfyUI sends the pending list in heap order, not run order; the lowest number runs first.
	pending := append([]QueueItem(nil), q.Pending...)
	sort.SliceStable(pending, func(i, j int) bool { return pending[i].Number < pending[j].Number })
	for _, it := range pending {
		if want[it.PromptID] && !placed[it.PromptID] {
			placed[it.PromptID] = true
			out = append(out, it.PromptID)
		}
	}
	var running []string
	for _, id := range ids {
		switch {
		case placed[id]:
		case q.running(id):
			running = append(running, id)
		default:
			out = append(out, id)
		}
	}
	return append(out, running...)
}

func inOrder(ids []string, keep map[string]bool) []string {
	out := []string{}
	for _, id := range ids {
		if keep[id] {
			out = append(out, id)
		}
	}
	return out
}
