package noodlewok

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type userReq struct {
	method, rawPath, query, body, ctype string
}

// userServer records each request with its escaped path and answers with handle.
func userServer(t *testing.T, handle func(w http.ResponseWriter, r *http.Request)) (*Client, func() []userReq) {
	var mu sync.Mutex
	var reqs []userReq
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		reqs = append(reqs, userReq{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, string(body), r.Header.Get("Content-Type")})
		mu.Unlock()
		r.Body = io.NopCloser(strings.NewReader(string(body)))
		handle(w, r)
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL + "/comfy")
	if err != nil {
		t.Fatal(err)
	}
	return c, func() []userReq {
		mu.Lock()
		defer mu.Unlock()
		out := reqs
		reqs = nil
		return out
	}
}

func TestUserFilesList(t *testing.T) {
	c, take := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"path": "a.json", "size": 12, "modified": 1767000000123, "created": 1767000000000}, {"path": "sub/b.json", "size": 0, "modified": 0}]`)
	})
	files, err := c.UserFiles(context.Background(), "workflows/", &UserFilesOptions{Recurse: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "workflows/a.json" || files[0].Size != 12 || files[1].Path != "workflows/sub/b.json" {
		t.Fatalf("files: %+v", files)
	}
	if !files[0].Modified.Equal(time.UnixMilli(1767000000123)) || !files[0].Created.Equal(time.UnixMilli(1767000000000)) || !files[1].Modified.IsZero() || !files[1].Created.IsZero() {
		t.Fatalf("times: %+v", files)
	}
	r := take()
	if len(r) != 1 || r[0].method != "GET" || r[0].rawPath != "/comfy/api/userdata" || r[0].query != "dir=workflows%2F&full_info=true&recurse=true" {
		t.Fatalf("requests: %+v", r)
	}
	if _, err := c.UserFiles(context.Background(), "workflows", nil); err != nil {
		t.Fatal(err)
	}
	if r := take(); r[0].query != "dir=workflows&full_info=true" {
		t.Fatalf("no recurse: %+v", r)
	}
}

func TestUserFilesBadResponses(t *testing.T) {
	for name, body := range map[string]string{
		"not an array":  `{"path": "a"}`,
		"entry no path": `[{"size": 3}]`,
		"html":          `<html>login</html>`,
	} {
		t.Run(name, func(t *testing.T) {
			c, _ := userServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, body) })
			if _, err := c.UserFiles(context.Background(), "workflows", nil); !errors.Is(err, ErrUnexpectedResponse) {
				t.Fatalf("got %v", err)
			}
		})
	}
}

func TestUserFileErrors(t *testing.T) {
	status := http.StatusNotFound
	text := "Directory not found"
	c, _ := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/system_stats") {
			io.WriteString(w, statsBody)
			return
		}
		w.WriteHeader(status)
		io.WriteString(w, text)
	})
	ctx := context.Background()
	_, err := c.UserFiles(ctx, "workflows", nil)
	var he *HTTPError
	if !errors.Is(err, ErrUserFileNotFound) || !errors.As(err, &he) || he.StatusCode != 404 || !strings.Contains(err.Error(), "Directory not found") {
		t.Fatalf("not found: %v", err)
	}
	if _, err := c.ReadUserFile(ctx, "workflows/x.json"); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("read: %v", err)
	}
	if err := c.DeleteUserFile(ctx, "workflows/x.json"); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("delete: %v", err)
	}
	status, text = http.StatusConflict, "File already exists"
	_, err = c.WriteUserFile(ctx, "workflows/x.json", []byte("{}"), nil)
	if !errors.Is(err, ErrUserFileExists) || errors.Is(err, ErrUserFileNotFound) || !strings.Contains(err.Error(), "File already exists") {
		t.Fatalf("exists: %v", err)
	}
	if _, err := c.MoveUserFile(ctx, "a.json", "b.json", nil); !errors.Is(err, ErrUserFileExists) {
		t.Fatalf("move exists: %v", err)
	}
	status, text = http.StatusNotFound, ""
	if _, err := c.MoveUserFile(ctx, "gone.json", "b.json", nil); !errors.Is(err, ErrUserFileNotFound) {
		t.Fatalf("move missing source: %v", err)
	}
	status, text = http.StatusBadRequest, `{"error": "bad thing"}`
	if _, err := c.WriteUserFile(ctx, "x.json", nil, nil); err == nil || !strings.Contains(err.Error(), "bad thing") {
		t.Fatalf("json error body: %v", err)
	}
	status, text = http.StatusBadRequest, strings.Repeat("x", 300)
	if _, err := c.WriteUserFile(ctx, "x.json", nil, nil); err == nil || strings.Contains(err.Error(), "xxx") {
		t.Fatalf("long text body: %v", err)
	}
	status, text = http.StatusForbidden, ""
	_, err = c.ReadUserFile(ctx, "../x")
	if !errors.As(err, &he) || he.StatusCode != 403 || errors.Is(err, ErrUserFileNotFound) || errors.Is(err, ErrUserFileExists) {
		t.Fatalf("forbidden: %v", err)
	}
	for _, err := range []error{
		func() error { _, err := c.UserFiles(ctx, "", nil); return err }(),
		func() error { _, err := c.UserFiles(ctx, "/workflows", nil); return err }(),
		func() error { _, err := c.ReadUserFile(ctx, "/etc/passwd"); return err }(),
		func() error { _, err := c.MoveUserFile(ctx, "/a", "b", nil); return err }(),
		func() error { _, err := c.ReadUserFile(ctx, ""); return err }(),
		func() error { _, err := c.WriteUserFile(ctx, "", nil, nil); return err }(),
		func() error { _, err := c.MoveUserFile(ctx, "a", "", nil); return err }(),
		c.DeleteUserFile(ctx, ""),
		func() error { _, err := c.ReadUserFile(ctx, "."); return err }(),
		func() error { _, err := c.ReadUserFile(ctx, ".."); return err }(),
		func() error { _, err := c.WriteUserFile(ctx, ".", []byte("x"), nil); return err }(),
		func() error { _, err := c.MoveUserFile(ctx, "a", "..", nil); return err }(),
		c.DeleteUserFile(ctx, ".."),
	} {
		if !errors.Is(err, ErrInvalidUserPath) {
			t.Fatalf("invalid path: %v", err)
		}
	}
}

// A "/" inside a user data path goes out as %2F, in one segment, the way the web app sends it.
func TestUserFilePathsEscaped(t *testing.T) {
	c, take := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, `{"raw": "not checked"`) // a user file need not be JSON
		case http.MethodDelete:
			w.WriteHeader(http.StatusNoContent)
		default:
			io.WriteString(w, `{"path": "workflows/new name.json", "size": 2, "modified": 1767000000000, "created": 1767000000000}`)
		}
	})
	ctx := context.Background()
	data, err := c.ReadUserFile(ctx, "workflows/my flow ü.json")
	if err != nil || string(data) != `{"raw": "not checked"` {
		t.Fatalf("read: %q %v", data, err)
	}
	f, err := c.WriteUserFile(ctx, "workflows/a.json", []byte("{}"), &UserFileOptions{Overwrite: true})
	if err != nil || f.Path != "workflows/new name.json" || f.Size != 2 || f.Modified.IsZero() {
		t.Fatalf("write: %+v %v", f, err)
	}
	if _, err := c.WriteUserFile(ctx, "empty.txt", nil, nil); err != nil {
		t.Fatal(err)
	}
	if _, err := c.MoveUserFile(ctx, "workflows/a.json", "workflows/old/a.json", &UserFileOptions{Overwrite: true}); err != nil {
		t.Fatal(err)
	}
	if err := c.DeleteUserFile(ctx, "workflows/.."); err != nil {
		t.Fatal(err)
	}
	want := []userReq{
		{"GET", "/comfy/api/userdata/workflows%2Fmy%20flow%20%C3%BC.json", "", "", ""},
		{"POST", "/comfy/api/userdata/workflows%2Fa.json", "full_info=true", "{}", "application/octet-stream"},
		{"POST", "/comfy/api/userdata/empty.txt", "full_info=true&overwrite=false", "", "application/octet-stream"},
		{"POST", "/comfy/api/userdata/workflows%2Fa.json/move/workflows%2Fold%2Fa.json", "full_info=true", "", ""},
		{"DELETE", "/comfy/api/userdata/workflows%2F..", "", "", ""},
	}
	got := take()
	if len(got) != len(want) {
		t.Fatalf("requests: %+v", got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("request %d: got %+v, want %+v", i, got[i], want[i])
		}
	}
}

func TestUserFileWriteBadResponse(t *testing.T) {
	c, _ := userServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `"workflows/a.json"`) })
	if _, err := c.WriteUserFile(context.Background(), "workflows/a.json", []byte("{}"), nil); !errors.Is(err, ErrUnexpectedResponse) {
		t.Fatalf("got %v", err)
	}
}

// On a server that only answers the old paths, user data calls fall back with the whole body.
func TestUserFileFallsBackOnOldServer(t *testing.T) {
	c, take := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/comfy/system_stats":
			io.WriteString(w, statsBody)
		case strings.HasPrefix(r.URL.Path, "/comfy/userdata/"):
			io.WriteString(w, `{"path": "x.json", "size": 5}`)
		default:
			http.NotFound(w, r)
		}
	})
	f, err := c.WriteUserFile(context.Background(), "x.json", []byte("hello"), &UserFileOptions{Overwrite: true})
	if err != nil || f.Path != "x.json" {
		t.Fatalf("write: %+v %v", f, err)
	}
	got := take()
	last := got[len(got)-1]
	if last.rawPath != "/comfy/userdata/x.json" || last.body != "hello" {
		t.Fatalf("requests: %+v", got)
	}
}

func TestSettings(t *testing.T) {
	saved := map[string]json.RawMessage{"Comfy.ColorPalette": json.RawMessage(`"dark"`)}
	var mu sync.Mutex
	c, take := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		id := strings.TrimPrefix(r.URL.Path, "/comfy/api/settings")
		id = strings.TrimPrefix(id, "/")
		switch {
		case r.Method == http.MethodGet && id == "":
			_ = json.NewEncoder(w).Encode(saved)
		case r.Method == http.MethodGet:
			if v, ok := saved[id]; ok {
				w.Write(v)
			} else {
				io.WriteString(w, "null")
			}
		case id == "":
			var in map[string]json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&in)
			for k, v := range in {
				saved[k] = v
			}
		default:
			var v json.RawMessage
			_ = json.NewDecoder(r.Body).Decode(&v)
			saved[id] = v
		}
	})
	ctx := context.Background()
	if v, err := c.Setting(ctx, "Comfy.ColorPalette"); err != nil || string(v) != `"dark"` {
		t.Fatalf("setting: %s %v", v, err)
	}
	if v, err := c.Setting(ctx, "Missing.Id"); err != nil || v != nil {
		t.Fatalf("missing: %s %v", v, err)
	}
	if err := c.SetSetting(ctx, "Comfy.Sidebar.Size", 12); err != nil {
		t.Fatal(err)
	}
	if err := c.SetSettings(ctx, map[string]any{"A.B": true, "C.D": "x"}); err != nil {
		t.Fatal(err)
	}
	all, err := c.Settings(ctx)
	if err != nil || string(all["Comfy.Sidebar.Size"]) != "12" || string(all["A.B"]) != "true" || string(all["Comfy.ColorPalette"]) != `"dark"` {
		t.Fatalf("settings: %v %v", all, err)
	}
	got := take()
	if got[2].method != "POST" || got[2].rawPath != "/comfy/api/settings/Comfy.Sidebar.Size" || got[2].body != "12" || got[2].ctype != "application/json" {
		t.Fatalf("set one: %+v", got[2])
	}
	if got[3].rawPath != "/comfy/api/settings" || !strings.Contains(got[3].body, `"A.B":true`) {
		t.Fatalf("set many: %+v", got[3])
	}
	if _, err := c.Setting(ctx, ""); !errors.Is(err, ErrInvalidSettingID) {
		t.Fatal("empty id accepted")
	}
	if err := c.SetSetting(ctx, "", 1); !errors.Is(err, ErrInvalidSettingID) {
		t.Fatal("empty id accepted")
	}
}

func TestSettingsNotAnObject(t *testing.T) {
	c, _ := userServer(t, func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, `[]`) })
	if _, err := c.Settings(context.Background()); !errors.Is(err, ErrUnexpectedResponse) {
		t.Fatalf("got %v", err)
	}
}

// ComfyUI sends "Invalid filename" only in the reason phrase, with an empty body.
func TestUserFileReasonPhraseKept(t *testing.T) {
	c, _ := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/system_stats") {
			io.WriteString(w, statsBody)
			return
		}
		h, _, _ := w.(http.Hijacker).Hijack()
		defer h.Close()
		io.WriteString(h, "HTTP/1.1 400 Invalid filename\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
	})
	_, err := c.WriteUserFile(context.Background(), "a:b.json", []byte("{}"), nil)
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != 400 || !strings.Contains(err.Error(), "Invalid filename") {
		t.Fatalf("got %v", err)
	}
}

// "." lists the top of the user data folder, and the paths come back without a prefix.
func TestUserFilesTopFolder(t *testing.T) {
	c, take := userServer(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"path": "comfy.settings.json", "size": 2, "modified": 0}, {"path": "workflows/a.json", "size": 2, "modified": 0}]`)
	})
	files, err := c.UserFiles(context.Background(), ".", &UserFilesOptions{Recurse: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) != 2 || files[0].Path != "comfy.settings.json" || files[1].Path != "workflows/a.json" {
		t.Fatalf("files: %+v", files)
	}
	if r := take(); len(r) != 1 || r[0].query != "dir=.&full_info=true&recurse=true" {
		t.Fatalf("requests: %+v", r)
	}
}
