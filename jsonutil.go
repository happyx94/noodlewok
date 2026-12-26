package noodlewok

import (
	"bytes"
	"encoding/json"
	"strconv"
)

func obj(raw json.RawMessage) map[string]json.RawMessage {
	var m map[string]json.RawMessage
	if json.Unmarshal(raw, &m) != nil {
		return nil
	}
	return m
}

func arr(raw json.RawMessage) []json.RawMessage {
	var a []json.RawMessage
	if json.Unmarshal(raw, &a) != nil {
		return nil
	}
	return a
}

// strOK reads a JSON string, or a number as its text (ComfyUI node ids are usually strings but some custom
// nodes send numbers).
func strOK(raw json.RawMessage) (string, bool) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return "", false
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s, true
	}
	var n json.Number
	if raw[0] != '"' && json.Unmarshal(raw, &n) == nil {
		return n.String(), true
	}
	return "", false
}

func str(raw json.RawMessage) string {
	s, _ := strOK(raw)
	return s
}

func strs(raw json.RawMessage) []string {
	var out []string
	for _, v := range arr(raw) {
		if s, ok := strOK(v); ok {
			out = append(out, s)
		}
	}
	return out
}

func num(raw json.RawMessage) int {
	var f float64
	if json.Unmarshal(raw, &f) != nil {
		return 0
	}
	return int(f)
}

func float(raw json.RawMessage) float64 {
	var f float64
	_ = json.Unmarshal(raw, &f)
	return f
}

func boolean(raw json.RawMessage) bool {
	var b bool
	_ = json.Unmarshal(raw, &b)
	return b
}

func isNull(raw json.RawMessage) bool {
	raw = bytes.TrimSpace(raw)
	return len(raw) == 0 || string(raw) == "null"
}

func itoa(n int) string { return strconv.Itoa(n) }

// fileRefs reads a JSON array of {"filename", "subfolder", "type"} objects and skips entries without a name.
func fileRefs(raw json.RawMessage) []FileRef {
	var out []FileRef
	for _, v := range arr(raw) {
		if f, ok := fileRefFrom(obj(v), FolderOutput); ok {
			out = append(out, f)
		}
	}
	return out
}

// fileRefFrom reads one file object; defType is used when the server left out "type".
func fileRefFrom(o map[string]json.RawMessage, defType string) (FileRef, bool) {
	if o == nil {
		return FileRef{}, false
	}
	name, ok := strOK(o["filename"])
	if !ok {
		name, ok = strOK(o["name"])
	}
	if !ok || name == "" {
		return FileRef{}, false
	}
	t := str(o["type"])
	if t == "" {
		t = defType
	}
	return FileRef{Filename: name, Subfolder: str(o["subfolder"]), Type: t}, true
}

// nodeLess orders node ids: numeric ids by value, then everything else as text.
func nodeLess(a, b string) bool {
	na, ea := strconv.ParseInt(a, 10, 64)
	nb, eb := strconv.ParseInt(b, 10, 64)
	switch {
	case ea == nil && eb == nil:
		if na != nb {
			return na < nb
		}
		return a < b
	case ea == nil:
		return true
	case eb == nil:
		return false
	}
	return a < b
}
