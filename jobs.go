package noodlewok

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// ErrJobsUnsupported means the server doesn't have the jobs API, or the part of it that was called. /api/jobs
// and /api/jobs/{id} need ComfyUI 0.6.0 or newer; the cancel calls need 0.26.0 or newer. The error also wraps
// the *[HTTPError] the server sent.
var ErrJobsUnsupported = errors.New("noodlewok: server doesn't support this jobs API call")

// JobStatus is a job's state in the jobs API.
type JobStatus string

const (
	JobPending    JobStatus = "pending"
	JobInProgress JobStatus = "in_progress"
	JobCompleted  JobStatus = "completed"
	JobFailed     JobStatus = "failed"
	// JobCancelled is an interrupted job. Servers older than 0.9.0 report those as failed and reject this value
	// in a filter.
	JobCancelled JobStatus = "cancelled"
)

// JobSort is a sort field for [JobsQuery].
type JobSort string

const (
	JobSortCreated  JobSort = "created_at"
	JobSortDuration JobSort = "execution_duration"
)

// JobsQuery filters and pages [Client.Jobs]. The zero value lists every job, newest first.
type JobsQuery struct {
	// Status keeps only jobs in these states.
	Status []JobStatus
	// WorkflowID keeps only jobs queued with this extra_data.extra_pnginfo.workflow.id, which is what the
	// ComfyUI frontend sends.
	WorkflowID string
	// SortBy is [JobSortCreated] when empty. Jobs without a duration (still queued or running) sort as 0.
	SortBy JobSort
	// Ascending sorts oldest or shortest first. The default is newest or longest first.
	Ascending bool
	// Limit caps the page size. 0 means no limit.
	Limit int
	// Offset skips this many jobs.
	Offset int
}

// JobPage is one page of [Client.Jobs].
type JobPage struct {
	Jobs []Job
	// Offset and Limit echo the request. Limit is 0 when there was none.
	Offset int
	Limit  int
	// Total counts every job that matched, across pages.
	Total   int
	HasMore bool
}

// Job is one job from the jobs API: a queued, running or finished prompt. The id is the prompt id. Fields the
// server left out are zero. Raw has everything the server sent.
type Job struct {
	ID     string
	Status JobStatus
	// Priority is the queue number. Prompts queued at the front get negative numbers.
	Priority int64
	Created  time.Time
	// Started and Ended come from the history messages, so they are only set once the job has finished.
	Started time.Time
	Ended   time.Time
	// ExecutionError is the execution_error message data of a failed job. See [Job.Failure].
	ExecutionError json.RawMessage
	OutputsCount   int
	// PreviewableOutputsCount needs ComfyUI 0.32.0 or newer.
	PreviewableOutputsCount int
	// PreviewOutput is the output the ComfyUI frontend would show for the job, with nodeId and mediaType added.
	PreviewOutput json.RawMessage
	WorkflowID    string

	// Only [Client.Job] fills these, and only for finished jobs.

	// Outputs is the output per node id. See [Job.Files].
	Outputs json.RawMessage
	// ExecutionStatus is the history status object (status_str, completed, messages).
	ExecutionStatus json.RawMessage
	// ExecutionMeta is the history meta object. Needs ComfyUI 0.44.0 or newer.
	ExecutionMeta json.RawMessage
	// Workflow holds the prompt and its extra_data.
	Workflow json.RawMessage

	Raw map[string]json.RawMessage
}

// Failure decodes ExecutionError, or returns nil if the job didn't fail.
func (j *Job) Failure() *ExecutionFailed {
	d := obj(j.ExecutionError)
	if d == nil {
		return nil
	}
	return failureFrom(j.ID, d)
}

// Files lists the files in Outputs the way [HistoryEntry.Files] does. It's empty for jobs from [Client.Jobs].
func (j *Job) Files() []OutputFile {
	h := HistoryEntry{PromptID: j.ID, Raw: map[string]json.RawMessage{"outputs": j.Outputs}}
	return h.Files()
}

func jobFrom(o map[string]json.RawMessage) Job {
	j := Job{
		ID:                      str(o["id"]),
		Status:                  JobStatus(str(o["status"])),
		Priority:                int64(float(o["priority"])),
		Created:                 msTime(o["create_time"]),
		Started:                 msTime(o["execution_start_time"]),
		Ended:                   msTime(o["execution_end_time"]),
		OutputsCount:            num(o["outputs_count"]),
		PreviewableOutputsCount: num(o["previewable_outputs_count"]),
		WorkflowID:              str(o["workflow_id"]),
		Raw:                     o,
	}
	raw := func(k string) json.RawMessage {
		if isNull(o[k]) {
			return nil
		}
		return o[k]
	}
	j.ExecutionError = raw("execution_error")
	j.PreviewOutput = raw("preview_output")
	j.Outputs = raw("outputs")
	j.ExecutionStatus = raw("execution_status")
	j.ExecutionMeta = raw("execution_meta")
	j.Workflow = raw("workflow")
	return j
}

func msTime(raw json.RawMessage) time.Time {
	var ms float64
	if isNull(raw) || json.Unmarshal(raw, &ms) != nil || ms <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(int64(ms))
}

