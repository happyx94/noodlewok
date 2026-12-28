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

const (
	jobDone    = "0f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0b"
	jobRunning = "11111111-2222-4333-8444-555555555555"
)

const jobDoneJSON = `{
	"id": "` + jobDone + `", "status": "completed", "priority": 7, "create_time": 1766000000123,
	"execution_start_time": 1766000001000, "execution_end_time": 1766000002500,
	"outputs_count": 1, "previewable_outputs_count": 1,
	"preview_output": {"filename": "x_00001_.png", "subfolder": "", "type": "output", "nodeId": "9", "mediaType": "images"},
	"workflow_id": "wf-1",
	"outputs": {"9": {"images": [{"filename": "x_00001_.png", "subfolder": "", "type": "output"}]}},
	"execution_status": {"status_str": "success", "completed": true, "messages": []},
	"execution_meta": {"9": {"node_id": "9"}},
	"workflow": {"prompt": {"9": {"class_type": "SaveImage"}}, "extra_data": {}},
	"future_field": 1
}`

type jobsFake struct {
	mu   sync.Mutex
	reqs []*http.Request
	body []string
}

func newJobsFake(t *testing.T, h func(w http.ResponseWriter, r *http.Request, body string)) (*Client, *jobsFake) {
	t.Helper()
	f := &jobsFake{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.reqs = append(f.reqs, r)
		f.body = append(f.body, string(b))
		f.mu.Unlock()
		h(w, r, string(b))
	}))
	t.Cleanup(srv.Close)
	c, err := New(srv.URL + "/comfy")
	if err != nil {
		t.Fatal(err)
	}
	return c, f
}

func (f *jobsFake) last() (*http.Request, string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.reqs[len(f.reqs)-1], f.body[len(f.body)-1]
}

func (f *jobsFake) count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.reqs)
}

func TestJobsList(t *testing.T) {
	c, f := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		io.WriteString(w, `{"jobs": [
			{"id": "`+jobRunning+`", "status": "in_progress", "priority": 8, "create_time": 1766000003000, "outputs_count": 0},
			{"id": "`+jobDone+`", "status": "failed", "priority": -2, "execution_error": {"node_id": "4", "node_type": "KSampler", "exception_message": "boom", "exception_type": "RuntimeError", "traceback": ["a"]}, "outputs_count": 0}
		], "pagination": {"offset": 2, "limit": 2, "total": 9, "has_more": true}}`)
	})
	ctx := context.Background()
	page, err := c.Jobs(ctx, &JobsQuery{
		Status:     []JobStatus{JobInProgress, JobFailed, ""},
		WorkflowID: "wf 1",
		SortBy:     JobSortDuration,
		Ascending:  true,
		Limit:      2,
		Offset:     2,
	})
	if err != nil {
		t.Fatal(err)
	}
	r, _ := f.last()
	if r.Method != http.MethodGet || r.URL.Path != "/comfy/api/jobs" {
		t.Errorf("request %s %s", r.Method, r.URL.Path)
	}
	q := r.URL.Query()
	want := map[string]string{"status": "in_progress,failed", "workflow_id": "wf 1", "sort_by": "execution_duration", "sort_order": "asc", "limit": "2", "offset": "2"}
	for k, v := range want {
		if q.Get(k) != v {
			t.Errorf("%s = %q, want %q", k, q.Get(k), v)
		}
	}
	if page.Offset != 2 || page.Limit != 2 || page.Total != 9 || !page.HasMore || len(page.Jobs) != 2 {
		t.Fatalf("page %+v", page)
	}
	run, failed := page.Jobs[0], page.Jobs[1]
	if run.ID != jobRunning || run.Status != JobInProgress || run.Priority != 8 || !run.Created.Equal(time.UnixMilli(1766000003000)) {
		t.Errorf("running job %+v", run)
	}
	if !run.Started.IsZero() || run.Failure() != nil || run.Outputs != nil || len(run.Files()) != 0 {
		t.Errorf("running job has finished fields: %+v", run)
	}
	fl := failed.Failure()
	if failed.Priority != -2 || fl == nil || fl.PromptID != jobDone || fl.NodeID != "4" || fl.ExceptionMessage != "boom" {
		t.Errorf("failed job %+v / %+v", failed, fl)
	}

	// Defaults send no query at all.
	if _, err := c.Jobs(ctx, nil); err != nil {
		t.Fatal(err)
	}
	if r, _ := f.last(); r.URL.RawQuery != "" {
		t.Errorf("nil query sent %q", r.URL.RawQuery)
	}
}

