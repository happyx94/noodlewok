// Package noodlewok is a client for a self-hosted ComfyUI server: queue a workflow, follow its progress over
// the websocket, then download the outputs. Standard library only.
//
//	c, err := noodlewok.New("http://127.0.0.1:8188")
//	if err != nil { ... }
//	raw, _ := os.ReadFile("workflow_api.json")
//	w, err := noodlewok.ParseWorkflow(raw)
//	if err != nil { ... }
//	w = w.MustSet("6", "text", "a lighthouse at dusk, oil painting").MustSet("3", "seed", 42)
//	h, err := c.Run(ctx, w, nil)
//	if err != nil { ... }
//	for _, out := range h.FilesOfKind("images") {
//		img, _ := c.View(ctx, out.File)
//		os.WriteFile(filepath.Base(out.File.Filename), img, 0o644)
//	}
//
// Unofficial; not affiliated with or endorsed by Comfy Org.
package noodlewok
