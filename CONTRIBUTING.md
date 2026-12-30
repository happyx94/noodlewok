# Contributing

Bug reports and PRs are welcome. Small focused PRs are easiest to review.

## Before you start

- For a new call or a behavior change, open an issue first so we can agree on the shape.
- Issues labeled `good first issue` are small and link the ComfyUI server code they wrap.
- Link the ComfyUI source (`server.py`, `app/`) for any endpoint you add or change, pinned to a tag. The client
  follows what the server does, not what a blog post or another client says.

## Running the checks

Go 1.23 is the oldest supported version and the library uses only the standard library. Please keep it that way.
CI runs these:

```sh
gofmt -l .
go vet ./... && go vet -tags integration ./...
go test -race -count=1 ./...
```

Unit tests use a fake server (`newTest` in `client_test.go`). Add one for every call you touch, checking the method,
path, query and body the client sends.

### Integration tests

CI also runs the `integration` tests against a real ComfyUI on CPU. To run them yourself, copy the test node and the
test model file into ComfyUI, start it and point the tests at it:

```sh
cp testdata/comfyui/noodlewok_sleep.py /path/to/ComfyUI/custom_nodes/
cp testdata/comfyui/noodlewok_meta.safetensors /path/to/ComfyUI/models/loras/
python main.py --cpu --listen 127.0.0.1 --port 8188   # in the ComfyUI folder
COMFYUI_URL=http://127.0.0.1:8188 go test -tags integration -race -count=1 -run Integration ./...
```

They're skipped when `COMFYUI_URL` isn't set. A new integration test also needs a line in the "Check the tests ran"
step of `.github/workflows/ci.yml`, so CI notices if it gets skipped.

## Other ports

The same client exists for [Kotlin](https://github.com/happyx94/noodlepot),
[Swift](https://github.com/happyx94/noodleladle) and [Rust](https://github.com/happyx94/noodlebowl). You don't need
to port your change. If it adds or changes a call, say so in the PR and I'll carry it over.

## Releases

Add a line for your change at the top of `CHANGELOG.md` under an `Unreleased` heading. Releases are tagged from
`main`.

## Security

Please report security problems privately, as described in [SECURITY.md](SECURITY.md).
