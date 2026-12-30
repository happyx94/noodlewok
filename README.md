# noodlewok

[![Go Reference](https://pkg.go.dev/badge/github.com/happyx94/noodlewok.svg)](https://pkg.go.dev/github.com/happyx94/noodlewok)
[![CI](https://github.com/happyx94/noodlewok/actions/workflows/ci.yml/badge.svg)](https://github.com/happyx94/noodlewok/actions/workflows/ci.yml)

Go client for a self-hosted [ComfyUI](https://github.com/Comfy-Org/ComfyUI) server. Queue a workflow, follow its progress over the websocket, then download the outputs. Standard library only, no dependencies.

Unofficial. Not affiliated with or endorsed by Comfy Org. It talks to the server API that a ComfyUI install serves on port 8188. It's the Go sibling of [noodlepot](https://github.com/happyx94/noodlepot) (Kotlin), [noodleladle](https://github.com/happyx94/noodleladle) (Swift) and [noodlebowl](https://github.com/happyx94/noodlebowl) (Rust).

```
go get github.com/happyx94/noodlewok
```

## Run a workflow

Export the workflow from ComfyUI with **Workflow > Export (API)**. The regular save format is for the editor and the server won't run it.

```go
c, err := noodlewok.New("http://127.0.0.1:8188")
if err != nil {
	log.Fatal(err)
}

raw, err := os.ReadFile("workflow_api.json")
if err != nil {
	log.Fatal(err)
}
w, err := noodlewok.ParseWorkflow(raw)
if err != nil {
	log.Fatal(err)
}
w = w.MustSet("6", "text", "a lighthouse at dusk, oil painting").
	MustSet("3", "seed", 42)

h, err := c.Run(ctx, w, &noodlewok.RunOptions{
	OnEvent: func(e noodlewok.Event) error {
		if p, ok := e.(noodlewok.Progress); ok {
			fmt.Printf("%s: %d/%d\n", p.NodeID, p.Value, p.Max)
		}
		return nil
	},
})
if err != nil {
	log.Fatal(err)
}

for _, out := range h.FilesOfKind("images") {
	f, err := os.Create(filepath.Base(out.File.Filename)) // the name comes from the server
	if err != nil {
		log.Fatal(err)
	}
	if _, err := c.Download(ctx, out.File, f); err != nil {
		log.Fatal(err)
	}
	f.Close()
}
```

`Run` opens its own websocket, queues the prompt, waits for it to finish and returns the history entry. If the socket can't connect or drops, it polls `/history` instead. Errors you can check with `errors.As`:

- `*PromptRejected` when validation fails, with the per-node errors
- `*ExecutionFailed` when a node fails
- `*ExecutionInterrupted` when the prompt is interrupted
- `*PromptLost` if the prompt vanishes from the queue without history

If the run ends early (the context is cancelled, `OnEvent` returns an error) the prompt is cancelled on the server. On ComfyUI 0.26.0 and newer that's the jobs API's cancel call, which the server checks and acts on in one step. On older servers the prompt is taken off the queue, and if it's already running it gets interrupted by its prompt id, only after checking it's the one running. Servers from 0.3.57 on also check the id on their side. Older ones don't, so there's a small window where a job that just started could be hit. Single failed history or queue checks (a timeout, a 5xx from a proxy) are retried. If the queue request failed or was cancelled before its reply came back, the prompt may still reach the server. Cleanup checks for it twice, at about 0.3s and again at about 0.6s or later. A prompt that shows up in the queue after that can still run. A 4xx answer means the request was turned away, so cleanup makes one quick pass instead. Either way cleanup gives up after about 10s if the server stops answering.

Node ids are strings from the exported file. When you don't want to hard-code them, `NodesOfClass("KSampler")` and `NodesTitled("Positive")` look them up. Titles come from `_meta.title`, so renaming a node in the editor gives it a stable handle. `Set` returns a new workflow and leaves the old one alone. Numbers are kept as written, so seeds up to `math.MaxUint64` survive a round trip.

## Images in

```go
ref, err := c.UploadImage(ctx, bytes.NewReader(pngData), "cat.png", nil)
w = w.MustSet("10", "image", ref.InputPath()) // a LoadImage node
```

The server can rename the upload when a file with that name exists, so use the returned ref. `InputPath` includes the subfolder when there is one. `UploadMask` uploads a mask for an image already on the server; if that image doesn't exist the server still answers 200 but writes nothing.

## Events

```go
s, err := c.Events(ctx)
if err != nil {
	log.Fatal(err)
}
defer s.Close()
for {
	e, err := s.Next()
	if err != nil {
		break // io.EOF when the server closed the socket
	}
	switch ev := e.(type) {
	case noodlewok.Executing:
		fmt.Println("running node", ev.NodeID)
	case noodlewok.Preview:
		showPreview(ev.MIMEType, ev.Data)
	case noodlewok.ExecutionError:
		fmt.Println(ev.Failure)
	}
}
```

The socket closes when `ctx` ends or you call `Close`. The server keeps one socket per client id and a second one silently takes over, so open it once per `Client`. `Run` uses a separate id and doesn't clash. The server sends prompt events to the socket whose client id queued the prompt, so prompts queued with `QueuePrompt` on the same client show up there. Messages the library doesn't model yet arrive as `Unknown` with the raw data.

## Other calls

Core calls go to the `/api` paths (`/api/prompt`, `/api/queue` and so on), which every tagged ComfyUI release serves; ComfyUI 0.50.0 deprecates the unprefixed copies. On a server or proxy that only answers the old paths, the first 404 makes the client check `/system_stats` and use the old paths from then on. `ViewURL` returns an `/api/view` URL until then. The websocket stays at `/ws`, which isn't deprecated.

| Call | Endpoint |
| --- | --- |
| `QueuePrompt` | `POST /api/prompt` |
| `Queue`, `DeleteFromQueue`, `ClearQueue` | `/api/queue` |
| `Interrupt` | `POST /api/interrupt` |
| `CancelPrompt`, `CancelPrompts` | `POST /api/jobs/{id}/cancel`, or `/api/queue` and `/api/interrupt` on older servers |
| `History`, `HistoryFor`, `DeleteHistory`, `ClearHistory` | `/api/history` |
| `View`, `Download`, `ViewURL` | `GET /api/view` |
| `UploadImage`, `UploadMask` | `/api/upload/image`, `/api/upload/mask` |
| `ObjectInfo`, `ObjectInfoFor` | `/api/object_info` |
| `SystemStats` | `/api/system_stats` |
| `ModelFolders`, `Models`, `ModelMetadata`, `Embeddings` | `/api/models`, `/api/view_metadata`, `/api/embeddings` |
| `Free` | `POST /api/free` |
| `Jobs`, `Job`, `CancelJob`, `CancelJobs` | `/api/jobs` |
| `UserFiles`, `ReadUserFile`, `WriteUserFile`, `MoveUserFile`, `DeleteUserFile` | `/api/userdata` |
| `Settings`, `Setting`, `SetSetting`, `SetSettings` | `/api/settings` |

Responses that vary a lot between servers and custom nodes (`ObjectInfo`, history `Raw`, node outputs) come back as `json.RawMessage`.

## Cancelling a prompt

```go
cancelled, err := c.CancelPrompt(ctx, promptID)
```

`CancelPrompt` stops a prompt whether it's waiting or running, on any server. It uses the jobs API's cancel call where the server has it (0.26.0 on). Older servers get a queue delete plus an interrupt by id, which only stops that prompt from 0.3.57 on. A 404 or 405 from the jobs call (for a UUID prompt id) switches the client to the older calls for good. On servers that check the id, a running prompt is waited on: the call returns once the server no longer lists it as running, resending the cancel meanwhile, for up to about 5s. A node that never checks for interrupts can make it take the full 5s. A finished or unknown id gives `false`, not an error. An error doesn't mean nothing was cancelled, since a later step can fail after an earlier one went through. To stop a prompt started with `Run`, cancel the context you passed to `Run` instead; it cleans up the same way.

To cancel several at once:

```go
cancelled, err := c.CancelPrompts(ctx, ids...)
```

`CancelPrompts` returns the ids that had something to cancel. It goes through `CancelPrompt` for each one, pending prompts first in the order they would run and a running one last, so stopping one doesn't hand the worker to another prompt from the list. ComfyUI's batch call (`CancelJobs`) only says whether any of them was cancelled, so it isn't used here. It stops at the first error and returns what it cancelled before that.

## Jobs

ComfyUI 0.6.0 added a jobs API that lists queued, running and finished prompts in one place, with filters and paging. The job id is the prompt id.

```go
page, err := c.Jobs(ctx, &noodlewok.JobsQuery{
	Status: []noodlewok.JobStatus{noodlewok.JobPending, noodlewok.JobInProgress},
	Limit:  20,
})
if err != nil {
	log.Fatal(err)
}
for _, j := range page.Jobs {
	fmt.Println(j.ID, j.Status, j.Created)
}

j, err := c.Job(ctx, promptID) // nil if the server doesn't know the id
if err != nil {
	log.Fatal(err)
}
if j != nil {
	fmt.Println(j.Status, len(j.Files()))
}

cancelled, err := c.CancelJob(ctx, promptID)
if err != nil {
	log.Fatal(err)
}
fmt.Println("cancelled:", cancelled)
```

`Job` adds outputs for finished jobs, and `Files` lists them like a history entry does. `CancelJob` and `CancelJobs` interrupt a running job or take a pending one off the queue; a finished or unknown id gives `false`, not an error. `CancelJobs` only takes lowercase UUIDs, like the server, and checks them before sending.

Versions: the list and single-job calls need ComfyUI 0.6.0 or newer, the `cancelled` status 0.9.0 (older servers call those jobs failed) and the cancel calls 0.26.0. On an older server the calls fail with an error matching `ErrJobsUnsupported`.

## Saved workflows and other user files

ComfyUI keeps each user's files in a user data folder on the server: the workflows saved from the web app (under `workflows/`), `comfy.settings.json`, templates and so on. These calls read and write that folder, so you can back up saved workflows, push a workflow into a server's sidebar, or clean up old ones.

```go
files, err := c.UserFiles(ctx, "workflows", &noodlewok.UserFilesOptions{Recurse: true})
if errors.Is(err, noodlewok.ErrUserFileNotFound) {
	files = nil // nothing saved yet; the server makes the folder on the first save
} else if err != nil {
	log.Fatal(err)
}
for _, f := range files {
	data, err := c.ReadUserFile(ctx, f.Path) // f.Path includes "workflows/"
	if err != nil {
		log.Fatal(err)
	}
	dst := filepath.Join("backup", filepath.FromSlash(f.Path))
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(dst, data, 0o644); err != nil {
		log.Fatal(err)
	}
}

// Shows up in the web app's workflow sidebar. Fails with ErrUserFileExists if the file is
// already there; pass &noodlewok.UserFileOptions{Overwrite: true} to replace it.
_, err = c.WriteUserFile(ctx, "workflows/portrait.json", raw, nil)
```

`MoveUserFile` renames or moves a file and `DeleteUserFile` removes one. Neither write nor move replaces an existing file unless `Overwrite` is set. With `Overwrite` set, moving onto an existing folder puts the file inside it; without it you get `ErrUserFileExists`. Every call except one refused with a 403 creates the missing parent folders of its path on the server, even when it then fails: reading or deleting a missing `a/b/c.json` leaves an empty `a/b` behind. Listing a path that is a file gives an empty list. Paths are relative to the user folder; `UserFiles(ctx, ".", nil)` lists the top of it. An empty path, one starting with `/`, or `.` or `..` on its own elsewhere gives `ErrInvalidUserPath`, and the server refuses paths that lead outside the folder with a 403. A missing file or folder gives an error matching `ErrUserFileNotFound`. A proxy that doesn't forward these paths also answers 404, so it matches too.

Workflows saved from the web app are in the UI format (nodes and links), not the API format that `Run` takes. Use the web app's "Export (API)" for a workflow you want to run from code.

Settings are the web app's settings, keyed by id:

```go
palette, err := c.Setting(ctx, "Comfy.ColorPalette") // nil if not set
err = c.SetSetting(ctx, "Comfy.ColorPalette", "dark")
err = c.SetSettings(ctx, map[string]any{"Comfy.Sidebar.Size": "small"})
```

On a server started with `--multi-user`, ComfyUI picks the user from the `Comfy-User` header, so pass the user's id with `WithHeader("Comfy-User", id)`. Without that flag every request uses the default user. With it, an id the server doesn't know gets an error, not the default user's files.

`Setting` returns nil both for a setting that was never set and one set to null; there's no call to remove a setting. The server rewrites the whole settings file on each save without a lock, so two saves at the same time can lose one change.

A `/` inside a path is sent as `%2F`, the way the web app sends it. Avoid a `%` followed by two hex digits in file and folder names (`50%25.json`, say): ComfyUI decodes those twice.

## Auth and proxies

ComfyUI has no auth of its own. If yours sits behind a reverse proxy that needs a header, pass it:

```go
c, err := noodlewok.New("https://example.com/comfy",
	noodlewok.WithHeader("Authorization", "Bearer "+token))
```

The headers go on every request, including the websocket upgrade. A path prefix in the base URL is kept for every call. When a redirect goes to another scheme, host or port (an http to https hop on the same host counts), the client drops these headers along with `Authorization`, `Proxy-Authorization` and `Cookie`. That also holds when you pass your own `http.Client` with `WithHTTPClient`; the client is copied and your `CheckRedirect` still runs. `ViewURL` is a plain URL and doesn't carry the headers.

## Compatibility

- Go 1.23 or newer.
- Tested in CI against ComfyUI v0.50.0 running on CPU: upload, run, websocket events, download, a rejected prompt, and cancelling a run while it runs or waits in the queue, with and without the websocket, an interrupt from another client (the prompt is interrupted or dropped, other prompts keep running), the jobs API (listing, paging, single jobs and cancelling), `CancelPrompt` and `CancelPrompts` on both the jobs API and the older calls, and user data files and settings.

## License

Apache-2.0. ComfyUI is a trademark of Comfy Org.
