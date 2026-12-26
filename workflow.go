package noodlewok

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
)

// Workflow is a workflow in ComfyUI's API format: a map from node id to {"class_type": ..., "inputs": {...}}.
//
// Get one from ComfyUI with Workflow > Export (API). The regular save format (with nodes and links arrays) is
// for the editor and the server won't run it; [ParseWorkflow] rejects it with a hint.
//
// A Workflow is a value: [Workflow.Set] returns a changed copy and leaves the original alone. Numbers keep their
// exact text, so 64-bit seeds survive a round trip.
type Workflow struct {
	nodes map[string]map[string]any
}

// Errors from [ParseWorkflow] and [Workflow.Set].
var (
	ErrNotAnObject  = errors.New("noodlewok: workflow JSON must be an object")
	ErrEditorFormat = errors.New("noodlewok: this is an editor workflow, not the API format; in ComfyUI use Workflow > Export (API) and load that file")
	ErrMissingClass = errors.New("noodlewok: node has no class_type; is this an API-format workflow?")
	ErrNoSuchNode   = errors.New("noodlewok: no such node")
	ErrBadValue     = errors.New("noodlewok: input value can't be encoded as JSON")
)

// ParseWorkflow parses an API-format workflow.
func ParseWorkflow(data []byte) (Workflow, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	var top any
	if err := dec.Decode(&top); err != nil {
		return Workflow{}, fmt.Errorf("noodlewok: workflow is not valid JSON: %w", err)
	}
	if dec.More() {
		return Workflow{}, errors.New("noodlewok: workflow has trailing data after the JSON object")
	}
	m, ok := top.(map[string]any)
	if !ok {
		return Workflow{}, ErrNotAnObject
	}
	if _, hasNodes := m["nodes"].([]any); hasNodes {
		if _, hasLinks := m["links"]; hasLinks {
			return Workflow{}, ErrEditorFormat
		}
	}
	w := Workflow{nodes: make(map[string]map[string]any, len(m))}
	for id, v := range m {
		node, ok := v.(map[string]any)
		if !ok {
			return Workflow{}, fmt.Errorf("%w (node %s)", ErrMissingClass, id)
		}
		if _, ok := node["class_type"].(string); !ok {
			return Workflow{}, fmt.Errorf("%w (node %s)", ErrMissingClass, id)
		}
		w.nodes[id] = node
	}
	return w, nil
}

// NodeIDs lists node ids, numeric ids in number order.
func (w Workflow) NodeIDs() []string {
	ids := make([]string, 0, len(w.nodes))
	for id := range w.nodes {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return nodeLess(ids[i], ids[j]) })
	return ids
}

// ClassType is the class_type of a node, or "" if there is no such node.
func (w Workflow) ClassType(nodeID string) string {
	s, _ := w.nodes[nodeID]["class_type"].(string)
	return s
}

// Title is the title the editor showed for a node (_meta.title), if the export kept it.
func (w Workflow) Title(nodeID string) string {
	meta, _ := w.nodes[nodeID]["_meta"].(map[string]any)
	s, _ := meta["title"].(string)
	return s
}

// Input returns one input value of a node, decoded with numbers as [json.Number]. Links to other nodes show up
// as ["nodeId", outputIndex] arrays. ok is false when the node or input doesn't exist.
func (w Workflow) Input(nodeID, name string) (value any, ok bool) {
	inputs, _ := w.nodes[nodeID]["inputs"].(map[string]any)
	value, ok = inputs[name]
	return deepCopy(value), ok
}

// NodesOfClass lists ids of nodes with this class_type, for example KSampler or SaveImage.
func (w Workflow) NodesOfClass(classType string) []string {
	var out []string
	for _, id := range w.NodeIDs() {
		if w.ClassType(id) == classType {
			out = append(out, id)
		}
	}
	return out
}

// NodesTitled lists ids of nodes with this editor title.
func (w Workflow) NodesTitled(title string) []string {
	var out []string
	for _, id := range w.NodeIDs() {
		if w.Title(id) == title {
			out = append(out, id)
		}
	}
	return out
}

// Set returns a copy with one input of one node set to value. value can be anything encoding/json can encode,
// including uint64 seeds and [json.RawMessage]. It fails if the node doesn't exist.
func (w Workflow) Set(nodeID, name string, value any) (Workflow, error) {
	node, ok := w.nodes[nodeID]
	if !ok {
		return Workflow{}, fmt.Errorf("%w: %s", ErrNoSuchNode, nodeID)
	}
	enc, err := json.Marshal(value)
	if err != nil {
		return Workflow{}, fmt.Errorf("%w: %v", ErrBadValue, err)
	}
	dec := json.NewDecoder(bytes.NewReader(enc))
	dec.UseNumber()
	var v any
	if err := dec.Decode(&v); err != nil {
		return Workflow{}, fmt.Errorf("%w: %v", ErrBadValue, err)
	}
	newNode := make(map[string]any, len(node))
	for k, x := range node {
		newNode[k] = x
	}
	oldInputs, _ := node["inputs"].(map[string]any)
	inputs := make(map[string]any, len(oldInputs)+1)
	for k, x := range oldInputs {
		inputs[k] = x
	}
	inputs[name] = v
	newNode["inputs"] = inputs
	nodes := make(map[string]map[string]any, len(w.nodes))
	for k, x := range w.nodes {
		nodes[k] = x
	}
	nodes[nodeID] = newNode
	return Workflow{nodes: nodes}, nil
}

// MustSet is [Workflow.Set] that panics on error, for chaining in tests and examples.
func (w Workflow) MustSet(nodeID, name string, value any) Workflow {
	out, err := w.Set(nodeID, name, value)
	if err != nil {
		panic(err)
	}
	return out
}

// MarshalJSON encodes the workflow as the object to send as "prompt".
func (w Workflow) MarshalJSON() ([]byte, error) {
	if w.nodes == nil {
		return []byte("{}"), nil
	}
	return json.Marshal(w.nodes)
}

// UnmarshalJSON parses an API-format workflow, like [ParseWorkflow].
func (w *Workflow) UnmarshalJSON(data []byte) error {
	p, err := ParseWorkflow(data)
	if err != nil {
		return err
	}
	*w = p
	return nil
}

func deepCopy(v any) any {
	switch x := v.(type) {
	case map[string]any:
		m := make(map[string]any, len(x))
		for k, e := range x {
			m[k] = deepCopy(e)
		}
		return m
	case []any:
		a := make([]any, len(x))
		for i, e := range x {
			a[i] = deepCopy(e)
		}
		return a
	default:
		return v
	}
}
