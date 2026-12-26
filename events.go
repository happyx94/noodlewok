package noodlewok

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"sort"
)

// Event is one message from the ComfyUI websocket. Switch on the concrete type:
//
//	switch e := ev.(type) {
//	case noodlewok.Progress:
//		fmt.Println(e.NodeID, e.Value, e.Max)
//	case noodlewok.Executed:
//		fmt.Println(e.Files())
//	}
//
// New event types may be added in minor releases, and messages this package doesn't model arrive as [Unknown].
// Only this package implements Event.
//
// The events [ExecutionError] and [Interrupted] are what the socket reports; [Client.Run] turns them into the
// errors *[ExecutionFailed] and *[ExecutionInterrupted].
type Event interface {
	// PromptID is the prompt the event is about, or "" when the server didn't say.
	PromptID() string
	isEvent()
}

// Status is a queue status message. SID is set on the first status after connecting.
type Status struct {
	QueueRemaining int // -1 when the server didn't send it
	SID            string
}

// ExecutionStart means the prompt started running.
type ExecutionStart struct{ Prompt string }

// ExecutionCached lists nodes that were skipped because their cached output was reused.
type ExecutionCached struct {
	Prompt string
	Nodes  []string
}

// Executing means a node started running. Done is true when the server sent a null node, which older servers
// use to say the prompt finished.
type Executing struct {
	Prompt      string
	NodeID      string
	DisplayNode string
	Done        bool
}

// Progress is step progress inside a node, such as sampler steps.
type Progress struct {
	Prompt string
	NodeID string
	Value  int
	Max    int
}

// Executed means a node finished and produced Output, for example {"images": [...]}.
type Executed struct {
	Prompt string
	NodeID string
	Output map[string]json.RawMessage
}

// ExecutionSuccess means the whole prompt finished without errors.
type ExecutionSuccess struct{ Prompt string }

// ExecutionError carries the failure of a node.
type ExecutionError struct{ Failure *ExecutionFailed }

// Interrupted means the prompt was interrupted.
type Interrupted struct {
	Prompt string
	NodeID string
}

// Preview is a live preview image while a sampler runs. MIMEType is image/jpeg or image/png.
type Preview struct {
	MIMEType string
	Data     []byte
	Prompt   string
	NodeID   string
}

// Text is progress text a node sent, for example from a downloader node.
type Text struct {
	NodeID string
	Text   string
}

// Unknown is a message this package doesn't model yet. Text messages keep their data in Data. Binary messages
// show up with Type "binary:<n>" and the whole message in Binary.
type Unknown struct {
	Type   string
	Data   json.RawMessage
	Binary []byte
	Prompt string
}

func (Status) PromptID() string             { return "" }
func (e ExecutionStart) PromptID() string   { return e.Prompt }
func (e ExecutionCached) PromptID() string  { return e.Prompt }
func (e Executing) PromptID() string        { return e.Prompt }
func (e Progress) PromptID() string         { return e.Prompt }
func (e Executed) PromptID() string         { return e.Prompt }
func (e ExecutionSuccess) PromptID() string { return e.Prompt }
func (e Interrupted) PromptID() string      { return e.Prompt }
func (e Preview) PromptID() string          { return e.Prompt }
func (Text) PromptID() string               { return "" }
func (e Unknown) PromptID() string          { return e.Prompt }
func (Status) isEvent()                     {}
func (ExecutionStart) isEvent()             {}
func (ExecutionCached) isEvent()            {}
func (Executing) isEvent()                  {}
func (Progress) isEvent()                   {}
func (Executed) isEvent()                   {}
func (ExecutionSuccess) isEvent()           {}
func (ExecutionError) isEvent()             {}
func (Interrupted) isEvent()                {}
func (Preview) isEvent()                    {}
func (Text) isEvent()                       {}
func (Unknown) isEvent()                    {}

func (e ExecutionError) PromptID() string {
	if e.Failure == nil {
		return ""
	}
	return e.Failure.PromptID
}

