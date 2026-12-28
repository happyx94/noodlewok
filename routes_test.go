package noodlewok

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

// routeServer answers the paths in routes and 404s everything else, recording each request path.
type routeServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	paths  []string
	bodies []string
}

func newRouteServer(t *testing.T, routes map[string]func(w http.ResponseWriter, r *http.Request)) *routeServer {
	s := &routeServer{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		s.paths = append(s.paths, r.Method+" "+r.URL.Path)
		s.bodies = append(s.bodies, string(body))
		s.mu.Unlock()
		r.Body = io.NopCloser(bytes.NewReader(body))
		if h, ok := routes[r.URL.Path]; ok {
			h(w, r)
			return
		}
		http.NotFound(w, r)
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *routeServer) take() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	p := s.paths
	s.paths = nil
	return p
}

func jsonHandler(body string) func(w http.ResponseWriter, r *http.Request) {
	return func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) }
}

const statsBody = `{"system": {"comfyui_version": "0.3.40"}, "devices": []}`

func TestRoutesUseAPIPrefix(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/comfy/api/queue":        jsonHandler(`{"queue_running": [], "queue_pending": []}`),
		"/comfy/api/system_stats": jsonHandler(statsBody),
	})
	c, _ := New(s.srv.URL + "/comfy")
	if _, err := c.Queue(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := s.take(); !reflect.DeepEqual(got, []string{"GET /comfy/api/queue"}) {
		t.Fatalf("requests %v", got)
	}
	if !strings.Contains(c.ViewURL(FileRef{Filename: "a.png"}), "/comfy/api/view?") {
		t.Errorf("view url %s", c.ViewURL(FileRef{Filename: "a.png"}))
	}
}

// On a server that only knows the old paths, the first 404 makes the client check once and then stay on the
// old paths, request bodies included.
func TestRoutesFallBackOnOldServer(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/system_stats": jsonHandler(statsBody),
		"/queue":        jsonHandler(`{"queue_running": [], "queue_pending": []}`),
		"/prompt":       jsonHandler(`{"prompt_id": "p1", "number": 1}`),
		"/view":         func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "PNG") },
	})
	c, _ := New(s.srv.URL)
	w, _ := ParseWorkflow(cleanupWorkflow)
	q, err := c.QueuePrompt(context.Background(), w, nil)
	if err != nil || q.PromptID != "p1" {
		t.Fatalf("queue prompt: %v %v", q, err)
	}
	want := []string{"POST /api/prompt", "GET /api/system_stats", "GET /system_stats", "POST /prompt"}
	if got := s.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
	s.mu.Lock()
	first, retried := s.bodies[0], s.bodies[3]
	s.mu.Unlock()
	if first == "" || first != retried {
		t.Errorf("retry body %q, first %q", retried, first)
	}
	if _, err := c.Queue(context.Background()); err != nil {
		t.Fatal(err)
	}
	data, err := c.View(context.Background(), FileRef{Filename: "a.png"})
	if err != nil || string(data) != "PNG" {
		t.Fatalf("view %q %v", data, err)
	}
	if got := s.take(); !reflect.DeepEqual(got, []string{"GET /queue", "GET /view"}) {
		t.Fatalf("later requests %v", got)
	}
	if u := c.ViewURL(FileRef{Filename: "a.png"}); strings.Contains(u, "/api/") {
		t.Errorf("view url %s", u)
	}
}

func TestRoutesUploadFallsBackWithFullBody(t *testing.T) {
	var got []byte
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/system_stats": jsonHandler(statsBody),
		"/upload/image": func(w http.ResponseWriter, r *http.Request) {
			f, _, err := r.FormFile("image")
			if err == nil {
				got, _ = io.ReadAll(f)
			}
			io.WriteString(w, `{"name": "cat.png", "subfolder": "", "type": "input"}`)
		},
	})
	c, _ := New(s.srv.URL)
	ref, err := c.UploadImage(context.Background(), strings.NewReader("PNGDATA"), "cat.png", nil)
	if err != nil || ref.Filename != "cat.png" {
		t.Fatalf("upload %v %v", ref, err)
	}
	if string(got) != "PNGDATA" {
		t.Errorf("server got %q", got)
	}
}

