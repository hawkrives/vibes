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
installed in its own image layer so they cache and update independently — plus
any `[env]` vars from the config baked into the image config.

> ⚠️ This is an **example/demo** of the BuildKit frontend mechanism, not a
> production tool. It keeps the LLB graph deliberately simple so the code is
> easy to read.

## Why a frontend instead of `mise oci build`?

`mise oci build` runs mise **on the host**, so it installs tools for the host's
OS/arch — a macOS host can't build a correct `linux/arm64` image because it
would pull macOS tools. ([the mise docs call this out](https://mise.jdx.dev/cli/oci.html).)

A BuildKit frontend sidesteps this entirely. It doesn't run the work itself; it
emits a low-level build graph (LLB) that **BuildKit executes inside Linux
containers on the requested target platform** (using QEMU emulation for
cross-arch). So you don't need to manually spin up a Linux container — BuildKit
*is* that container:

```bash
# Correct linux/arm64 + linux/amd64 images, even from a macOS host:
docker buildx build -f mise.toml --platform linux/amd64,linux/arm64 -t my-toolbox .
```

The other goal is reuse: because the output is an ordinary OCI image in your
buildx workflow, you can consume it as a base or as a named build context in
another build:

```bash
docker buildx build \
  --build-context toolbox=docker-image://my-toolbox \
  -f Dockerfile .
```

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

See [`main.go`](./main.go). For each requested platform the flow is:

1. **Read the config.** `filename` (set by `-f`) is read out of the build
   context via a tiny LLB `local` op and parsed as TOML to enumerate tools.
2. **Lean on mise.** Rather than reimplementing mise's logic, the frontend
   embeds the *entire* config at `/etc/mise/config.toml` and points mise at it
   (`MISE_CONFIG_FILE`), so tools, `[env]`, and settings all drive the build.
3. **One layer per tool.** It runs `mise install <tool>@<version>` **once per
   tool** (after `mise trust`), so bumping a single tool only invalidates that
   tool's content blob — the same caching property as `mise oci build`. Tools
   are sorted for deterministic, reproducible layers.
4. **Bake the environment.** A final step captures `mise env --json` (PATH
   additions + `[env]` vars + tool-provided vars like `GOROOT`) and the
   frontend reads it back and writes it into the image config `Env`. Tools work
   at runtime without re-activating mise.
5. **Attach the image config** under `containerimage.config`, with the target
   OS/arch and labels listing the bundled tools. Multiple platforms are
   assembled into a manifest list.

```
FROM jdxcode/mise:latest              ← base layer
  └─ embed /etc/mise/config.toml      ← layer
       └─ mise install jq@1.7         ← layer
            └─ mise install node@20        ← layer
                 └─ mise install python@3.12   ← layer
                      └─ mise install ripgrep@latest  ← layer
                           └─ mise env --json (baked into image config)
```

### Options

| Option | How to pass | Default |
| --- | --- | --- |
| Config file | `-f <file>` | `mise.toml` |
| Target platform(s) | `--platform <list>` | `linux/amd64` |
| Base image | `--build-arg BASE_IMAGE=<ref>` | `docker.io/jdxcode/mise:latest` |

Cross-arch builds (e.g. `linux/arm64` from an amd64 host) need QEMU/binfmt
registered in the builder, e.g. `docker run --privileged --rm tonistiigi/binfmt --install all`.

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
a mise config directly, without a Docker daemon. This project reproduces the
same ideas — one layer per tool, embedded `[env]` vars — as a BuildKit frontend
so the same `mise.toml` plugs into the existing `docker buildx` / `docker build`
workflow, including multi-platform manifests, CI caching, and registry tooling.
The key behavioral difference is *where the tools install*: `mise oci build`
uses the host's mise, while this frontend installs inside BuildKit's Linux
worker on the requested target platform.

## References

- BuildKit custom frontends: https://docs.docker.com/build/buildkit/frontend/
- LLB & gateway client: https://github.com/moby/buildkit
- mise: https://mise.jdx.dev
- `mise oci build`: https://mise.jdx.dev/cli/oci.html
