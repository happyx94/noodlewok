# Changelog

## 0.6.0 (2026-12-30)

- Added `Client.ModelMetadata`, which reads the metadata block of a `.safetensors` model file through
  `/api/view_metadata`. Thanks @JuanWithJunJie (#3).

## 0.5.1 (2026-12-30)

- Fixed the `MoveUserFile` docs: moving onto an existing folder fails with `ErrUserFileExists` unless `Overwrite` is set, the same as moving onto a file. Only with `Overwrite` does the server move the file into the folder.
- `.` and `..` on their own are now refused with `ErrInvalidUserPath` before anything is sent, like an empty path. `UserFiles` still takes `"."`, which lists the top of the user data folder; that is now documented.
- The README notes that every call except one refused with a 403 creates the missing parent folders on the server, even when it then fails, and that listing a path that is a file gives an empty list.

## 0.5.0 (2026-12-30)

- Saved workflows and other user data files: `UserFiles` lists a folder such as `workflows` (optionally with subfolders) and returns paths you can pass straight back; `ReadUserFile`, `WriteUserFile`, `MoveUserFile` and `DeleteUserFile` work on single files. Write and move don't replace an existing file unless `UserFileOptions.Overwrite` is set. A missing file gives an error matching `ErrUserFileNotFound`, a refused overwrite one matching `ErrUserFileExists`; both also wrap the `*HTTPError`. An empty path or one starting with `/` gives `ErrInvalidUserPath`. Errors keep the server's reason phrase (such as "Invalid filename") when the body is empty.
- Web app settings: `Settings`, `Setting`, `SetSetting` and `SetSettings`. An empty id gives `ErrInvalidSettingID`.
- New integration tests run both against a real ComfyUI, including a path with a space and a non-ASCII letter, overwrites, refused overwrites and a path outside the user folder.

## 0.4.1 (2026-12-28)

- `New` no longer repeats the base URL in its errors. It used `url.URL.Redacted`, which only masks a password in user info, so `user:pass@host:8188` (no scheme, so `user` parsed as the scheme) or a `?token=` query or fragment showed up in the error as is.

## 0.4.0 (2026-12-28)

- New `CancelPrompts` cancels several prompts and returns the ids that had something to cancel. Each id goes through `CancelPrompt`, pending prompts first in run order and a running one last, so stopping one doesn't hand the worker to another prompt from the list. It doesn't use `POST /api/jobs/cancel`, since that call only reports whether any id was cancelled. It stops at the first error and returns what it cancelled before it.
- New integration test runs `CancelPrompts` against a real ComfyUI on both paths: three pending prompts and a running one, two of the pending ones cancelled, the third left to finish.

## 0.3.0 (2026-12-28)

- New `CancelPrompt` stops a pending or running prompt on any server. On ComfyUI 0.26.0 and newer it uses `POST /api/jobs/{id}/cancel`, which the server checks and acts on in one step, so it can't hit another prompt that started in between. Older servers get a queue delete plus an interrupt by id, only if `/api/queue` lists the prompt as running. On servers that check the id (0.26.0 on, or 0.3.57 on with the older calls) it waits for a running prompt to stop, resending the cancel meanwhile, for up to about 5s.
- `Run`'s cleanup now uses the same jobs cancel call when the server has it, resent while the prompt is still listed as running. Older servers get the same calls as before.
- New integration tests run `CancelPrompt` against a real ComfyUI on both paths, and the late queue request test now covers both too.

## 0.2.1 (2026-12-28)

- Core calls now use the `/api` paths (`/api/prompt`, `/api/queue`, `/api/history`, `/api/view` and the rest). ComfyUI 0.50.0 deprecates the unprefixed routes and logs a warning for each one used. Every tagged ComfyUI release (0.0.1 on) serves `/api`. On a server or proxy that only answers the old paths, the first 404 makes the client check `/system_stats`, then it stays on the old paths. A 404 for something that's really missing costs one check when the server answers it clearly; an unclear answer (a proxy asking for auth, a login page) is checked again on the next 404. The websocket stays at `/ws`.
- `ViewURL` now returns an `/api/view` URL.
- CI fails if the server logs an unprefixed-route warning during the integration tests.

## 0.2.0 (2026-12-27)

- Jobs API: `Jobs` lists queued, running and finished prompts with status and workflow filters, sorting and paging; `Job` gets one job with its outputs; `CancelJob` and `CancelJobs` cancel jobs whatever state they're in. Needs ComfyUI 0.6.0 (list and get) or 0.26.0 (cancel). Older servers give an error matching `ErrJobsUnsupported`; only the jobs API's own "Job not found" makes `Job` return nil.
- CI runs the jobs API against a real ComfyUI too.
- New integration test: a queue request that reaches the server between cleanup's two passes is taken off the queue by the second one. It never runs, no interrupt is sent, and the prompt in front of it keeps running.

## 0.1.2 (2026-12-26)

- All of `Run`'s cleanup now fits in about 10s even when the server stops answering. Before, each step had its own 5s limit, so a hung server could hold up the return for 20s or more.
- A 4xx answer to the queue request (from the server or a proxy in front of it) now gets one quick cleanup pass, since the request was turned away. Before, cleanup waited and checked twice as if the prompt might still be on its way.
- Docs: say when cleanup looks for a prompt whose queue request failed or was cancelled before the reply (about 0.3s and 0.6s), and that one showing up later can still run.
- New integration tests for `Run` without a websocket (polling history): finishing, cancelling while it runs or waits in the queue, and an interrupt from another client.

## 0.1.1 (2026-12-26)

- Cancelling a `Run` right as its prompt starts now stops it. ComfyUI lists a prompt as running a moment before it can be interrupted, so on ComfyUI 0.3.57 and newer (where `/interrupt` honors `prompt_id`) the cleanup resends the interrupt while the prompt is still listed as running, for up to 5s. Older servers still get a single interrupt.
- Fixed a data race in `Events` (and so `Run`) when the context ended while the socket was opening.
- `Run` no longer calls `OnEvent` for an event that arrives after the context ended.
- CI runs new integration tests against a real ComfyUI for cancelling a run while it runs, while it waits in the queue and around the queue request, plus `DeleteFromQueue`, targeted `Interrupt` and closing `Events` on cancel.

## 0.1.0 (2026-12-26)

First release.

- `Client`: queue, run and wait, queue and history management, interrupt, `/view` downloads, image and mask uploads, `object_info`, `system_stats`, models and `free`.
- `Run` follows the prompt over its own websocket and falls back to polling history. Cancelling removes the prompt from the queue, or interrupts it if it's the one running.
- `Events` streams websocket events, including binary previews and progress text.
- `Workflow` for API-format workflows with copy-on-write input edits and lookup by class or title.
- Headers you pass are dropped on cross-origin redirects.
- A response that isn't JSON (a proxy login page, say) is an error, not an empty queue or missing history.
