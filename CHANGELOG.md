# Changelog

## 0.1.0 (2026-12-26)

First release.

- `Client`: queue, run and wait, queue and history management, interrupt, `/view` downloads, image and mask uploads, `object_info`, `system_stats`, models and `free`.
- `Run` follows the prompt over its own websocket and falls back to polling history. Cancelling removes the prompt from the queue, or interrupts it if it's the one running.
- `Events` streams websocket events, including binary previews and progress text.
- `Workflow` for API-format workflows with copy-on-write input edits and lookup by class or title.
- Headers you pass are dropped on cross-origin redirects.
- A response that isn't JSON (a proxy login page, say) is an error, not an empty queue or missing history.
