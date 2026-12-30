package noodlewok

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestNewRejectsBadBaseURL(t *testing.T) {
	for _, u := range []string{"ftp://x", "127.0.0.1:8188", "http://", "http://u:p@host", "http://u:p@host:bad", "http://h/?q=1", "http://h/#f", "http://h/?"} {
		if _, err := New(u); err == nil {
			t.Errorf("%s: want error", u)
		} else if strings.Contains(err.Error(), ":p@") {
			t.Errorf("%s: error leaks the password: %v", u, err)
		}
	}
	if _, err := New("HTTPS://Example.com/comfy/"); err != nil {
		t.Fatal(err)
	}
}

// url.URL.Redacted only masks a password in user info. A URL that parses as something else (no scheme, so the
// "user" becomes the scheme) or keeps a token in the query must not be echoed either.
func TestNewErrorsNeverEchoSecrets(t *testing.T) {
	for _, u := range []string{
		"viewer:hunter2-pw@comfy.example.com:8188",
		"comfy:hunter2-pw@comfy.example.com",
		"http://comfy.example.com/?token=hunter2-pw",
		"https://comfy.example.com/#access_token=hunter2-pw",
		"ftp://viewer:hunter2-pw@comfy.example.com",
		"http://viewer:hunter2-pw@comfy.example.com",
	} {
		_, err := New(u)
		if err == nil {
			t.Errorf("%s: want error", u)
			continue
		}
		if strings.Contains(err.Error(), "hunter2") {
			t.Errorf("%s: error leaks the secret: %v", u, err)
		}
	}
}

func TestURLBuilding(t *testing.T) {
	c, _ := New("https://example.com/my%20comfy/")
	cases := map[string][]string{
		"https://example.com/my%20comfy/history/a%2Fb":      {"history", "a/b"},
		"https://example.com/my%20comfy/object_info/%2E%2E": {"object_info", ".."},
		"https://example.com/my%20comfy/models/%2E":         {"models", "."},
		"https://example.com/my%20comfy/x/a%3Fb%23c%20d":    {"x", "a?b#c d"},
	}
	for want, segs := range cases {
		if got := c.url(segs, nil).String(); got != want {
			t.Errorf("%v: got %s want %s", segs, got, want)
		}
	}
	got := c.ViewURL(FileRef{Filename: "a b&c.png", Subfolder: "s"})
	if got != "https://example.com/my%20comfy/api/view?filename=a+b%26c.png&subfolder=s&type=output" {
		t.Errorf("view url %s", got)
	}
}