func TestJobsBadResponses(t *testing.T) {
	var reply string
	c, _ := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasPrefix(reply, "400") {
			w.WriteHeader(400)
			reply = reply[3:]
		}
		io.WriteString(w, reply)
	})
	ctx := context.Background()
	reply = `{"pagination": {}}`
	if _, err := c.Jobs(ctx, nil); !errors.Is(err, ErrUnexpectedResponse) {
		t.Errorf("no jobs list: %v", err)
	}
	reply = `400{"error": "sort_by must be 'created_at' or 'execution_duration'"}`
	_, err := c.Jobs(ctx, &JobsQuery{SortBy: "nope"})
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != 400 || !strings.Contains(err.Error(), "sort_by must be") || errors.Is(err, ErrJobsUnsupported) {
		t.Errorf("400: %v", err)
	}
	reply = `{"jobs": [], "pagination": {"offset": 0, "limit": null, "total": 0, "has_more": false}}`
	page, err := c.Jobs(ctx, nil)
	if err != nil || page.Jobs == nil || len(page.Jobs) != 0 || page.Limit != 0 {
		t.Errorf("empty page %+v %v", page, err)
	}
}

func TestJobDetail(t *testing.T) {
	c, f := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		if strings.HasSuffix(r.URL.Path, "/"+jobDone) {
			io.WriteString(w, jobDoneJSON)
			return
		}
		w.WriteHeader(404)
		io.WriteString(w, `{"error": "Job not found"}`)
	})
	ctx := context.Background()
	j, err := c.Job(ctx, jobDone)
	if err != nil {
		t.Fatal(err)
	}
	if r, _ := f.last(); r.URL.EscapedPath() != "/comfy/api/jobs/"+jobDone {
		t.Errorf("path %s", r.URL.EscapedPath())
	}
	if j.Status != JobCompleted || j.OutputsCount != 1 || j.PreviewableOutputsCount != 1 || j.WorkflowID != "wf-1" {
		t.Errorf("job %+v", j)
	}
	if j.Ended.Sub(j.Started) != 1500*time.Millisecond {
		t.Errorf("times %v %v", j.Started, j.Ended)
	}
	files := j.Files()
	if len(files) != 1 || files[0].NodeID != "9" || files[0].Kind != "images" || files[0].File.Filename != "x_00001_.png" || files[0].File.Type != FolderOutput {
		t.Errorf("files %+v", files)
	}
	if obj(j.PreviewOutput) == nil || obj(j.ExecutionStatus) == nil || obj(j.ExecutionMeta) == nil || obj(obj(j.Workflow)["prompt"]) == nil {
		t.Errorf("raw parts missing: %+v", j)
	}
	if _, ok := j.Raw["future_field"]; !ok {
		t.Error("unknown field not kept in Raw")
	}

	j, err = c.Job(ctx, "a/b")
	if err != nil || j != nil {
		t.Errorf("unknown job: %+v %v", j, err)
	}
	if r, _ := f.last(); r.URL.EscapedPath() != "/comfy/api/jobs/a%2Fb" {
		t.Errorf("path not escaped: %s", r.URL.EscapedPath())
	}
	n := f.count()
	if _, err := c.Job(ctx, ""); err == nil {
		t.Error("empty id: want error")
	}
	if f.count() != n {
		t.Error("empty id was sent")
	}
}

