package noodlewok

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

var (
	connectTimeout     = 10 * time.Second
	cleanupTimeout     = 5 * time.Second
	cleanupBudget      = 10 * time.Second
	cleanupSettle      = 300 * time.Millisecond
	interruptRetry     = 500 * time.Millisecond
	socketHistoryCheck = 10 * time.Second
	pingInterval       = 20 * time.Second
	transientRetries   = 3
	retryWait          = 500 * time.Millisecond
)

// Stream is an open websocket from [Client.Events]. Call [Stream.Next] in a loop and [Stream.Close] when done.
type Stream struct {
	conn      *wsConn
	eof       bool
	stop      chan struct{}
	cancel    context.CancelFunc
	closeOnce sync.Once
	stopCtx   func() bool
}

// Events opens the websocket for this client's id. The socket closes when ctx ends or [Stream.Close] is called.
// It returns an error wrapping [ErrWebSocketUnsupported] when the server or a proxy refuses the upgrade.
//
// The server keeps one socket per client id: a second socket with the same id silently replaces the first,
// which then gets no more events. Open it once per client. [Client.Run] uses its own id, so it doesn't
// interfere. The server sends prompt events to the socket whose client id queued the prompt, so prompts queued
// with [Client.QueuePrompt] on this client show up here.
func (c *Client) Events(ctx context.Context) (*Stream, error) {
	return c.events(ctx, c.clientID)
}

func (c *Client) events(ctx context.Context, socketID string) (*Stream, error) {
	q := url.Values{}
	q.Set("clientId", socketID)
	u := c.url([]string{"ws"}, q)
	// The request context lives as long as the socket: the transport may tie the upgraded connection to it.
	// A timer bounds only the handshake.
	sctx, cancel := context.WithCancel(ctx)
	req, err := c.newRequest(sctx, http.MethodGet, u, nil)
	if err != nil {
		cancel()
		return nil, err
	}
	timer := time.AfterFunc(connectTimeout, cancel)
	conn, err := dialWS(sctx, c.hc, req)
	fired := !timer.Stop()
	if err != nil || fired {
		if conn != nil {
			conn.Close()
		}
		cancel()
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if fired {
			return nil, fmt.Errorf("noodlewok: websocket handshake timed out: %w", context.DeadlineExceeded)
		}
		return nil, err
	}
	s := &Stream{conn: conn, stop: make(chan struct{}), cancel: cancel}
	go conn.pingLoop(pingInterval, s.stop)
	// The callback must not touch s.stopCtx: if ctx is already done it runs at once, while this line still
	// writes the field.
	s.stopCtx = context.AfterFunc(ctx, func() { s.closeConn() })
	return s, nil
}

// Next blocks until the next event. It returns io.EOF when the server closed the socket, and an error when
// the connection broke or the stream was closed.
func (s *Stream) Next() (Event, error) {
	for {
		if s.eof {
			return nil, io.EOF
		}
		op, data, err := s.conn.readMessage()
		if err != nil {
			select {
			case <-s.stop:
				return nil, ErrStreamClosed
			default:
			}
			if errors.Is(err, io.EOF) {
				s.eof = true
				return nil, io.EOF
			}
			return nil, err
		}
		if op == opBinary {
			return ParseBinaryEvent(data), nil
		}
		if ev := ParseTextEvent(data); ev != nil {
			return ev, nil
		}
	}
}

// ErrStreamClosed is returned by [Stream.Next] after [Stream.Close] or when the stream's context ended.
var ErrStreamClosed = errors.New("noodlewok: stream closed")

// Close closes the socket. It is safe to call more than once and from another goroutine than Next. Only the
// call that actually closed the socket returns its error; later calls, or a Close after the context already
// closed the stream, return nil. It can block for up to about a second while it sends the close frame.
func (s *Stream) Close() error {
	err := s.closeConn()
	if s.stopCtx != nil {
		s.stopCtx()
	}
	return err
}

func (s *Stream) closeConn() error {
	var err error
	s.closeOnce.Do(func() {
		close(s.stop)
		err = s.conn.Close()
		s.cancel()
	})
	return err
}

// RunOptions tune [Client.Run].
type RunOptions struct {
	// PromptID for the prompt; a new lowercase UUID by default.
	PromptID string
	// Front puts the prompt at the front of the queue.
	Front bool
	// ExtraData adds fields to extra_data.
	ExtraData map[string]any
	// PollInterval is the slowest history poll when the websocket isn't available. Default 1s.
	PollInterval time.Duration
	// OnEvent is called for websocket events that belong to this prompt, plus queue status and node text that
	// carry no prompt id. It's called from the goroutine that called Run. Returning an error stops the run.
	OnEvent func(Event) error
}

