package noodlewok

import (
	"bufio"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeComfy is a small stand-in for a ComfyUI server: queue, history and a websocket per client id.
type fakeComfy struct {
	t   *testing.T
	srv *httptest.Server

	mu          sync.Mutex
	pending     []string
	running     string
	history     map[string]json.RawMessage
	sockets     map[string]*fakeSock
	deleted     []string
	interrupted []string
	// dropInterrupts makes the next n interrupts do nothing.
	dropInterrupts int
	// version is what /system_stats reports.
	version     string
	prompts     []map[string]json.RawMessage
	historyFail int
	noWS        bool
	// onPrompt runs (in its own goroutine) after /prompt accepted a prompt.
	onPrompt func(f *fakeComfy, id string, sock *fakeSock)
	// jobsCancel turns on POST /api/jobs/{id}/cancel (ComfyUI 0.26.0+). Off, the route 404s like on an old
	// server.
	jobsCancel bool
	// jobsCancelStatus, when set, is the status every jobs cancel call answers with.
	jobsCancelStatus int
	// cancels lists the ids sent to the jobs cancel call, and jobsCalls counts every call, 404s included.
	cancels   []string
	jobsCalls int
	// startOnDelete makes a queue delete find the prompt already started: it moves to running instead.
	startOnDelete bool
	// onCancel runs (with the lock held) after each jobs cancel call that answered.
	onCancel func(f *fakeComfy)
	// log has every queue delete and interrupt in order, as "delete:<id>" and "interrupt:<id>".
	log []string
}

func newFake(t *testing.T) *fakeComfy {
	f := &fakeComfy{t: t, history: map[string]json.RawMessage{}, sockets: map[string]*fakeSock{}, version: "0.50.0"}
	mux := http.NewServeMux()
	mux.HandleFunc("/ws", f.ws)
	mux.HandleFunc("/api/prompt", f.prompt)
	mux.HandleFunc("/api/queue", f.queue)
	mux.HandleFunc("/api/interrupt", f.interrupt)
	mux.HandleFunc("/api/system_stats", func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		v := f.version
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]any{"system": map[string]any{"comfyui_version": v}, "devices": []any{}})
	})
	mux.HandleFunc("/api/jobs/", f.cancelJob)
	mux.HandleFunc("/api/history/", f.historyOne)
	mux.HandleFunc("/api/history", f.historyAll)
	f.srv = httptest.NewServer(mux)
	t.Cleanup(f.close)
	return f
}

func (f *fakeComfy) close() {
	f.mu.Lock()
	for _, s := range f.sockets {
		s.conn.Close()
	}
	f.mu.Unlock()
	f.srv.Close()
}

func (f *fakeComfy) client(t *testing.T, opts ...Option) *Client {
	c, err := New(f.srv.URL, opts...)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func (f *fakeComfy) prompt(w http.ResponseWriter, r *http.Request) {
	var body map[string]json.RawMessage
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		http.Error(w, err.Error(), 400)
		return
	}
	id := str(body["prompt_id"])
	if id == "" {
		id = newUUID()
	}
	f.mu.Lock()
	f.prompts = append(f.prompts, body)
	f.pending = append(f.pending, id)
	sock := f.sockets[str(body["client_id"])]
	cb := f.onPrompt
	f.mu.Unlock()
	fmt.Fprintf(w, `{"prompt_id": %q, "number": 1, "node_errors": {}}`, id)
	if cb != nil {
		go cb(f, id, sock)
	}
}

// start moves a prompt from pending to running.
func (f *fakeComfy) start(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removePending(id)
	f.running = id
}

// finish records history for a prompt and takes it off the queue.
func (f *fakeComfy) finish(id string, entry string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removePending(id)
	if f.running == id {
		f.running = ""
	}
	f.history[id] = json.RawMessage(entry)
}

func (f *fakeComfy) drop(id string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removePending(id)
	if f.running == id {
		f.running = ""
	}
}

func (f *fakeComfy) removePending(id string) {
	out := f.pending[:0]
	for _, p := range f.pending {
		if p != id {
			out = append(out, p)
		}
	}
	f.pending = out
}

func (f *fakeComfy) queue(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.Method == http.MethodPost {
		var body struct {
			Delete []string `json:"delete"`
			Clear  bool     `json:"clear"`
		}
		_ = json.NewDecoder(r.Body).Decode(&body)
		for _, id := range body.Delete {
			f.deleted = append(f.deleted, id)
			f.log = append(f.log, "delete:"+id)
			if f.startOnDelete && containsString(f.pending, id) {
				f.running = id
			}
			f.removePending(id)
		}
		if body.Clear {
			f.pending = nil
		}
		return
	}
	item := func(id string) []any { return []any{1, id, map[string]any{}, map[string]any{}, []string{}} }
	running := []any{}
	if f.running != "" {
		running = append(running, item(f.running))
	}
	pending := []any{}
	for _, p := range f.pending {
		pending = append(pending, item(p))
	}
	_ = json.NewEncoder(w).Encode(map[string]any{"queue_running": running, "queue_pending": pending})
}