func TestCancelJobs(t *testing.T) {
	c, f := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, body string) {
		if r.Method != http.MethodPost {
			w.WriteHeader(405)
			return
		}
		if strings.HasSuffix(r.URL.Path, "/"+jobRunning+"/cancel") {
			io.WriteString(w, `{"cancelled": true}`)
			return
		}
		if r.URL.Path == "/comfy/api/jobs/cancel" {
			io.WriteString(w, `{"cancelled": `+map[bool]string{true: "true", false: "false"}[strings.Contains(body, jobRunning)]+`}`)
			return
		}
		io.WriteString(w, `{"cancelled": false}`)
	})
	ctx := context.Background()
	if ok, err := c.CancelJob(ctx, jobRunning); err != nil || !ok {
		t.Errorf("cancel running: %v %v", ok, err)
	}
	if r, body := f.last(); r.URL.Path != "/comfy/api/jobs/"+jobRunning+"/cancel" || r.Header.Get("Content-Type") != "application/json" || body != "{}" {
		t.Errorf("single cancel sent %s %q %q", r.URL.Path, r.Header.Get("Content-Type"), body)
	}
	if ok, err := c.CancelJob(ctx, "whatever"); err != nil || ok {
		t.Errorf("cancel unknown: %v %v", ok, err)
	}

	ok, err := c.CancelJobs(ctx, jobDone, jobRunning)
	if err != nil || !ok {
		t.Errorf("batch: %v %v", ok, err)
	}
	_, body := f.last()
	var sent struct {
		JobIDs []string `json:"job_ids"`
	}
	if json.Unmarshal([]byte(body), &sent) != nil || len(sent.JobIDs) != 2 || sent.JobIDs[0] != jobDone || sent.JobIDs[1] != jobRunning {
		t.Errorf("batch body %s", body)
	}
	if ok, err := c.CancelJobs(ctx, jobDone); err != nil || ok {
		t.Errorf("batch of finished: %v %v", ok, err)
	}

	n := f.count()
	for _, bad := range []string{
		strings.ToUpper(jobDone),
		"{" + jobDone + "}",
		strings.ReplaceAll(jobDone, "-", ""),
		"urn:uuid:" + jobDone,
		jobDone + " ",
		"0f1e2d3c-4b5a-4987-8a6b-5c4d3e2f1a0g",
		"0f1e2d3c_4b5a-4987-8a6b-5c4d3e2f1a0b",
		"",
	} {
		if _, err := c.CancelJobs(ctx, jobRunning, bad); err == nil {
			t.Errorf("%q: want error", bad)
		}
	}
	if ok, err := c.CancelJobs(ctx); ok || err != nil {
		t.Errorf("no ids: %v %v", ok, err)
	}
	if f.count() != n {
		t.Errorf("%d requests sent for invalid or empty batches", f.count()-n)
	}
	if _, err := c.CancelJob(ctx, ""); err == nil {
		t.Error("empty id: want error")
	}
}

func TestJobIDCheck(t *testing.T) {
	for i := 0; i < 50; i++ {
		if id := newUUID(); !isJobID(id) {
			t.Fatalf("own uuid %s rejected", id)
		}
	}
	if !isJobID("00000000-0000-0000-0000-000000000000") {
		t.Error("nil uuid rejected (python's uuid.UUID takes it)")
	}
}

func TestJobsUnsupported(t *testing.T) {
	// What servers without the routes send: aiohttp's plain 404, or 405 when the path matches a GET-only route.
	var code int
	c, _ := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.WriteHeader(code)
		io.WriteString(w, map[int]string{404: "404: Not Found", 405: "405: Method Not Allowed"}[code])
	})
	ctx := context.Background()
	calls := map[string]func() error{
		"Jobs":       func() error { _, err := c.Jobs(ctx, nil); return err },
		"Job":        func() error { _, err := c.Job(ctx, jobDone); return err },
		"CancelJob":  func() error { _, err := c.CancelJob(ctx, jobDone); return err },
		"CancelJobs": func() error { _, err := c.CancelJobs(ctx, jobDone); return err },
	}
	for _, code = range []int{404, 405} {
		for name, call := range calls {
			err := call()
			var he *HTTPError
			if !errors.Is(err, ErrJobsUnsupported) || !errors.As(err, &he) || he.StatusCode != code {
				t.Errorf("%s on %d: %v", name, code, err)
				continue
			}
			if strings.Count(err.Error(), "noodlewok:") != 1 {
				t.Errorf("%s on %d: message %q", name, code, err)
			}
		}
	}
	// Other errors stay plain HTTP errors.
	code = 500
	if err := calls["Job"](); errors.Is(err, ErrJobsUnsupported) {
		t.Errorf("500 read as unsupported: %v", err)
	}
}

func TestJobsProxyNotFound(t *testing.T) {
	// A proxy in front of an old server may answer 404 with its own JSON error. Only the jobs API's
	// "Job not found" means an unknown id.
	c, _ := newJobsFake(t, func(w http.ResponseWriter, r *http.Request, _ string) {
		w.WriteHeader(404)
		io.WriteString(w, `{"error": "Not Found"}`)
	})
	ctx := context.Background()
	if _, err := c.Jobs(ctx, nil); !errors.Is(err, ErrJobsUnsupported) {
		t.Errorf("Jobs: %v", err)
	}
	if j, err := c.Job(ctx, jobDone); !errors.Is(err, ErrJobsUnsupported) || j != nil {
		t.Errorf("Job: %+v %v", j, err)
	}
	if _, err := c.CancelJob(ctx, jobDone); !errors.Is(err, ErrJobsUnsupported) {
		t.Errorf("CancelJob: %v", err)
	}
}