// Run queues w, waits for it to finish and returns its history entry.
//
// Progress comes from a websocket opened for this call only. If the socket can't connect or drops, Run polls
// /history instead. It also checks history now and then while following the socket, so a silent socket can't
// stall it.
//
// If the run ends early (ctx is done, OnEvent returned an error, a network error) the prompt is removed from the
// queue, or interrupted if it's the one running, best effort (one jobs cancel call on ComfyUI 0.26.0+, see
// [Client.CancelPrompt]). That cleanup can delay the return by a few
// seconds, at most about 10s if the server stops answering. Single failed history or queue checks (a timeout,
// a 5xx from a proxy) are retried before the run gives up.
//
// If the queue request failed or was cancelled before its reply came back, the server may still have the
// prompt. Cleanup then checks for it at about 0.3s and again at about 0.6s or later, removing or interrupting
// it each time. A 4xx answer means the server (or a proxy in front of it) turned the request away, so
// cleanup makes one quick pass instead. A prompt that shows up in the queue after the last check (a request
// stuck in a slow proxy, say) can still run; check [Client.Queue] or [Client.HistoryFor] with the prompt id if
// that matters.
//
// Errors to expect: *[PromptRejected], *[ExecutionFailed], *[ExecutionInterrupted], *[PromptLost], or the
// context's error.
func (c *Client) Run(ctx context.Context, w Workflow, opts *RunOptions) (*HistoryEntry, error) {
	if opts == nil {
		opts = &RunOptions{}
	}
	id := opts.PromptID
	if id == "" {
		id = newUUID()
	}
	poll := opts.PollInterval
	if poll <= 0 {
		poll = time.Second
	}
	onEvent := opts.OnEvent
	if onEvent == nil {
		onEvent = func(Event) error { return nil }
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	socketID := newUUID()
	var events <-chan Event
	var early []Event
	if stream, err := c.events(ctx, socketID); err == nil {
		defer stream.Close()
		ch := make(chan Event, 64)
		go func() {
			defer close(ch)
			for {
				ev, err := stream.Next()
				if err != nil {
					return
				}
				select {
				case ch <- ev:
				case <-stream.stop:
					return
				}
			}
		}()
		// The server registers the socket under its id before it sends the first status, so prompts queued after
		// that reach the socket.
		var ok bool
		early, ok = awaitRegistered(ctx, ch)
		if ok {
			events = ch
		} else {
			stream.Close()
		}
	} else if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	queueUnsure := false
	h, err := func() (*HistoryEntry, error) {
		if _, err := c.queuePrompt(ctx, w, &QueueOptions{PromptID: id, Front: opts.Front, ExtraData: opts.ExtraData}, socketID); err != nil {
			// The request may have reached the server even though we didn't get the answer. A 4xx is an answer:
			// the request was turned away, so there is nothing still on its way.
			var he *HTTPError
			queueUnsure = !(errors.As(err, &he) && he.StatusCode >= 400 && he.StatusCode < 500)
			return nil, err
		}
		for _, e := range early {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := onEvent(e); err != nil {
				return nil, err
			}
		}
		if events != nil {
			if err := c.followSocket(ctx, events, id, poll, onEvent); err != nil {
				return nil, err
			}
		}
		return c.awaitHistory(ctx, id, poll)
	}()
	if err == nil {
		return h, nil
	}
	if finished(err) {
		return nil, err
	}
	c.cleanUp(ctx, id, queueUnsure)
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	return nil, err
}

func finished(err error) bool {
	var a *ExecutionFailed
	var b *ExecutionInterrupted
	var d *PromptRejected
	var e *PromptLost
	return errors.As(err, &a) || errors.As(err, &b) || errors.As(err, &d) || errors.As(err, &e)
}

func awaitRegistered(ctx context.Context, ch <-chan Event) ([]Event, bool) {
	var early []Event
	timer := time.NewTimer(connectTimeout)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return early, false
		case <-timer.C:
			return early, false
		case e, ok := <-ch:
			if !ok {
				return early, false
			}
			early = append(early, e)
			if _, isStatus := e.(Status); isStatus {
				return early, true
			}
		}
	}
}

