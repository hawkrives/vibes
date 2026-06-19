# mise-oci-frontend

A custom **Docker buildx / BuildKit frontend** that turns a
[mise](https://mise.jdx.dev) config file into a **layered OCI image** — one
layer per tool — in the spirit of
[`mise oci build`](https://mise.jdx.dev/cli/oci.html).

Instead of writing a Dockerfile, you point buildx at a `mise.toml`:

```toml
# syntax=ghcr.io/hawkrives/mise-oci-frontend:latest

[tools]
node = "20"
python = "3.12"
ripgrep = "latest"
```

```bash
docker buildx build -f mise.toml -t my-toolbox .
docker run --rm my-toolbox node --version
```

The result is an image with `node`, `python`, and `ripgrep` on `PATH`, each
installed in its own image layer so they cache and update independently.

> ⚠️ This is an **example/demo** of the BuildKit frontend mechanism, not a
> production tool. It targets a single platform (`linux/amd64`) and keeps the
> LLB graph deliberately simple so the code is easy to read.

## What is a `#syntax` frontend?

When BuildKit sees a `# syntax=<image>` directive on the first line of a build
file, it pulls that image and hands the build off to it. The default frontend
is `docker/dockerfile`, which is why ordinary Dockerfiles work — but the file
format is entirely up to the frontend.

A frontend is just a container image whose entrypoint speaks the
[BuildKit gateway gRPC protocol](https://docs.docker.com/build/buildkit/frontend/).
BuildKit execs it, the frontend reads the build file + options, emits a
low-level build graph ([LLB](https://github.com/moby/buildkit#exploring-llb)),
asks BuildKit to solve it, and returns a reference plus an OCI image config.

Because a `mise.toml` uses `#` for comments, the `# syntax=` line is a
**no-op to mise but meaningful to buildx** — the same file is both a valid
mise config and a valid build definition.

## How this frontend works

See [`main.go`](./main.go). The flow is:

1. **Read the config.** `filename` (set by `-f`) is read out of the build
   context via a tiny LLB `local` op and parsed as TOML.
2. **Normalize the `[tools]` table.** Each entry may be a version string, a
   list of versions, or an inline table (`{ version = "1.22" }`) — matching
   mise's schema. Tools are sorted for deterministic, reproducible layers.
3. **Build layered LLB.** Starting `FROM` a base image that ships `mise`
   (`jdxcode/mise` by default), it runs `mise use --global <tool>@<version>`
   **once per tool**. Each `Run` becomes its own image layer.
4. **Attach an image config.** Sets `PATH` to include mise's shim directory,
   a `mise exec --` entrypoint, and labels listing the bundled tools, then
   returns it under `containerimage.config`.

```
FROM jdxcode/mise:latest          ← base layer
  └─ mise use --global jq@1.7     ← layer
       └─ mise use --global node@20    ← layer
            └─ mise use --global python@3.12   ← layer
                 └─ mise use --global ripgrep@latest  ← layer
```

### Options

| Option | How to pass | Default |
| --- | --- | --- |
| Config file | `-f <file>` | `mise.toml` |
| Base image | `--build-arg BASE_IMAGE=<ref>` | `docker.io/jdxcode/mise:latest` |

## Building the frontend image

The frontend must be published somewhere buildx can pull it (or loaded into
your local image store):

```bash
# Build & load locally for testing
docker buildx build -t mise-oci-frontend:dev --load .

# Or publish for use via #syntax
docker buildx build -t ghcr.io/hawkrives/mise-oci-frontend:latest --push .
```

Then reference it from a `mise.toml` (see [`examples/`](./examples)):

```toml
# syntax=ghcr.io/hawkrives/mise-oci-frontend:latest
[tools]
node = "20"
```

### Using a locally-built frontend without publishing

`# syntax=` resolves against a registry, so for pure-local iteration you can
bypass the directive and invoke the frontend image directly:

```bash
docker buildx build \
  --build-context dockerfile=. \
  -f examples/mise.toml \
  --build-arg BUILDKIT_SYNTAX=mise-oci-frontend:dev \
  -t my-toolbox examples/
```

## Developing

```bash
go test ./...      # parser + config unit tests (offline)
go vet ./...
go build ./...
```

`go mod tidy` currently trips over a transitive *test-only* dependency
conflict in BuildKit v0.13.x (`cloud.google.com/go/compute/metadata`); it does
not affect `go build`/`go test`, so the pinned `go.mod`/`go.sum` are committed
as-is.

## Relationship to `mise oci build`

[`mise oci`](https://mise.jdx.dev/cli/oci.html) builds layered OCI images from
a mise config directly, without a Docker daemon. This project reproduces that
idea as a BuildKit frontend so the same `mise.toml` plugs into the existing
`docker buildx` / `docker build` workflow, CI caching, and registry tooling.

## References

- BuildKit custom frontends: https://docs.docker.com/build/buildkit/frontend/
- LLB & gateway client: https://github.com/moby/buildkit
- mise: https://mise.jdx.dev
- `mise oci build`: https://mise.jdx.dev/cli/oci.html