func TestWorkflow(t *testing.T) {
	if _, err := ParseWorkflow([]byte(`{"nodes": [], "links": []}`)); !errors.Is(err, ErrEditorFormat) {
		t.Fatalf("editor format: %v", err)
	}
	if _, err := ParseWorkflow([]byte(`{"1": {"inputs": {}}}`)); !errors.Is(err, ErrMissingClass) {
		t.Fatalf("missing class: %v", err)
	}
	if _, err := ParseWorkflow([]byte(`[1]`)); !errors.Is(err, ErrNotAnObject) {
		t.Fatalf("array: %v", err)
	}
	if _, err := ParseWorkflow([]byte(`{} {}`)); err == nil {
		t.Fatal("trailing data accepted")
	}
	w, err := ParseWorkflow([]byte(`{
		"10": {"class_type": "KSampler", "inputs": {"seed": 18446744073709551615}, "_meta": {"title": "Main"}},
		"9": {"class_type": "KSampler", "inputs": {"seed": 1}},
		"x": {"class_type": "SaveImage", "inputs": {"images": ["10", 0]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(w.NodeIDs(), ","); got != "9,10,x" {
		t.Errorf("order %s", got)
	}
	if got := strings.Join(w.NodesOfClass("KSampler"), ","); got != "9,10" {
		t.Errorf("of class %s", got)
	}
	if got := w.NodesTitled("Main"); len(got) != 1 || got[0] != "10" {
		t.Errorf("titled %v", got)
	}
	w2, err := w.Set("9", "seed", uint64(18446744073709551614))
	if err != nil {
		t.Fatal(err)
	}
	if v, _ := w.Input("9", "seed"); v.(json.Number) != "1" {
		t.Errorf("original changed: %v", v)
	}
	out, _ := json.Marshal(w2)
	for _, want := range []string{"18446744073709551615", "18446744073709551614", `["10",0]`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("%s missing from %s", want, out)
		}
	}
	if _, err := w.Set("nope", "a", 1); !errors.Is(err, ErrNoSuchNode) {
		t.Errorf("no such node: %v", err)
	}
	if _, err := w.Set("9", "a", func() {}); !errors.Is(err, ErrBadValue) {
		t.Errorf("bad value: %v", err)
	}
	// Input returns a copy.
	v, _ := w.Input("x", "images")
	v.([]any)[0] = "changed"
	if v2, _ := w.Input("x", "images"); v2.([]any)[0] != "10" {
		t.Error("Input shares state")
	}
	var w3 Workflow
	if err := json.Unmarshal(out, &w3); err != nil || len(w3.NodeIDs()) != 3 {
		t.Errorf("unmarshal: %v", err)
	}
}

func TestParseTextEvents(t *testing.T) {
	cases := []struct {
		msg  string
		want Event
	}{
		{`{"type":"status","data":{"status":{"exec_info":{"queue_remaining":2}},"sid":"abc"}}`, Status{QueueRemaining: 2, SID: "abc"}},
		{`{"type":"status","data":{"status":{}}}`, Status{QueueRemaining: -1}},
		{`{"type":"execution_start","data":{"prompt_id":"p"}}`, ExecutionStart{Prompt: "p"}},
		{`{"type":"executing","data":{"node":null,"prompt_id":"p"}}`, Executing{Prompt: "p", Done: true}},
		{`{"type":"executing","data":{"node":"3","display_node":"3","prompt_id":"p"}}`, Executing{Prompt: "p", NodeID: "3", DisplayNode: "3"}},
		{`{"type":"progress","data":{"value":4,"max":20,"node":"3","prompt_id":"p"}}`, Progress{Prompt: "p", NodeID: "3", Value: 4, Max: 20}},
		{`{"type":"execution_success","data":{"prompt_id":"p"}}`, ExecutionSuccess{Prompt: "p"}},
		{`{"type":"execution_interrupted","data":{"prompt_id":"p","node_id":"7"}}`, Interrupted{Prompt: "p", NodeID: "7"}},
		{`{"type":"execution_cached","data":{"nodes":["1",2],"prompt_id":"p"}}`, ExecutionCached{Prompt: "p", Nodes: []string{"1", "2"}}},
	}
	for _, c := range cases {
		got := ParseTextEvent([]byte(c.msg))
		gj, _ := json.Marshal(got)
		wj, _ := json.Marshal(c.want)
		if string(gj) != string(wj) || got == nil {
			t.Errorf("%s: got %#v want %#v", c.msg, got, c.want)
		}
	}
	if ev := ParseTextEvent([]byte(`not json`)); ev != nil {
		t.Errorf("garbage parsed: %#v", ev)
	}
	ev := ParseTextEvent([]byte(`{"type":"executed","data":{"node":"9","prompt_id":"p","output":{"images":[{"filename":"a.png","subfolder":"","type":"output"},{"text":"x"}]}}}`))
	ex, ok := ev.(Executed)
	if !ok || len(ex.Files()) != 1 || ex.Files()[0].Filename != "a.png" {
		t.Errorf("executed: %#v", ev)
	}
	ev = ParseTextEvent([]byte(`{"type":"execution_error","data":{"prompt_id":"p","node_id":"4","node_type":"KSampler","exception_message":"boom","traceback":["a","b"]}}`))
	ee, ok := ev.(ExecutionError)
	if !ok || ee.Failure.NodeID != "4" || ee.PromptID() != "p" || len(ee.Failure.Traceback) != 2 {
		t.Errorf("error: %#v", ev)
	}
	if u, ok := ParseTextEvent([]byte(`{"type":"crystools.monitor","data":{"cpu":3}}`)).(Unknown); !ok || u.Type != "crystools.monitor" {
		t.Errorf("unknown: %#v", u)
	}
}

func TestParseBinaryEvents(t *testing.T) {
	be := func(n uint32) []byte { return []byte{byte(n >> 24), byte(n >> 16), byte(n >> 8), byte(n)} }
	cat := func(parts ...[]byte) []byte { return bytes.Join(parts, nil) }

	p := ParseBinaryEvent(cat(be(1), be(2), []byte("PNG")))
	if pv, ok := p.(Preview); !ok || pv.MIMEType != "image/png" || string(pv.Data) != "PNG" {
		t.Errorf("preview 1: %#v", p)
	}
	p = ParseBinaryEvent(cat(be(1), be(1), []byte("JPG")))
	if pv, ok := p.(Preview); !ok || pv.MIMEType != "image/jpeg" {
		t.Errorf("preview jpeg: %#v", p)
	}
	p = ParseBinaryEvent(cat(be(3), be(2), []byte("12hello")))
	if tx, ok := p.(Text); !ok || tx.NodeID != "12" || tx.Text != "hello" {
		t.Errorf("text: %#v", p)
	}
	meta := `{"image_type":"image/webp","prompt_id":"p","node_id":"5"}`
	p = ParseBinaryEvent(cat(be(4), be(uint32(len(meta))), []byte(meta), []byte("IMG")))
	if pv, ok := p.(Preview); !ok || pv.MIMEType != "image/webp" || pv.PromptID() != "p" || pv.NodeID != "5" || string(pv.Data) != "IMG" {
		t.Errorf("preview 4: %#v", p)
	}
	for _, bad := range [][]byte{{0, 0}, cat(be(3), be(99), []byte("x")), cat(be(4), be(1), []byte("x")), cat(be(9))} {
		if _, ok := ParseBinaryEvent(bad).(Unknown); !ok {
			t.Errorf("%v: want Unknown", bad)
		}
	}
}

func TestErrors(t *testing.T) {
	err := promptError(400, []byte(`{"error":{"type":"prompt_outputs_failed_validation","message":"Prompt outputs failed validation","details":""},"node_errors":{"10":{},"9":{}}}`))
	var pr *PromptRejected
	if !errors.As(err, &pr) || pr.ErrorType != "prompt_outputs_failed_validation" || len(pr.NodeErrors) != 2 {
		t.Fatalf("%#v", err)
	}
	if !strings.HasSuffix(err.Error(), "(nodes 9, 10)") {
		t.Errorf("message: %s", err)
	}
	err = promptError(400, []byte(`{"error":"no prompt"}`))
	if !errors.As(err, &pr) || pr.Message != "no prompt" {
		t.Errorf("string error: %#v", err)
	}
	err = promptError(502, []byte(`<html>bad gateway</html>`))
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != 502 {
		t.Errorf("html: %#v", err)
	}
	body := bytes.Repeat([]byte("é"), maxErrorBody) // 2 bytes each
	if c := clip(body); !strings.HasSuffix(c, "...") || strings.ContainsRune(c, '\uFFFD') {
		t.Errorf("clip split a rune")
	}
}

const okHistory = `{"9": {"images": [{"filename": "out_00001_.png", "subfolder": "", "type": "output"}]}}`

func TestRunOverSocket(t *testing.T) {
	f := newFake(t)
	f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
		f.start(id)
		s.text(`{"type":"execution_start","data":{"prompt_id":"` + id + `"}}`)
		s.text(`{"type":"executing","data":{"node":"3","prompt_id":"` + id + `"}}`)
		s.text(`{"type":"progress","data":{"value":1,"max":2,"node":"3","prompt_id":"other"}}`)
		s.text(`{"type":"progress","data":{"value":2,"max":2,"node":"3","prompt_id":"` + id + `"}}`)
		s.text(`{"type":"executed","data":{"node":"9","prompt_id":"` + id + `","output":` + okHistory[6:len(okHistory)-1] + `}}`)
		f.finish(id, historyJSON("success", okHistory))
		s.text(`{"type":"execution_success","data":{"prompt_id":"` + id + `"}}`)
	}
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"9": {"class_type": "SaveImage", "inputs": {}}}`))
	var seen []Event
	h, err := c.Run(context.Background(), w, &RunOptions{PromptID: "pid-1", OnEvent: func(e Event) error {
		seen = append(seen, e)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Succeeded() || h.PromptID != "pid-1" {
		t.Fatalf("%#v", h)
	}
	files := h.FilesOfKind("images")
	if len(files) != 1 || files[0].File.Filename != "out_00001_.png" || files[0].NodeID != "9" {
		t.Fatalf("files %#v", files)
	}
	for _, e := range seen {
		if e.PromptID() == "other" {
			t.Error("event for another prompt passed to OnEvent")
		}
	}
	var sawProgress, sawSuccess bool
	for _, e := range seen {
		switch e.(type) {
		case Progress:
			sawProgress = true
		case ExecutionSuccess:
			sawSuccess = true
		}
	}
	if !sawProgress || !sawSuccess {
		t.Errorf("events %#v", seen)
	}
	// The prompt carried the run's socket id, not the client's.
	f.mu.Lock()
	cid := str(f.prompts[0]["client_id"])
	f.mu.Unlock()
	if cid == c.ClientID() || cid == "" {
		t.Errorf("client_id %q", cid)
	}
}

func TestRunPollsWithoutSocket(t *testing.T) {
	f := newFake(t)
	f.noWS = true
	f.historyFail = 2 // also checks that 5xx on history is retried
	f.onPrompt = func(f *fakeComfy, id string, _ *fakeSock) {
		time.Sleep(100 * time.Millisecond)
		f.finish(id, historyJSON("success", okHistory))
	}
	old := retryWait
	retryWait = time.Millisecond
	defer func() { retryWait = old }()
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"9": {"class_type": "SaveImage", "inputs": {}}}`))
	h, err := c.Run(context.Background(), w, &RunOptions{PollInterval: 20 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Succeeded() {
		t.Fatalf("%#v", h)
	}
}

func TestRunExecutionError(t *testing.T) {
	f := newFake(t)
	f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
		f.start(id)
		s.text(`{"type":"execution_error","data":{"prompt_id":"` + id + `","node_id":"4","node_type":"KSampler","exception_message":"out of memory"}}`)
		f.finish(id, historyJSON("error", "{}"))
	}
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"4": {"class_type": "KSampler", "inputs": {}}}`))
	_, err := c.Run(context.Background(), w, nil)
	var ef *ExecutionFailed
	if !errors.As(err, &ef) || ef.NodeID != "4" || ef.ExceptionMessage != "out of memory" || ef.PromptID == "" {
		t.Fatalf("%#v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.deleted) != 0 || len(f.interrupted) != 0 {
		t.Error("a failed prompt should not be cleaned up")
	}
}

func TestRunHistoryErrorWhilePolling(t *testing.T) {
	f := newFake(t)
	f.noWS = true
	f.onPrompt = func(f *fakeComfy, id string, _ *fakeSock) {
		f.finish(id, `{"outputs": {}, "status": {"status_str": "error", "completed": false, "messages": [["execution_start", {}], ["execution_interrupted", {"node_id": "5"}]]}}`)
	}
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"5": {"class_type": "KSampler", "inputs": {}}}`))
	_, err := c.Run(context.Background(), w, &RunOptions{PollInterval: 10 * time.Millisecond})
	var ei *ExecutionInterrupted
	if !errors.As(err, &ei) || ei.NodeID != "5" {
		t.Fatalf("%#v", err)
	}
}

func TestRunPromptLost(t *testing.T) {
	for _, socket := range []bool{true, false} {
		t.Run(map[bool]string{true: "socket", false: "polling"}[socket], func(t *testing.T) {
			f := newFake(t)
			f.noWS = !socket
			f.onPrompt = func(f *fakeComfy, id string, _ *fakeSock) { f.drop(id) }
			old := socketHistoryCheck
			socketHistoryCheck = 20 * time.Millisecond
			defer func() { socketHistoryCheck = old }()
			c := f.client(t)
			w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "SaveImage", "inputs": {}}}`))
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			_, err := c.Run(ctx, w, &RunOptions{PollInterval: 5 * time.Millisecond})
			var pl *PromptLost
			if !errors.As(err, &pl) {
				t.Fatalf("%#v", err)
			}
		})
	}
}