// followSocket returns nil when the prompt finished, when history shows it done, or when the socket ended
// without saying (the caller then polls).
func (c *Client) followSocket(ctx context.Context, ch <-chan Event, id string, poll time.Duration, onEvent func(Event) error) error {
	check := socketHistoryCheck
	if poll > check {
		check = poll
	}
	missing := 0
	timer := time.NewTimer(check)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			// Every few seconds, events or not: make sure the prompt didn't finish without us hearing, or vanish
			// from the queue (a cleared queue sends no event for it).
			h, err := retrying(ctx, func() (*HistoryEntry, error) { return c.HistoryFor(ctx, id) })
			if err != nil {
				return err
			}
			if h != nil {
				if h.Completed() || h.StatusText() != "" {
					return nil
				}
				missing = 0
			} else {
				queued, err := c.isQueued(ctx, id)
				if err != nil {
					return err
				}
				if queued {
					missing = 0
				} else if missing++; missing >= 2 {
					h, err := retrying(ctx, func() (*HistoryEntry, error) { return c.HistoryFor(ctx, id) })
					if err != nil {
						return err
					}
					if h == nil {
						return &PromptLost{PromptID: id}
					}
				}
			}
			timer.Reset(check)
		case e, ok := <-ch:
			if !ok {
				return nil
			}
			if pid := e.PromptID(); pid != "" && pid != id {
				continue
			}
			// select picks at random when both are ready, so don't hand out events after ctx ended.
			if err := ctx.Err(); err != nil {
				return err
			}
			if err := onEvent(e); err != nil {
				return err
			}
			switch ev := e.(type) {
			case ExecutionSuccess:
				if ev.Prompt == id {
					return nil
				}
			case Executing:
				if ev.Done && ev.Prompt == id {
					return nil
				}
			case ExecutionError:
				if ev.PromptID() != id {
					continue
				}
				f := ExecutionFailed{}
				if ev.Failure != nil {
					f = *ev.Failure
				}
				f.PromptID = id
				return &f
			case Interrupted:
				if ev.Prompt != id {
					continue
				}
				return &ExecutionInterrupted{PromptID: id, NodeID: ev.NodeID}
			}
		}
	}
}

// awaitHistory polls until the history entry is complete. The server writes history just after it reports
// success.
func (c *Client) awaitHistory(ctx context.Context, id string, poll time.Duration) (*HistoryEntry, error) {
	wait := 50 * time.Millisecond
	missing, polls := 0, 0
	for {
		h, err := retrying(ctx, func() (*HistoryEntry, error) { return c.HistoryFor(ctx, id) })
		if err != nil {
			return nil, err
		}
		if h != nil && (h.Completed() || h.StatusText() != "") {
			if h.StatusText() == "error" {
				return nil, historyFailure(id, h)
			}
			return h, nil
		}
		// Every few polls, check the prompt is still queued. Gone from both queue and history means lost.
		if h == nil {
			polls++
			if polls%5 == 0 {
				queued, err := c.isQueued(ctx, id)
				if err != nil {
					return nil, err
				}
				if queued {
					missing = 0
				} else if missing++; missing >= 3 {
					h, err := retrying(ctx, func() (*HistoryEntry, error) { return c.HistoryFor(ctx, id) })
					if err != nil {
						return nil, err
					}
					if h == nil {
						return nil, &PromptLost{PromptID: id}
					}
					continue
				}
			}
		}
		if err := sleep(ctx, wait); err != nil {
			return nil, err
		}
		if wait *= 2; wait > poll {
			wait = poll
		}
	}
}

func (c *Client) isQueued(ctx context.Context, id string) (bool, error) {
	q, err := retrying(ctx, func() (*QueueState, error) { return c.Queue(ctx) })
	if err != nil {
		return false, err
	}
	return q.has(id), nil
}

func historyFailure(id string, h *HistoryEntry) error {
	for _, m := range h.Messages() {
		switch m.Event {
		case "execution_error":
			return failureFrom(id, m.Data)
		case "execution_interrupted":
			return &ExecutionInterrupted{PromptID: id, NodeID: str(m.Data["node_id"])}
		}
	}
	return &ExecutionFailed{PromptID: id}
}

// retrying retries transport errors and 5xx answers a few times, so one bad response doesn't end a long run.
func retrying[T any](ctx context.Context, call func() (T, error)) (T, error) {
	wait := retryWait
	for i := 0; i < transientRetries; i++ {
		v, err := call()
		if err == nil || !transient(ctx, err) {
			return v, err
		}
		if err := sleep(ctx, wait); err != nil {
			var zero T
			return zero, err
		}
		wait *= 2
	}
	return call()
}

func transient(ctx context.Context, err error) bool {
	if ctx.Err() != nil {
		return false
	}
	var he *HTTPError
	if errors.As(err, &he) {
		return he.StatusCode == 500 || he.StatusCode == 502 || he.StatusCode == 503 || he.StatusCode == 504
	}
	var ne net.Error
	if errors.As(err, &ne) && ne.Timeout() {
		return true
	}
	return errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF)
}