// A real 404 on a current server (a missing file, an unknown model folder) costs one check, then no more.
func TestRoutesRealNotFoundChecksOnce(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/system_stats": jsonHandler(statsBody),
	})
	c, _ := New(s.srv.URL)
	for i := 0; i < 2; i++ {
		var he *HTTPError
		if _, err := c.View(context.Background(), FileRef{Filename: "gone.png"}); !errors.As(err, &he) || he.StatusCode != 404 {
			t.Fatalf("want 404, got %v", err)
		}
	}
	want := []string{"GET /api/view", "GET /api/system_stats", "GET /api/view"}
	if got := s.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

// A success on an /api path settles it without any check.
func TestRoutesSuccessSettlesWithoutCheck(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/system_stats": jsonHandler(statsBody),
	})
	c, _ := New(s.srv.URL)
	if _, err := c.SystemStats(context.Background()); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Models(context.Background(), "nope"); err == nil {
		t.Fatal("want an error for an unknown folder")
	}
	want := []string{"GET /api/system_stats", "GET /api/models/nope"}
	if got := s.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

// An unclear check (a proxy asking for auth, a login page) doesn't switch to the old paths and is tried again
// on the next 404.
func TestRoutesUnclearCheckStaysOpen(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/system_stats": func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusUnauthorized) },
		"/system_stats":     func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>login</html>") },
	})
	c, _ := New(s.srv.URL)
	for i := 0; i < 2; i++ {
		if _, err := c.Queue(context.Background()); err == nil {
			t.Fatal("want an error")
		}
	}
	want := []string{"GET /api/queue", "GET /api/system_stats", "GET /api/queue", "GET /api/system_stats"}
	if got := s.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}

	s2 := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/system_stats": func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "<html>login</html>") },
	})
	c2, _ := New(s2.srv.URL)
	if _, err := c2.Queue(context.Background()); err == nil {
		t.Fatal("want an error")
	}
	want = []string{"GET /api/queue", "GET /api/system_stats", "GET /system_stats"}
	if got := s2.take(); !reflect.DeepEqual(got, want) {
		t.Fatalf("requests %v, want %v", got, want)
	}
}

// The jobs API only exists under /api, so it never falls back.
func TestRoutesJobsNeverFallBack(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/system_stats": jsonHandler(statsBody),
	})
	c, _ := New(s.srv.URL)
	if _, err := c.Jobs(context.Background(), nil); !errors.Is(err, ErrJobsUnsupported) {
		t.Fatalf("want ErrJobsUnsupported, got %v", err)
	}
	if got := s.take(); !reflect.DeepEqual(got, []string{"GET /api/jobs"}) {
		t.Fatalf("requests %v", got)
	}
}

// Calls that start together on an old server all end up on the old paths, even the ones whose 404 came back
// after another call had already found out.
func TestRoutesConcurrentFirstCallsOnOldServer(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/comfy/system_stats": jsonHandler(statsBody),
		"/comfy/queue":        jsonHandler(`{"queue_running": [], "queue_pending": []}`),
	})
	c, _ := New(s.srv.URL + "/comfy")
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := c.Queue(context.Background())
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if _, err := c.Queue(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := s.take()
	if last := got[len(got)-1]; last != "GET /comfy/queue" {
		t.Fatalf("last request %s, all %v", last, got)
	}
}

// A client allowed one connection per host must not wait on itself when it checks after a 404.
func TestRoutesCheckWithOneConnection(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/system_stats": jsonHandler(statsBody),
		"/queue":        jsonHandler(`{"queue_running": [], "queue_pending": []}`),
	})
	tr := &http.Transport{MaxConnsPerHost: 1}
	defer tr.CloseIdleConnections()
	c, _ := New(s.srv.URL, WithHTTPClient(&http.Client{Transport: tr}))
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := c.Queue(ctx); err != nil {
		t.Fatal(err)
	}
}

// A 404 that isn't retried still carries its body into the error.
func TestRoutesNotFoundKeepsBody(t *testing.T) {
	s := newRouteServer(t, map[string]func(http.ResponseWriter, *http.Request){
		"/api/system_stats": jsonHandler(statsBody),
		"/api/models/nope": func(w http.ResponseWriter, r *http.Request) {
			w.WriteHeader(http.StatusNotFound)
			io.WriteString(w, `{"error": "folder not found"}`)
		},
	})
	c, _ := New(s.srv.URL)
	var he *HTTPError
	if _, err := c.Models(context.Background(), "nope"); !errors.As(err, &he) || !strings.Contains(he.Body, "folder not found") {
		t.Fatalf("want the 404 body, got %v", err)
	}
}