func TestRunCancelCleansUp(t *testing.T) {
	for _, ours := range []bool{true, false} {
		t.Run(map[bool]string{true: "ours-running", false: "other-running"}[ours], func(t *testing.T) {
			f := newFake(t)
			started := make(chan struct{})
			f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
				if ours {
					f.start(id)
				} else {
					f.start("someone-else")
					f.mu.Lock()
					f.pending = append(f.pending, id)
					f.mu.Unlock()
				}
				s.text(`{"type":"execution_start","data":{"prompt_id":"` + id + `"}}`)
				close(started)
			}
			c := f.client(t)
			w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "SaveImage", "inputs": {}}}`))
			ctx, cancel := context.WithCancel(context.Background())
			go func() { <-started; time.Sleep(50 * time.Millisecond); cancel() }()
			_, err := c.Run(ctx, w, &RunOptions{PromptID: "mine"})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want context.Canceled, got %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.deleted) != 1 || f.deleted[0] != "mine" {
				t.Errorf("deleted %v", f.deleted)
			}
			if ours && (len(f.interrupted) != 1 || f.interrupted[0] != "mine") {
				t.Errorf("interrupted %v", f.interrupted)
			}
			if !ours && len(f.interrupted) != 0 {
				t.Errorf("interrupted someone else's prompt: %v", f.interrupted)
			}
		})
	}
}

func TestRunOnEventErrorStops(t *testing.T) {
	f := newFake(t)
	f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
		f.start(id)
		s.text(`{"type":"execution_start","data":{"prompt_id":"` + id + `"}}`)
	}
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "SaveImage", "inputs": {}}}`))
	stop := errors.New("stop")
	_, err := c.Run(context.Background(), w, &RunOptions{OnEvent: func(e Event) error {
		if _, ok := e.(ExecutionStart); ok {
			return stop
		}
		return nil
	}})
	if !errors.Is(err, stop) {
		t.Fatalf("%v", err)
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if len(f.interrupted) != 1 {
		t.Errorf("interrupted %v", f.interrupted)
	}
}

func TestRunRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/prompt" {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":{"type":"invalid_prompt","message":"bad"},"node_errors":{}}`)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "X", "inputs": {}}}`))
	_, err := c.Run(context.Background(), w, &RunOptions{PollInterval: 10 * time.Millisecond})
	var pr *PromptRejected
	if !errors.As(err, &pr) || pr.ErrorType != "invalid_prompt" {
		t.Fatalf("%#v", err)
	}
}

func TestEventsStream(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	s, err := c.Events(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ev, err := s.Next()
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := ev.(Status); !ok || st.SID != c.ClientID() {
		t.Fatalf("%#v", ev)
	}
	f.mu.Lock()
	sock := f.sockets[c.ClientID()]
	f.mu.Unlock()

	// A ping in the middle of a fragmented message, then the rest of it.
	msg := `{"type":"execution_start","data":{"prompt_id":"frag"}}`
	sock.frame(opText, false, []byte(msg[:10]))
	sock.frame(opPing, true, []byte("hi"))
	sock.frame(opContinuation, true, []byte(msg[10:]))
	ev, err = s.Next()
	if err != nil {
		t.Fatal(err)
	}
	if es, ok := ev.(ExecutionStart); !ok || es.Prompt != "frag" {
		t.Fatalf("%#v", ev)
	}
	select {
	case p := <-sock.pongs:
		if string(p) != "hi" {
			t.Errorf("pong payload %q", p)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no pong")
	}
	// Big binary message (64-bit length).
	big := append([]byte{0, 0, 0, 1, 0, 0, 0, 2}, bytes.Repeat([]byte{7}, 70000)...)
	sock.frame(opBinary, true, big)
	ev, err = s.Next()
	if pv, ok := ev.(Preview); err != nil || !ok || len(pv.Data) != 70000 {
		t.Fatalf("big preview: %v %T", err, ev)
	}

	done := make(chan error, 1)
	go func() { _, err := s.Next(); done <- err }()
	time.Sleep(20 * time.Millisecond)
	s.Close()
	select {
	case err := <-done:
		if !errors.Is(err, ErrStreamClosed) {
			t.Errorf("after Close: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Next did not return after Close")
	}
	select {
	case <-sock.closed:
	case <-time.After(2 * time.Second):
		t.Error("server never saw the close")
	}
}

func TestEventsServerClose(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	s.Next()
	f.mu.Lock()
	sock := f.sockets[c.ClientID()]
	f.mu.Unlock()
	sock.frame(opClose, true, []byte{0x03, 0xE8})
	if _, err := s.Next(); !errors.Is(err, io.EOF) {
		t.Fatalf("want EOF, got %v", err)
	}
}

func TestEventsContextCancel(t *testing.T) {
	f := newFake(t)
	c := f.client(t)
	ctx, cancel := context.WithCancel(context.Background())
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	s.Next()
	go func() { time.Sleep(20 * time.Millisecond); cancel() }()
	if _, err := s.Next(); !errors.Is(err, ErrStreamClosed) {
		t.Fatalf("want ErrStreamClosed, got %v", err)
	}
}

func TestEventsUnsupported(t *testing.T) {
	f := newFake(t)
	f.noWS = true
	_, err := f.client(t).Events(context.Background())
	if !errors.Is(err, ErrWebSocketUnsupported) {
		t.Fatalf("%v", err)
	}
}

func TestHeadersAndRedirects(t *testing.T) {
	var mu sync.Mutex
	got := map[string]http.Header{}
	echo := func(name string) http.HandlerFunc {
		return func(w http.ResponseWriter, r *http.Request) {
			mu.Lock()
			got[name] = r.Header.Clone()
			mu.Unlock()
			io.WriteString(w, `{"system": {"comfyui_version": "0.50.0"}, "devices": []}`)
		}
	}
	other := httptest.NewServer(echo("other"))
	defer other.Close()
	var main *httptest.Server
	main = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.Path, "/cross/"):
			http.Redirect(w, r, other.URL+"/echo", http.StatusFound)
		case strings.HasPrefix(r.URL.Path, "/same/"):
			http.Redirect(w, r, "/echo", http.StatusFound)
		default:
			echo("main")(w, r)
		}
	}))
	defer main.Close()

	for _, custom := range []bool{false, true} {
		var opts []Option
		if custom {
			opts = append(opts, WithHTTPClient(&http.Client{}))
		}
		opts = append(opts, WithHeader("X-Api-Key", "secret"), WithHeader("Authorization", "Bearer t"))

		c, _ := New(main.URL+"/cross", opts...)
		if _, err := c.SystemStats(context.Background()); err != nil {
			t.Fatal(err)
		}
		c, _ = New(main.URL+"/same", opts...)
		st, err := c.SystemStats(context.Background())
		if err != nil || st.ComfyUIVersion != "0.50.0" {
			t.Fatal(err, st)
		}
		mu.Lock()
		if v := got["other"].Get("X-Api-Key") + got["other"].Get("Authorization"); v != "" {
			t.Errorf("custom=%v: credentials crossed origins: %q", custom, v)
		}
		if got["main"].Get("X-Api-Key") != "secret" || got["main"].Get("Authorization") != "Bearer t" {
			t.Errorf("custom=%v: same-origin redirect lost headers: %v", custom, got["main"])
		}
		got = map[string]http.Header{}
		mu.Unlock()
	}
}