// cleanUp cancels the prompt. On servers with the jobs cancel call (ComfyUI 0.26.0+) that's one call the server
// checks itself, resent while the prompt is still listed as running. Otherwise it takes the prompt off the queue,
// and interrupts it only if it's the one running: older servers ignore prompt_id on /interrupt and stop whatever
// runs, so a blind interrupt could hit someone else's job. On servers that honor prompt_id it resends the
// interrupt while the prompt is still listed as running; older servers get a single interrupt. It runs even when
// ctx is already done. When the queue request may still be landing on the server, it waits a moment first and
// checks once more afterwards. All of it stops after cleanupBudget, so a server that stops answering can't hold
// up the return for long.
func (c *Client) cleanUp(ctx context.Context, id string, queueUnsure bool) {
	dctx, cancelAll := context.WithTimeout(context.WithoutCancel(ctx), cleanupBudget)
	defer cancelAll()
	call := func(f func(context.Context) error) error {
		cctx, cancel := context.WithTimeout(dctx, cleanupTimeout)
		defer cancel()
		return f(cctx)
	}
	rounds := 1
	if queueUnsure {
		rounds = 2
	}
	for i := 0; i < rounds; i++ {
		if queueUnsure && sleep(dctx, cleanupSettle) != nil {
			return
		}
		if dctx.Err() != nil {
			return
		}
		if c.jobsCancel.Load() != cancelLegacy {
			ok := false
			err := call(func(cctx context.Context) error {
				var err error
				ok, err = c.CancelJob(cctx, id)
				return err
			})
			if err == nil {
				c.jobsCancel.Store(cancelJobsAPI)
				if ok {
					c.stopRunning(dctx, id, func(cctx context.Context) error { _, err := c.CancelJob(cctx, id); return err })
				}
				continue
			}
			if errors.Is(err, ErrJobsUnsupported) && isJobID(id) {
				c.jobsCancel.Store(cancelLegacy)
			}
			// Otherwise (a timeout, a 5xx from a proxy) fall back to the older calls for this round.
		}
		_ = call(func(cctx context.Context) error { return c.DeleteFromQueue(cctx, id) })
		running := false
		_ = call(func(cctx context.Context) error {
			q, err := c.Queue(cctx)
			if err != nil {
				return err
			}
			running = q.running(id)
			return nil
		})
		if running {
			if c.targetedInterrupt(dctx) {
				c.interruptUntilStopped(dctx, id)
			} else {
				_ = call(func(cctx context.Context) error { return c.Interrupt(cctx, id) })
			}
		}
	}
}

// interruptUntilStopped interrupts the prompt and resends the interrupt while /queue still lists it as running,
// for up to cleanupTimeout in total (less if base ends first). ComfyUI lists a prompt as running a moment before
// its executor picks it up, and an interrupt that lands in that gap is dropped. Only use it on servers that
// honor prompt_id.
func (c *Client) interruptUntilStopped(base context.Context, id string) {
	dctx, cancel := context.WithTimeout(base, cleanupTimeout)
	defer cancel()
	for {
		_ = c.Interrupt(dctx, id)
		if sleep(dctx, interruptRetry) != nil {
			return
		}
		q, err := c.Queue(dctx)
		if err != nil || !q.running(id) {
			return
		}
	}
}

// targetedMinVersion is the first ComfyUI release whose /interrupt only stops the prompt named by prompt_id.
var targetedMinVersion = [3]int{0, 3, 57}

// targetedInterrupt reports whether the server honors prompt_id on /interrupt, from its version in
// /system_stats. An unknown or unreadable version counts as no. A successful answer is cached. The lock isn't
// held during the request, so a hung server can't make another cleanup wait past its budget; two cleanups at
// once may both ask, which is harmless.
func (c *Client) targetedInterrupt(base context.Context) bool {
	c.targetedMu.Lock()
	known := c.targeted
	c.targetedMu.Unlock()
	if known != 0 {
		return known == 1
	}
	ctx, cancel := context.WithTimeout(base, cleanupTimeout)
	defer cancel()
	st, err := c.SystemStats(ctx)
	if err != nil {
		return false
	}
	v := 2
	if versionAtLeast(st.ComfyUIVersion, targetedMinVersion) {
		v = 1
	}
	c.targetedMu.Lock()
	c.targeted = v
	c.targetedMu.Unlock()
	return v == 1
}

// versionAtLeast compares a "major.minor.patch" version, with an optional leading v and trailing suffix.
func versionAtLeast(v string, min [3]int) bool {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return false
	}
	var got [3]int
	for i, p := range parts {
		end := 0
		for end < len(p) && p[end] >= '0' && p[end] <= '9' {
			end++
		}
		if end == 0 {
			return false
		}
		n, err := strconv.Atoi(p[:end])
		if err != nil {
			return false
		}
		got[i] = n
	}
	for i := range got {
		if got[i] != min[i] {
			return got[i] > min[i]
		}
	}
	return true
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
