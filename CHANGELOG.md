# Changelog

## Unreleased

- Docs: when cleanup looks for a prompt whose queue request failed or was cancelled before the reply (at about 0.3s and 0.6s), and that one showing up later can still run.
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