func TestUpload(t *testing.T) {
	var fields map[string]string
	var fileName, fileType string
	var fileBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, params, _ := mime.ParseMediaType(r.Header.Get("Content-Type"))
		mr := multipart.NewReader(r.Body, params["boundary"])
		fields = map[string]string{}
		for {
			p, err := mr.NextPart()
			if err != nil {
				break
			}
			b, _ := io.ReadAll(p)
			if p.FormName() == "image" {
				fileName, fileType, fileBody = p.FileName(), p.Header.Get("Content-Type"), b
			} else {
				fields[p.FormName()] = string(b)
			}
		}
		io.WriteString(w, `{"name": "cat (1).png", "subfolder": "pets", "type": "input"}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ref, err := c.UploadImage(context.Background(), strings.NewReader("PNGDATA"), "cat\"\r\nX-Evil: 1.png", &UploadOptions{Subfolder: "pets", Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Filename != "cat (1).png" || ref.InputPath() != "pets/cat (1).png" || ref.Type != FolderInput {
		t.Errorf("ref %#v", ref)
	}
	if string(fileBody) != "PNGDATA" || fileType != "image/png" || fileName != "cat\"X-Evil: 1.png" {
		t.Errorf("file part %q %q %q", fileName, fileType, fileBody)
	}
	if fields["overwrite"] != "true" || fields["subfolder"] != "pets" || fields["type"] != "input" {
		t.Errorf("fields %v", fields)
	}
	_, err = c.UploadMask(context.Background(), strings.NewReader("M"), "m.png", FileRef{Filename: "cat.png"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if fields["original_ref"] != `{"filename":"cat.png","subfolder":"","type":"input"}` {
		t.Errorf("original_ref %s", fields["original_ref"])
	}
}

func TestSmallCalls(t *testing.T) {
	var lastBody string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody = string(b)
		switch r.URL.Path {
		case "/api/models":
			io.WriteString(w, `["checkpoints","loras"]`)
		case "/api/models/loras":
			io.WriteString(w, `[]`)
		case "/api/view_metadata/loras":
			if r.Method != http.MethodGet {
				t.Errorf("metadata method %q", r.Method)
			}
			switch name := r.URL.Query().Get("filename"); name {
			case "missing.safetensors":
				w.WriteHeader(404)
				io.WriteString(w, `no metadata`)
			case "null.safetensors":
				io.WriteString(w, `null`)
			case "sub/x.safetensors":
				io.WriteString(w, `{"ss_base_model_version":"sdxl_base_v1-0","ss_tag_frequency":"{\"a\":1}","custom_number":42,"nothing":null}`)
			default:
				t.Errorf("metadata filename %q", name)
			}
		case "/api/object_info/KSampler":
			io.WriteString(w, `{"KSampler": {"input": {}}}`)
		case "/api/object_info/Nope":
			io.WriteString(w, `{}`)
		case "/api/view":
			if r.URL.Query().Get("type") != "temp" {
				w.WriteHeader(404)
				return
			}
			io.WriteString(w, "file-bytes")
		case "/api/history":
			io.WriteString(w, `{"b": {"status": {"completed": true, "status_str": "success"}}, "a": {}}`)
		default:
			io.WriteString(w, `{}`)
		}
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()
	if f, err := c.ModelFolders(ctx); err != nil || len(f) != 2 {
		t.Errorf("folders %v %v", f, err)
	}
	if m, err := c.Models(ctx, "loras"); err != nil || m == nil || len(m) != 0 {
		t.Errorf("models %v %v", m, err)
	}
	if m, err := c.ModelMetadata(ctx, "loras", "sub/x.safetensors"); err != nil || m["ss_base_model_version"] != "sdxl_base_v1-0" || m["ss_tag_frequency"] != `{"a":1}` || m["custom_number"] != "42" || m["nothing"] != "null" {
		t.Errorf("metadata %v %v", m, err)
	}
	var metadataHTTPError *HTTPError
	if _, err := c.ModelMetadata(ctx, "loras", "missing.safetensors"); !errors.As(err, &metadataHTTPError) || metadataHTTPError.StatusCode != 404 {
		t.Errorf("metadata 404 %v", err)
	}
	if _, err := c.ModelMetadata(ctx, "loras", "null.safetensors"); !errors.Is(err, ErrUnexpectedResponse) {
		t.Errorf("metadata null %v", err)
	}
	if o, err := c.ObjectInfoFor(ctx, "KSampler"); err != nil || o == nil {
		t.Errorf("object info %v", err)
	}
	if o, err := c.ObjectInfoFor(ctx, "Nope"); err != nil || o != nil {
		t.Errorf("missing class %s %v", o, err)
	}
	if b, err := c.View(ctx, FileRef{Filename: "x.png", Type: FolderTemp}); err != nil || string(b) != "file-bytes" {
		t.Errorf("view %q %v", b, err)
	}
	var he *HTTPError
	if _, err := c.View(ctx, FileRef{Filename: "x.png"}); !errors.As(err, &he) || he.StatusCode != 404 {
		t.Errorf("view 404 %v", err)
	}
	if hs, err := c.History(ctx, 5, 0); err != nil || len(hs) != 2 || hs[0].PromptID != "b" || !hs[0].Succeeded() {
		t.Errorf("history %v %v", hs, err)
	}
	if err := c.Free(ctx, true, false); err != nil || lastBody != `{"free_memory":false,"unload_models":true}` {
		t.Errorf("free %s %v", lastBody, err)
	}
	if err := c.DeleteFromQueue(ctx); err != nil || lastBody != `{"delete":[]}` {
		t.Errorf("delete %s %v", lastBody, err)
	}
	if err := c.Interrupt(ctx, ""); err != nil || lastBody != `{}` {
		t.Errorf("interrupt %s %v", lastBody, err)
	}
}

// A server that drops the first interrupt (the prompt was listed as running before its executor took it) still
// gets the prompt stopped. Servers too old to honor prompt_id get one interrupt only, since each resend would
// stop whatever runs.
func TestRunCancelResendsDroppedInterrupt(t *testing.T) {
	old := interruptRetry
	interruptRetry = 20 * time.Millisecond
	defer func() { interruptRetry = old }()
	for _, tc := range []struct {
		version string
		want    int
	}{{"0.50.0", 2}, {"0.3.57", 2}, {"0.3.56", 1}, {"", 1}} {
		t.Run(tc.version, func(t *testing.T) {
			f := newFake(t)
			f.version = tc.version
			f.dropInterrupts = 1
			f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
				f.start(id)
				s.text(`{"type":"execution_start","data":{"prompt_id":"` + id + `"}}`)
			}
			c := f.client(t)
			w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "SaveImage", "inputs": {}}}`))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			// Cancel from OnEvent, so the queue request has surely finished and cleanup makes one round.
			_, err := c.Run(ctx, w, &RunOptions{PromptID: "mine", OnEvent: func(e Event) error {
				if _, ok := e.(ExecutionStart); ok {
					cancel()
				}
				return nil
			}})
			if !errors.Is(err, context.Canceled) {
				t.Fatalf("want context.Canceled, got %v", err)
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			if len(f.interrupted) != tc.want {
				t.Fatalf("interrupted %v, want %d", f.interrupted, tc.want)
			}
			for _, id := range f.interrupted {
				if id != "mine" {
					t.Errorf("interrupted %v", f.interrupted)
				}
			}
			if tc.want == 2 && f.running != "" {
				t.Errorf("still running %q", f.running)
			}
		})
	}
}

func TestVersionAtLeast(t *testing.T) {
	min := [3]int{0, 3, 57}
	for v, want := range map[string]bool{
		"0.3.57": true, "0.3.58": true, "0.4.0": true, "1.0": true, "v0.50.0": true, "0.3.60-rc1": true,
		"0.3.56": false, "0.3": false, "0.2.99": false, "": false, "dev": false, "x.3.57": false,
	} {
		if got := versionAtLeast(v, min); got != want {
			t.Errorf("versionAtLeast(%q) = %v", v, got)
		}
	}
}