// Files lists the files in the node's output, sorted by output key.
func (e Executed) Files() []FileRef {
	keys := make([]string, 0, len(e.Output))
	for k := range e.Output {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var out []FileRef
	for _, k := range keys {
		out = append(out, fileRefs(e.Output[k])...)
	}
	return out
}

// ParseTextEvent parses a text websocket message. It returns nil if the message isn't a {"type", "data"} object.
func ParseTextEvent(msg []byte) Event {
	var m struct {
		Type *string         `json:"type"`
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(msg, &m); err != nil || m.Type == nil {
		return nil
	}
	d := obj(m.Data)
	pid := str(d["prompt_id"])
	switch *m.Type {
	case "status":
		rem := -1
		var st struct {
			Status struct {
				ExecInfo struct {
					QueueRemaining *json.Number `json:"queue_remaining"`
				} `json:"exec_info"`
			} `json:"status"`
		}
		if json.Unmarshal(m.Data, &st) == nil && st.Status.ExecInfo.QueueRemaining != nil {
			if n, err := st.Status.ExecInfo.QueueRemaining.Int64(); err == nil {
				rem = int(n)
			}
		}
		return Status{QueueRemaining: rem, SID: str(d["sid"])}
	case "execution_start":
		return ExecutionStart{Prompt: pid}
	case "execution_cached":
		return ExecutionCached{Prompt: pid, Nodes: strs(d["nodes"])}
	case "executing":
		node := d["node"]
		return Executing{Prompt: pid, NodeID: str(node), DisplayNode: str(d["display_node"]), Done: isNull(node)}
	case "progress":
		return Progress{Prompt: pid, NodeID: str(d["node"]), Value: num(d["value"]), Max: num(d["max"])}
	case "executed":
		node, ok := strOK(d["node"])
		if !ok {
			return Unknown{Type: *m.Type, Data: m.Data, Prompt: pid}
		}
		return Executed{Prompt: pid, NodeID: node, Output: obj(d["output"])}
	case "execution_success":
		return ExecutionSuccess{Prompt: pid}
	case "execution_error":
		return ExecutionError{Failure: failureFrom(pid, d)}
	case "execution_interrupted":
		return Interrupted{Prompt: pid, NodeID: str(d["node_id"])}
	default:
		return Unknown{Type: *m.Type, Data: m.Data, Prompt: pid}
	}
}

// ParseBinaryEvent parses a binary websocket message: preview images (types 1 and 4) and node text (type 3).
func ParseBinaryEvent(msg []byte) Event {
	if len(msg) < 4 {
		return Unknown{Type: "binary", Binary: bytes.Clone(msg)}
	}
	kind := binary.BigEndian.Uint32(msg)
	rest := msg[4:]
	bad := Unknown{Type: "binary:" + itoa(int(kind)), Binary: bytes.Clone(msg)}
	switch kind {
	case 1:
		if len(rest) < 4 {
			return bad
		}
		mime := "image/jpeg"
		if binary.BigEndian.Uint32(rest) == 2 {
			mime = "image/png"
		}
		return Preview{MIMEType: mime, Data: bytes.Clone(rest[4:])}
	case 3:
		node, tail, ok := lenString(rest)
		if !ok {
			return bad
		}
		return Text{NodeID: node, Text: string(tail)}
	case 4:
		meta, tail, ok := lenString(rest)
		if !ok {
			return bad
		}
		var m map[string]json.RawMessage
		if json.Unmarshal([]byte(meta), &m) != nil || m == nil {
			return bad
		}
		mime := str(m["image_type"])
		if mime == "" {
			mime = "image/png"
		}
		return Preview{MIMEType: mime, Data: bytes.Clone(tail), Prompt: str(m["prompt_id"]), NodeID: str(m["node_id"])}
	default:
		return bad
	}
}

func lenString(b []byte) (string, []byte, bool) {
	if len(b) < 4 {
		return "", nil, false
	}
	n := binary.BigEndian.Uint32(b)
	if uint64(n) > uint64(len(b)-4) {
		return "", nil, false
	}
	return string(b[4 : 4+n]), b[4+n:], true
}

func failureFrom(pid string, d map[string]json.RawMessage) *ExecutionFailed {
	return &ExecutionFailed{
		PromptID:         pid,
		NodeID:           str(d["node_id"]),
		NodeType:         str(d["node_type"]),
		ExceptionType:    str(d["exception_type"]),
		ExceptionMessage: str(d["exception_message"]),
		Traceback:        strs(d["traceback"]),
	}
}
