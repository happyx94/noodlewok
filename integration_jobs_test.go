//go:build integration

package noodlewok

import (
	"bytes"
	"context"
	"errors"
	"image/color"
	"testing"
	"time"
)

func jobStatusIs(c *Client, id string, want JobStatus) func(ctx context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		j, err := c.Job(ctx, id)
		return err == nil && j != nil && j.Status == want, err
	}
}

func pageHas(p *JobPage, id string) bool {
	for _, j := range p.Jobs {
		if j.ID == id {
			return true
		}
	}
	return false
}

// A job shows up as in_progress, then completed with its outputs. A job behind it shows up as pending.
func TestIntegrationJobsLifecycle(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)

	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()
	ref, err := c.UploadImage(ctx, bytes.NewReader(tinyPNG(t, color.RGBA{0, 0, 255, 255})), "noodlewok-blue.png", &UploadOptions{Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}

	// The sleep job holds the queue long enough to see the second one wait behind it.
	sleeper, err := c.QueuePrompt(ctx, sleepWorkflow(t, 12), nil)
	if err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "the sleep job to run", jobStatusIs(c, sleeper.PromptID, JobInProgress))

	wf := "noodlewok-it-" + newUUID()
	saver, err := c.QueuePrompt(ctx, invertWorkflow(t, ref.InputPath(), "noodlewok_jobs_"+newUUID()[:8]), &QueueOptions{
		ExtraData: map[string]any{"extra_pnginfo": map[string]any{"workflow": map[string]any{"id": wf}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	j, err := c.Job(ctx, saver.PromptID)
	if err != nil || j == nil || j.Status != JobPending || j.WorkflowID != wf || j.Created.IsZero() {
		t.Fatalf("queued job: %+v %v", j, err)
	}
	pending, err := c.Jobs(ctx, &JobsQuery{Status: []JobStatus{JobPending}})
	if err != nil || !pageHas(pending, saver.PromptID) || pageHas(pending, sleeper.PromptID) {
		t.Fatalf("pending list: %+v %v", pending, err)
	}
	running, err := c.Jobs(ctx, &JobsQuery{Status: []JobStatus{JobInProgress}})
	if err != nil || !pageHas(running, sleeper.PromptID) || pageHas(running, saver.PromptID) {
		t.Fatalf("running list: %+v %v", running, err)
	}

	waitUntil(t, 2*time.Minute, "the saver job to complete", jobStatusIs(c, saver.PromptID, JobCompleted))
	j, err = c.Job(ctx, saver.PromptID)
	if err != nil || j == nil {
		t.Fatalf("finished job: %v", err)
	}
	if j.OutputsCount < 1 || j.PreviewOutput == nil || j.ExecutionStatus == nil || j.Workflow == nil || j.Failure() != nil {
		t.Errorf("finished job missing fields: %+v", j)
	}
	if j.Started.IsZero() || j.Ended.Before(j.Started) || j.Started.Before(j.Created) {
		t.Errorf("times: created %v started %v ended %v", j.Created, j.Started, j.Ended)
	}
	files := j.Files()
	if len(files) != 1 || files[0].NodeID != "3" || files[0].Kind != "images" {
		t.Fatalf("files %+v", files)
	}
	if data, err := c.View(ctx, files[0].File); err != nil || len(data) == 0 {
		t.Errorf("view output: %d bytes, %v", len(data), err)
	}

	// Newest first by default; the sleep job was created just before the saver.
	page, err := c.Jobs(ctx, &JobsQuery{Status: []JobStatus{JobCompleted}, Limit: 1})
	if err != nil || len(page.Jobs) != 1 || page.Jobs[0].ID != saver.PromptID || !page.HasMore || page.Total < 2 || page.Limit != 1 {
		t.Fatalf("first page: %+v %v", page, err)
	}
	page, err = c.Jobs(ctx, &JobsQuery{Status: []JobStatus{JobCompleted}, Limit: 1, Offset: 1})
	if err != nil || len(page.Jobs) != 1 || page.Jobs[0].ID != sleeper.PromptID || page.Offset != 1 {
		t.Fatalf("second page: %+v %v", page, err)
	}
	byWF, err := c.Jobs(ctx, &JobsQuery{WorkflowID: wf})
	if err != nil || byWF.Total != 1 || len(byWF.Jobs) != 1 || byWF.Jobs[0].ID != saver.PromptID {
		t.Fatalf("by workflow id: %+v %v", byWF, err)
	}

	_, err = c.Jobs(ctx, &JobsQuery{Status: []JobStatus{"nope"}})
	var he *HTTPError
	if !errors.As(err, &he) || he.StatusCode != 400 || errors.Is(err, ErrJobsUnsupported) {
		t.Errorf("bad status filter: %v", err)
	}
}

// CancelJob interrupts a running job, which then reads as cancelled. A second cancel is a no-op.
func TestIntegrationJobCancelRunning(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	id := newUUID()
	if _, err := c.QueuePrompt(ctx, sleepWorkflow(t, 120), &QueueOptions{PromptID: id}); err != nil {
		t.Fatal(err)
	}
	// Wait for the node itself to run: an interrupt sent the moment a prompt is listed as running can be lost.
	for {
		e, err := s.Next()
		if err != nil {
			t.Fatalf("events: %v", err)
		}
		if ev, ok := e.(Executing); ok && ev.Prompt == id && ev.NodeID == "1" {
			break
		}
	}
	if j, err := c.Job(ctx, id); err != nil || j == nil || j.Status != JobInProgress {
		t.Fatalf("running job: %+v %v", j, err)
	}
	ok, err := c.CancelJob(ctx, id)
	if err != nil || !ok {
		t.Fatalf("cancel: %v %v", ok, err)
	}
	waitUntil(t, 30*time.Second, "a cancelled job", jobStatusIs(c, id, JobCancelled))
	j, err := c.Job(ctx, id)
	if err != nil || j == nil || j.Failure() != nil || j.Ended.IsZero() {
		t.Errorf("cancelled job: %+v %v", j, err)
	}
	cancelled, err := c.Jobs(ctx, &JobsQuery{Status: []JobStatus{JobCancelled}})
	if err != nil || !pageHas(cancelled, id) {
		t.Errorf("cancelled list: %+v %v", cancelled, err)
	}
	if ok, err := c.CancelJob(ctx, id); err != nil || ok {
		t.Errorf("second cancel: %v %v", ok, err)
	}
}

// CancelJobs drops a pending job and stops a running one; finished and unknown ids are no-ops.
func TestIntegrationJobCancelBatch(t *testing.T) {
	c := itClient(t)
	needSleepNode(t, c)
	settle(t, c)
	defer settle(t, c)

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	done := newUUID()
	if _, err := c.Run(ctx, sleepWorkflow(t, 0), &RunOptions{PromptID: done}); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.CancelJobs(ctx, done, newUUID()); err != nil || ok {
		t.Errorf("finished and unknown ids: %v %v", ok, err)
	}

	running := newUUID()
	if _, err := c.QueuePrompt(ctx, sleepWorkflow(t, 120), &QueueOptions{PromptID: running}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, 30*time.Second, "the first job to run", jobStatusIs(c, running, JobInProgress))
	pending := newUUID()
	if _, err := c.QueuePrompt(ctx, sleepWorkflow(t, 120), &QueueOptions{PromptID: pending}); err != nil {
		t.Fatal(err)
	}
	if ok, err := c.CancelJobs(ctx, pending, done); err != nil || !ok {
		t.Fatalf("cancel pending: %v %v", ok, err)
	}
	// A dequeued job never ran, so it has no history and the server forgets it.
	if j, err := c.Job(ctx, pending); err != nil || j != nil {
		t.Errorf("dequeued job still known: %+v %v", j, err)
	}
	if j, err := c.Job(ctx, running); err != nil || j == nil || j.Status != JobInProgress {
		t.Fatalf("running job hit by the batch: %+v %v", j, err)
	}

	// Retry while the node may not have started yet; an early interrupt can be lost.
	waitUntil(t, 30*time.Second, "a cancelled job", func(ctx context.Context) (bool, error) {
		if _, err := c.CancelJobs(ctx, running); err != nil {
			return false, err
		}
		time.Sleep(500 * time.Millisecond)
		return jobStatusIs(c, running, JobCancelled)(ctx)
	})

	if _, err := c.CancelJobs(ctx, done, "NOT-A-UUID"); err == nil {
		t.Error("malformed id: want error")
	}
}

func TestIntegrationJobNotFound(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	id := newUUID()
	if j, err := c.Job(ctx, id); err != nil || j != nil {
		t.Errorf("unknown job: %+v %v", j, err)
	}
	if ok, err := c.CancelJob(ctx, id); err != nil || ok {
		t.Errorf("cancel unknown job: %v %v", ok, err)
	}
}
