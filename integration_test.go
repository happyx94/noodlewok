//go:build integration

package noodlewok

import (
	"bytes"
	"context"
	"errors"
	"image"
	"image/color"
	"image/png"
	"os"
	"strings"
	"testing"
	"time"
)

// Run with: COMFYUI_URL=http://127.0.0.1:8188 go test -tags integration -run Integration -v
// Set COMFYUI_REQUIRED=1 to fail instead of skip when the server isn't set.
// The cancel tests also need testdata/comfyui/noodlewok_sleep.py copied into the server's custom_nodes folder.

func itClient(t *testing.T) *Client {
	t.Helper()
	u := os.Getenv("COMFYUI_URL")
	if u == "" {
		if os.Getenv("COMFYUI_REQUIRED") == "1" {
			t.Fatal("COMFYUI_URL not set")
		}
		t.Skip("COMFYUI_URL not set")
	}
	c, err := New(u)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func tinyPNG(t *testing.T, c color.RGBA) []byte {
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for y := 0; y < 8; y++ {
		for x := 0; x < 8; x++ {
			img.Set(x, y, c)
		}
	}
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

// invertWorkflow loads an input image, inverts it and saves it. Needs no models.
func invertWorkflow(t *testing.T, inputPath, prefix string) Workflow {
	w, err := ParseWorkflow([]byte(`{
		"1": {"class_type": "LoadImage", "inputs": {"image": ""}},
		"2": {"class_type": "ImageInvert", "inputs": {"image": ["1", 0]}},
		"3": {"class_type": "SaveImage", "inputs": {"images": ["2", 0], "filename_prefix": ""}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return w.MustSet("1", "image", inputPath).MustSet("3", "filename_prefix", prefix)
}

func TestIntegrationUploadRunDownload(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
	defer cancel()

	st, err := c.SystemStats(ctx)
	if err != nil || st.ComfyUIVersion == "" {
		t.Fatalf("system stats: %v %+v", err, st)
	}
	if info, err := c.ObjectInfoFor(ctx, "SaveImage"); err != nil || info == nil {
		t.Fatalf("object info: %v", err)
	}

	ref, err := c.UploadImage(ctx, bytes.NewReader(tinyPNG(t, color.RGBA{255, 0, 0, 255})), "noodlewok-red.png", &UploadOptions{Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Type != FolderInput {
		t.Errorf("upload type %q", ref.Type)
	}

	var seen []Event
	w := invertWorkflow(t, ref.InputPath(), "noodlewok_it_"+newUUID()[:8])
	h, err := c.Run(ctx, w, &RunOptions{OnEvent: func(e Event) error {
		seen = append(seen, e)
		return nil
	}})
	if err != nil {
		t.Fatal(err)
	}
	if !h.Succeeded() {
		t.Fatalf("not succeeded: %+v", h)
	}
	var executed, success bool
	for _, e := range seen {
		switch ev := e.(type) {
		case Executed:
			executed = executed || ev.NodeID == "3"
		case ExecutionSuccess:
			success = true
		}
	}
	if !executed || !success {
		t.Errorf("socket events missing (executed=%v success=%v): %d events", executed, success, len(seen))
	}

	files := h.FilesOfKind("images")
	if len(files) == 0 {
		t.Fatalf("no images in %+v", h.Outputs())
	}
	data, err := c.View(ctx, files[0].File)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	if r, g, b, _ := img.At(0, 0).RGBA(); r>>8 != 0 || g>>8 != 255 || b>>8 != 255 {
		t.Errorf("pixel not inverted: %d %d %d", r>>8, g>>8, b>>8)
	}
	var buf bytes.Buffer
	n, err := c.Download(ctx, files[0].File, &buf)
	if err != nil || n != int64(len(data)) {
		t.Errorf("download %d bytes, %v", n, err)
	}

	recent, err := c.History(ctx, 5, 0)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, r := range recent {
		found = found || r.PromptID == h.PromptID
	}
	if !found {
		t.Error("run missing from recent history")
	}
	if _, err := c.Queue(ctx); err != nil {
		t.Fatal(err)
	}
}

func TestIntegrationEventsStream(t *testing.T) {
	c := itClient(t)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	ref, err := c.UploadImage(ctx, bytes.NewReader(tinyPNG(t, color.RGBA{0, 255, 0, 255})), "noodlewok-green.png", &UploadOptions{Overwrite: true})
	if err != nil {
		t.Fatal(err)
	}
	s, err := c.Events(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	var queued *QueuedPrompt
	for {
		e, err := s.Next()
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := e.(Status); ok && queued == nil {
			// A fresh prefix so the server doesn't reuse a cached result.
			queued, err = c.QueuePrompt(ctx, invertWorkflow(t, ref.InputPath(), "noodlewok_ev_"+newUUID()[:8]), nil)
			if err != nil {
				t.Fatal(err)
			}
		}
		if ev, ok := e.(ExecutionSuccess); ok && queued != nil && ev.Prompt == queued.PromptID {
			return
		}
	}
}

func TestIntegrationBadWorkflowRejected(t *testing.T) {
	c := itClient(t)
	w, _ := ParseWorkflow([]byte(`{"1": {"class_type": "SaveImage", "inputs": {"filename_prefix": "x"}}}`))
	_, err := c.QueuePrompt(context.Background(), w, nil)
	var pr *PromptRejected
	if !errors.As(err, &pr) {
		t.Fatalf("want *PromptRejected, got %v", err)
	}
	if pr.StatusCode != 400 {
		t.Errorf("status %d", pr.StatusCode)
	}
	if _, ok := pr.NodeErrors["1"]; !ok {
		t.Errorf("node 1 not in node errors: %s", strings.Join(keys(pr.NodeErrors), ","))
	}
}

func keys[V any](m map[string]V) []string {
	var out []string
	for k := range m {
		out = append(out, k)
	}
	return out
}