// Jobs lists jobs from the queue and history in one list (GET /api/jobs, ComfyUI 0.6.0+). q may be nil. Bad
// filter values come back as an *[HTTPError] with status 400.
func (c *Client) Jobs(ctx context.Context, q *JobsQuery) (*JobPage, error) {
	if q == nil {
		q = &JobsQuery{}
	}
	v := url.Values{}
	var st []string
	for _, s := range q.Status {
		if s != "" {
			st = append(st, string(s))
		}
	}
	if len(st) > 0 {
		v.Set("status", strings.Join(st, ","))
	}
	if q.WorkflowID != "" {
		v.Set("workflow_id", q.WorkflowID)
	}
	if q.SortBy != "" {
		v.Set("sort_by", string(q.SortBy))
	}
	if q.Ascending {
		v.Set("sort_order", "asc")
	}
	if q.Limit > 0 {
		v.Set("limit", strconv.Itoa(q.Limit))
	}
	if q.Offset > 0 {
		v.Set("offset", strconv.Itoa(q.Offset))
	}
	data, err := c.do(ctx, http.MethodGet, []string{"api", "jobs"}, v, nil, jobsError)
	if err != nil {
		return nil, err
	}
	o := obj(data)
	list := arr(o["jobs"])
	if o == nil || list == nil {
		return nil, unexpected("/api/jobs response has no jobs list")
	}
	p := obj(o["pagination"])
	page := &JobPage{
		Jobs:    make([]Job, 0, len(list)),
		Offset:  num(p["offset"]),
		Limit:   num(p["limit"]),
		Total:   num(p["total"]),
		HasMore: boolean(p["has_more"]),
	}
	for _, raw := range list {
		if jo := obj(raw); jo != nil {
			page.Jobs = append(page.Jobs, jobFrom(jo))
		}
	}
	return page, nil
}

// Job returns one job (GET /api/jobs/{id}, ComfyUI 0.6.0+), or nil if the server doesn't know the id. Finished
// jobs come with Outputs, ExecutionStatus, ExecutionMeta and Workflow.
func (c *Client) Job(ctx context.Context, id string) (*Job, error) {
	if id == "" {
		return nil, errors.New("noodlewok: empty job id")
	}
	data, err := c.do(ctx, http.MethodGet, []string{"api", "jobs", id}, nil, nil, jobsError)
	var he *HTTPError
	if errors.As(err, &he) && he.StatusCode == http.StatusNotFound && !errors.Is(err, ErrJobsUnsupported) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	o := obj(data)
	if o == nil {
		return nil, unexpected("/api/jobs/%s response is not an object", id)
	}
	j := jobFrom(o)
	return &j, nil
}

// CancelJob cancels a job whatever its state (POST /api/jobs/{id}/cancel, ComfyUI 0.26.0+): a running job is
// interrupted and a pending one leaves the queue. It reports whether there was anything to cancel; a finished or
// unknown id gives false, not an error.
func (c *Client) CancelJob(ctx context.Context, id string) (bool, error) {
	if id == "" {
		return false, errors.New("noodlewok: empty job id")
	}
	return c.cancelJobs(ctx, []string{"api", "jobs", id, "cancel"}, nil)
}

// CancelJobs cancels several jobs in one call (POST /api/jobs/cancel, ComfyUI 0.26.0+). It reports whether any
// of them was running or pending. The server only takes canonical lowercase UUIDs and refuses the whole batch
// otherwise, so ids are checked here first and nothing is sent if one is malformed. With no ids it returns false
// without a request.
func (c *Client) CancelJobs(ctx context.Context, ids ...string) (bool, error) {
	if len(ids) == 0 {
		return false, nil
	}
	var bad []string
	for _, id := range ids {
		if !isJobID(id) {
			bad = append(bad, strconv.Quote(id))
		}
	}
	if len(bad) > 0 {
		return false, fmt.Errorf("noodlewok: job ids must be lowercase UUIDs: %s", strings.Join(bad, ", "))
	}
	return c.cancelJobs(ctx, []string{"api", "jobs", "cancel"}, map[string]any{"job_ids": ids})
}

func (c *Client) cancelJobs(ctx context.Context, p []string, body any) (bool, error) {
	if body == nil {
		body = map[string]any{}
	}
	data, err := c.do(ctx, http.MethodPost, p, nil, body, jobsError)
	if err != nil {
		return false, err
	}
	o := obj(data)
	raw, ok := o["cancelled"]
	if !ok {
		return false, unexpected("/%s response has no cancelled field", strings.Join(p, "/"))
	}
	return boolean(raw), nil
}

// isJobID matches what ComfyUI's validate_job_id accepts: a UUID in canonical lowercase hyphenated form.
func isJobID(s string) bool {
	if len(s) != 36 {
		return false
	}
	for i := 0; i < len(s); i++ {
		ch := s[i]
		switch i {
		case 8, 13, 18, 23:
			if ch != '-' {
				return false
			}
		default:
			if !(ch >= '0' && ch <= '9' || ch >= 'a' && ch <= 'f') {
				return false
			}
		}
	}
	return true
}

// jobsError marks answers from servers without the route. They answer 405 (the path matches another route or
// the static file handler) or a 404 that isn't the jobs API's own JSON {"error": ...}.
func jobsError(code int, body []byte) error {
	err := httpError(code, body)
	_, hasError := obj(body)["error"]
	if code == http.StatusMethodNotAllowed || code == http.StatusNotFound && !hasError {
		return &jobsUnsupported{err.(*HTTPError)}
	}
	return err
}

type jobsUnsupported struct{ http *HTTPError }

func (e *jobsUnsupported) Error() string {
	return ErrJobsUnsupported.Error() + " (" + e.http.Message + ")"
}

func (e *jobsUnsupported) Unwrap() []error { return []error{ErrJobsUnsupported, e.http} }