func (f *fakeComfy) interrupt(w http.ResponseWriter, r *http.Request) {
	var body struct {
		PromptID string `json:"prompt_id"`
	}
	_ = json.NewDecoder(r.Body).Decode(&body)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.interrupted = append(f.interrupted, body.PromptID)
	f.log = append(f.log, "interrupt:"+body.PromptID)
	if f.dropInterrupts > 0 {
		// Like a real server that hasn't handed the prompt to its executor yet.
		f.dropInterrupts--
		return
	}
	if f.running != "" && (body.PromptID == "" || body.PromptID == f.running) {
		f.running = ""
	}
}

// cancelJob is the jobs API's cancel: a pending prompt leaves the queue, a running one is interrupted only if it's
// still the one running.
func (f *fakeComfy) cancelJob(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.jobsCalls++
	id, ok := strings.CutSuffix(strings.TrimPrefix(r.URL.Path, "/api/jobs/"), "/cancel")
	if !f.jobsCancel || !ok || r.Method != http.MethodPost || id == "" || strings.Contains(id, "/") {
		http.NotFound(w, r)
		return
	}
	if f.jobsCancelStatus != 0 {
		http.Error(w, "upstream hiccup", f.jobsCancelStatus)
		return
	}
	f.cancels = append(f.cancels, id)
	cancelled := false
	switch {
	case containsString(f.pending, id):
		f.removePending(id)
		cancelled = true
	case f.running == id:
		cancelled = true
		if f.dropInterrupts > 0 {
			f.dropInterrupts--
		} else {
			f.running = ""
		}
	}
	if f.onCancel != nil {
		f.onCancel(f)
	}
	_ = json.NewEncoder(w).Encode(map[string]bool{"cancelled": cancelled})
}

func containsString(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}

func (f *fakeComfy) historyOne(w http.ResponseWriter, r *http.Request) {
	id := strings.TrimPrefix(r.URL.Path, "/api/history/")
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.historyFail > 0 {
		f.historyFail--
		http.Error(w, "upstream hiccup", http.StatusServiceUnavailable)
		return
	}
	if h, ok := f.history[id]; ok {
		_ = json.NewEncoder(w).Encode(map[string]json.RawMessage{id: h})
		return
	}
	io.WriteString(w, "{}")
}

func (f *fakeComfy) historyAll(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	_ = json.NewEncoder(w).Encode(f.history)
}

// --- server side of the websocket ---

type fakeSock struct {
	conn   net.Conn
	br     *bufio.Reader
	mu     sync.Mutex
	pongs  chan []byte
	closed chan struct{}
}

func (f *fakeComfy) ws(w http.ResponseWriter, r *http.Request) {
	if f.noWS || !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.NotFound(w, r)
		return
	}
	key := r.Header.Get("Sec-WebSocket-Key")
	conn, brw, err := http.NewResponseController(w).Hijack()
	if err != nil {
		f.t.Error(err)
		return
	}
	h := sha1.Sum([]byte(key + wsGUID))
	fmt.Fprintf(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Accept: %s\r\n\r\n",
		base64.StdEncoding.EncodeToString(h[:]))
	brw.Flush()
	s := &fakeSock{conn: conn, br: brw.Reader, pongs: make(chan []byte, 8), closed: make(chan struct{})}
	sid := r.URL.Query().Get("clientId")
	f.mu.Lock()
	f.sockets[sid] = s
	f.mu.Unlock()
	go s.readLoop()
	s.text(fmt.Sprintf(`{"type": "status", "data": {"status": {"exec_info": {"queue_remaining": 0}}, "sid": %q}}`, sid))
}

func (s *fakeSock) frame(op byte, fin bool, payload []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b0 := op
	if fin {
		b0 |= 0x80
	}
	hdr := []byte{b0}
	switch n := len(payload); {
	case n <= 125:
		hdr = append(hdr, byte(n))
	case n <= 0xFFFF:
		hdr = append(hdr, 126, byte(n>>8), byte(n))
	default:
		hdr = append(hdr, 127)
		hdr = binary.BigEndian.AppendUint64(hdr, uint64(n))
	}
	s.conn.Write(append(hdr, payload...))
}

func (s *fakeSock) text(msg string) { s.frame(opText, true, []byte(msg)) }

func (s *fakeSock) readLoop() {
	defer close(s.closed)
	for {
		var h [2]byte
		if _, err := io.ReadFull(s.br, h[:]); err != nil {
			return
		}
		op := h[0] & 0x0F
		n := int(h[1] & 0x7F)
		if n == 126 {
			var b [2]byte
			io.ReadFull(s.br, b[:])
			n = int(binary.BigEndian.Uint16(b[:]))
		} else if n == 127 {
			var b [8]byte
			io.ReadFull(s.br, b[:])
			n = int(binary.BigEndian.Uint64(b[:]))
		}
		var mask [4]byte
		if h[1]&0x80 == 0 {
			return // clients must mask
		}
		io.ReadFull(s.br, mask[:])
		p := make([]byte, n)
		if _, err := io.ReadFull(s.br, p); err != nil {
			return
		}
		for i := range p {
			p[i] ^= mask[i%4]
		}
		switch op {
		case opPong:
			select {
			case s.pongs <- p:
			default:
			}
		case opClose:
			s.frame(opClose, true, p)
			s.conn.Close()
			return
		}
	}
}

func historyJSON(status string, outputs string) string {
	completed := status == "success"
	return fmt.Sprintf(`{"prompt": [], "outputs": %s, "status": {"status_str": %q, "completed": %v, "messages": []}}`, outputs, status, completed)
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met")
}
