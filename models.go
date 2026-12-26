package noodlewok

import (
	"encoding/json"
	"sort"
)

// Server folders for [FileRef.Type].
const (
	Input  = "input"
	Output = "output"
	Temp   = "temp"
)

// FileRef is a file on the server, as ComfyUI names it in history outputs and upload responses.
type FileRef struct {
	Filename  string
	Subfolder string
	// Type is the server folder: [Input], [Output] or [Temp].
	Type string
}

// InputPath is the value a LoadImage-style node expects for this file: subfolder/filename, or just the filename
// when there is no subfolder.
func (f FileRef) InputPath() string {
	if f.Subfolder == "" {
		return f.Filename
	}
	return f.Subfolder + "/" + f.Filename
}

func (f FileRef) String() string { return f.Type + "/" + f.InputPath() }

// OutputFile is one file listed under a node's output in a history entry.
type OutputFile struct {
	// NodeID is the node that produced it.
	NodeID string
	// Kind is the output key it was listed under, for example images, gifs, video or audio.
	Kind string
	File FileRef
}

// QueuedPrompt is the server's answer to a queued prompt.
type QueuedPrompt struct {
	PromptID string
	// Number is the queue position number the server gave it.
	Number float64
	// NodeErrors has validation errors for output nodes that were skipped. Usually empty.
	NodeErrors map[string]json.RawMessage
}

// StatusMessage is one status message recorded in a history entry, for example execution_start.
type StatusMessage struct {
	Event string
	Data  map[string]json.RawMessage
}

// HistoryEntry is one finished (or failed) prompt from /history. Raw has everything the server sent.
type HistoryEntry struct {
	PromptID string
	Raw      map[string]json.RawMessage
}

func (h *HistoryEntry) status() map[string]json.RawMessage { return obj(h.Raw["status"]) }

// StatusText is "success" or "error", or "" on servers that don't report it.
func (h *HistoryEntry) StatusText() string { return str(h.status()["status_str"]) }

// Completed is true once the server marked the prompt complete.
func (h *HistoryEntry) Completed() bool { return boolean(h.status()["completed"]) }

// Succeeded is true when the prompt completed without an execution error.
func (h *HistoryEntry) Succeeded() bool { return h.Completed() && h.StatusText() != "error" }

// Outputs is the output per node id, as the server sent it.
func (h *HistoryEntry) Outputs() map[string]map[string]json.RawMessage {
	out := map[string]map[string]json.RawMessage{}
	for id, v := range obj(h.Raw["outputs"]) {
		if o := obj(v); o != nil {
			out[id] = o
		}
	}
	return out
}

// Messages are the status messages the server recorded.
func (h *HistoryEntry) Messages() []StatusMessage {
	var out []StatusMessage
	for _, m := range arr(h.status()["messages"]) {
		a := arr(m)
		if len(a) == 0 {
			continue
		}
		name, ok := strOK(a[0])
		if !ok {
			continue
		}
		var data map[string]json.RawMessage
		if len(a) > 1 {
			data = obj(a[1])
		}
		out = append(out, StatusMessage{Event: name, Data: data})
	}
	return out
}

// Files lists every file in Outputs, sorted by node id and then output kind. UI-only entries without a filename
// are skipped.
func (h *HistoryEntry) Files() []OutputFile {
	outs := h.Outputs()
	ids := make([]string, 0, len(outs))
	for id := range outs {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return nodeLess(ids[i], ids[j]) })
	var files []OutputFile
	for _, id := range ids {
		kinds := make([]string, 0, len(outs[id]))
		for k := range outs[id] {
			kinds = append(kinds, k)
		}
		sort.Strings(kinds)
		for _, k := range kinds {
			for _, f := range fileRefs(outs[id][k]) {
				files = append(files, OutputFile{NodeID: id, Kind: k, File: f})
			}
		}
	}
	return files
}

// FilesOfKind lists files of one kind, for example "images".
func (h *HistoryEntry) FilesOfKind(kind string) []OutputFile {
	var out []OutputFile
	for _, f := range h.Files() {
		if f.Kind == kind {
			out = append(out, f)
		}
	}
	return out
}

func historyList(m map[string]json.RawMessage) []HistoryEntry {
	ids := make([]string, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	var out []HistoryEntry
	for _, id := range ids {
		if o := obj(m[id]); o != nil {
			out = append(out, HistoryEntry{PromptID: id, Raw: o})
		}
	}
	return out
}

// QueueItem is one item in the server queue.
type QueueItem struct {
	Number   float64
	PromptID string
	// Raw is the queue tuple as the server sent it: number, prompt id, prompt, extra data, outputs.
	Raw []json.RawMessage
}

// QueueState is the running and pending items.
type QueueState struct {
	Running []QueueItem
	Pending []QueueItem
}

func queueItems(raw json.RawMessage) []QueueItem {
	var out []QueueItem
	for _, v := range arr(raw) {
		a := arr(v)
		if len(a) < 2 {
			continue
		}
		id, ok := strOK(a[1])
		if !ok {
			continue
		}
		out = append(out, QueueItem{Number: float(a[0]), PromptID: id, Raw: a})
	}
	return out
}

func (q *QueueState) has(id string) bool {
	for _, it := range append(append([]QueueItem{}, q.Running...), q.Pending...) {
		if it.PromptID == id {
			return true
		}
	}
	return false
}

// Device is one compute device from /system_stats.
type Device struct {
	Name      string
	Type      string
	VRAMTotal int64
	VRAMFree  int64
}

// SystemStats is the server's /system_stats answer. Raw has everything the server sent.
type SystemStats struct {
	ComfyUIVersion string
	PythonVersion  string
	OS             string
	Devices        []Device
	Raw            map[string]json.RawMessage
}

func systemStatsFrom(m map[string]json.RawMessage) *SystemStats {
	sys := obj(m["system"])
	s := &SystemStats{
		ComfyUIVersion: str(sys["comfyui_version"]),
		PythonVersion:  str(sys["python_version"]),
		OS:             str(sys["os"]),
		Raw:            m,
	}
	for _, d := range arr(m["devices"]) {
		o := obj(d)
		if o == nil {
			continue
		}
		s.Devices = append(s.Devices, Device{
			Name: str(o["name"]), Type: str(o["type"]),
			VRAMTotal: int64(float(o["vram_total"])), VRAMFree: int64(float(o["vram_free"])),
		})
	}
	return s
}
