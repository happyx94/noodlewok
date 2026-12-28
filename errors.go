package noodlewok

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"
)

// maxErrorBody is how much of an error response body is kept on errors.
const maxErrorBody = 4000

// HTTPError means the server answered with an error status. Body is the start of the response body.
type HTTPError struct {
	StatusCode int
	Message    string
	Body       string
}

func (e *HTTPError) Error() string { return "noodlewok: " + e.Message }

// PromptRejected means /prompt refused the workflow, usually because it failed validation (a missing model, a
// bad input value, an unknown node class). NodeErrors maps node id to its errors as the server sent them.
type PromptRejected struct {
	StatusCode int
	// ErrorType is for example prompt_outputs_failed_validation or invalid_prompt.
	ErrorType  string
	Message    string
	Details    string
	NodeErrors map[string]json.RawMessage
	Body       string
}

func (e *PromptRejected) Error() string {
	s := "noodlewok: prompt rejected: " + e.Message
	if e.Details != "" {
		s += ": " + e.Details
	}
	if len(e.NodeErrors) > 0 {
		ids := make([]string, 0, len(e.NodeErrors))
		for id := range e.NodeErrors {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return nodeLess(ids[i], ids[j]) })
		s += " (nodes " + strings.Join(ids, ", ") + ")"
	}
	return s
}

// ExecutionFailed means a queued prompt failed while it ran.
type ExecutionFailed struct {
	PromptID         string
	NodeID           string
	NodeType         string
	ExceptionType    string
	ExceptionMessage string
	Traceback        []string
}

func (e *ExecutionFailed) Error() string {
	s := "noodlewok: prompt " + e.PromptID + " failed"
	if e.NodeID != "" {
		s += " at node " + e.NodeID
	}
	if e.NodeType != "" {
		s += " (" + e.NodeType + ")"
	}
	if m := strings.TrimSpace(e.ExceptionMessage); m != "" {
		s += ": " + m
	}
	return s
}

// ExecutionInterrupted means a queued prompt was interrupted before it finished.
type ExecutionInterrupted struct {
	PromptID string
	NodeID   string
}

func (e *ExecutionInterrupted) Error() string {
	s := "noodlewok: prompt " + e.PromptID + " was interrupted"
	if e.NodeID != "" {
		s += " at node " + e.NodeID
	}
	return s
}

// PromptLost means the prompt is neither queued, running nor in history anymore. Someone removed it from the
// queue, or the server restarted and lost it.
type PromptLost struct{ PromptID string }

func (e *PromptLost) Error() string {
	return "noodlewok: prompt " + e.PromptID + " is no longer queued and has no history"
}

// ErrUnexpectedResponse wraps responses this package couldn't make sense of.
// ErrJobsUnsupported means the server doesn't have the jobs API, or the part of it that was called. /api/jobs
// and /api/jobs/{id} need ComfyUI 0.6.0 or newer; the cancel calls need 0.26.0 or newer. The error also wraps
// the *[HTTPError] the server sent.
var ErrJobsUnsupported = errors.New("noodlewok: server doesn't support this jobs API call")

var ErrUnexpectedResponse = errors.New("noodlewok: unexpected response")

func unexpected(format string, a ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrUnexpectedResponse}, a...)...)
}

// clip keeps the first maxErrorBody bytes of body without splitting a UTF-8 sequence.
func clip(body []byte) string {
	if len(body) <= maxErrorBody {
		return strings.ToValidUTF8(string(body), "\uFFFD")
	}
	cut := maxErrorBody
	for cut > 0 && !utf8.RuneStart(body[cut]) {
		cut--
	}
	return strings.ToValidUTF8(string(body[:cut]), "\uFFFD") + "..."
}

func httpError(code int, body []byte) error {
	o := obj(body)
	msg := ""
	if e := obj(o["error"]); e != nil {
		msg = str(e["message"])
	} else {
		msg = str(o["error"])
	}
	m := fmt.Sprintf("HTTP %d", code)
	if msg != "" {
		m += ": " + msg
	}
	return &HTTPError{StatusCode: code, Message: m, Body: clip(body)}
}

func promptError(code int, body []byte) error {
	o := obj(body)
	raw, ok := o["error"]
	if !ok {
		return httpError(code, body)
	}
	e := obj(raw)
	var msg string
	if e == nil {
		s, isStr := strOK(raw)
		if !isStr {
			return httpError(code, body)
		}
		msg = s
	} else {
		msg = str(e["message"])
	}
	if msg == "" {
		msg = fmt.Sprintf("HTTP %d", code)
	}
	return &PromptRejected{
		StatusCode: code, ErrorType: str(e["type"]), Message: msg, Details: str(e["details"]),
		NodeErrors: obj(o["node_errors"]), Body: clip(body),
	}
}

type jobsUnsupported struct{ http *HTTPError }

func (e *jobsUnsupported) Error() string {
	return ErrJobsUnsupported.Error() + " (" + e.http.Message + ")"
}

func (e *jobsUnsupported) Unwrap() []error { return []error{ErrJobsUnsupported, e.http} }
