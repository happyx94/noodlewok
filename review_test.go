package noodlewok

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestNonJSONSuccessIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html")
		io.WriteString(w, "<html>sign in</html>")
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()
	if _, err := c.Queue(ctx); err == nil {
		t.Error("Queue: want error for an HTML page")
	}
	if _, err := c.HistoryFor(ctx, "p"); err == nil {
		t.Error("HistoryFor: want error for an HTML page")
	}
	if _, err := c.History(ctx, 0, 0); err == nil {
		t.Error("History: want error for an HTML page")
	}
	if _, err := c.Models(ctx, "loras"); err == nil {
		t.Error("Models: want error for an HTML page")
	}
}

func TestWrongShapeIsAnError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `"just a string"`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ctx := context.Background()
	if _, err := c.Queue(ctx); err == nil {
		t.Error("Queue: want error")
	}
	if _, err := c.HistoryFor(ctx, "p"); err == nil {
		t.Error("HistoryFor: want error")
	}
	if _, err := c.ModelFolders(ctx); err == nil {
		t.Error("ModelFolders: want error")
	}
}

func TestBadBaseURLErrorHidesPassword(t *testing.T) {
	_, err := New("http://user:secret@host:bad")
	if err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("got %v", err)
	}
}

func TestUnknownBinaryKeepsPayload(t *testing.T) {
	msg := []byte{0, 0, 0, 9, 1, 2, 3}
	u, ok := ParseBinaryEvent(msg).(Unknown)
	if !ok || string(u.Binary) != string(msg) || u.Type != "binary:9" {
		t.Fatalf("got %#v", u)
	}
}

func TestQueueNumbersAreIntegers(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"queue_running": [[-3, "a", {}, {}, []]], "queue_pending": [[7, "b", {}, {}, []]]}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	q, err := c.Queue(context.Background())
	if err != nil || len(q.Running) != 1 || q.Running[0].Number != -3 || q.Pending[0].Number != 7 {
		t.Fatalf("got %+v %v", q, err)
	}
}

func TestUploadKeepsRequestedTypeWhenServerOmitsIt(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name": "x.png", "subfolder": ""}`)
	}))
	defer srv.Close()
	c, _ := New(srv.URL)
	ref, err := c.UploadImage(context.Background(), strings.NewReader("x"), "x.png", &UploadOptions{Type: FolderTemp})
	if err != nil || ref.Type != FolderTemp {
		t.Fatalf("got %+v %v", ref, err)
	}
}

func TestFileRefsSkipNullNames(t *testing.T) {
	refs := fileRefs([]byte(`[{"filename": null}, {"filename": ""}, {"filename": "a.png"}]`))
	if len(refs) != 1 || refs[0].Filename != "a.png" {
		t.Fatalf("got %+v", refs)
	}
}

func TestRunIgnoresTerminalEventsWithoutItsPromptID(t *testing.T) {
	f := newFake(t)
	f.onPrompt = func(f *fakeComfy, id string, s *fakeSock) {
		f.start(id)
		s.text(`{"type":"execution_interrupted","data":{"node_id":"3"}}`)
		s.text(`{"type":"execution_error","data":{"node_id":"3","exception_message":"x"}}`)
		s.text(`{"type":"execution_success","data":{}}`)
		f.finish(id, historyJSON("success", okHistory))
		s.text(`{"type":"execution_success","data":{"prompt_id":"` + id + `"}}`)
	}
	c := f.client(t)
	w, _ := ParseWorkflow([]byte(`{"9": {"class_type": "SaveImage", "inputs": {}}}`))
	h, err := c.Run(context.Background(), w, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !h.Succeeded() {
		t.Fatalf("%#v", h)
	}
}
