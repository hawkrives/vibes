// Command mise-oci-frontend is a custom BuildKit (Docker buildx) frontend.
//
// It implements the BuildKit gateway protocol so it can be used as a
// "#syntax" frontend. Instead of a Dockerfile, the build input is a mise
// config file (https://mise.jdx.dev). The frontend reads the config and
// produces a layered OCI image — one layer per tool — with the fully
// resolved mise environment baked into the image config, much like
// `mise oci build` (https://mise.jdx.dev/cli/oci.html).
//
// Why a frontend instead of `mise oci build`?
//
// `mise oci build` runs mise on the host, so it installs tools for the host's
// OS/arch — a macOS host cannot build a correct linux/arm64 image. A BuildKit
// frontend instead emits a low-level build graph (LLB) that BuildKit executes
// inside Linux containers on the *requested target platform* (using QEMU for
// cross-arch). So `docker buildx build --platform linux/arm64 -f mise.toml .`
// produces a real Linux/arm64 image regardless of the host.
//
// Usage (see ./examples):
//
//	# mise.toml
//	#syntax=ghcr.io/hawkrives/mise-oci-frontend:latest
//	[tools]
//	node = "20"
//	[env]
//	NODE_ENV = "production"
//
//	docker buildx build -f mise.toml --platform linux/amd64,linux/arm64 .
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/containerd/containerd/platforms"
	"github.com/moby/buildkit/client/llb"
	"github.com/moby/buildkit/exporter/containerimage/exptypes"
	"github.com/moby/buildkit/frontend/gateway/client"
	"github.com/moby/buildkit/frontend/gateway/grpcclient"
	"github.com/moby/buildkit/util/appcontext"
	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
	"github.com/pkg/errors"
)

// BuildKit frontend option keys and the well-known local context names.
const (
	localNameDockerfile = "dockerfile"
	keyFilename         = "filename"
	keyPlatform         = "platform"
	keyBaseImage        = "build-arg:BASE_IMAGE"
)

// defaultBaseImage already ships the `mise` binary, so we only need to run
// `mise install` on top of it. Override per-build with --build-arg BASE_IMAGE.
const defaultBaseImage = "docker.io/jdxcode/mise:latest"

// Paths and locations used inside the build. We embed the config at a fixed
// path and point mise at it so the *entire* config (tools, [env], settings)
// drives the build — and remains available at runtime.
const (
	miseDataDir    = "/root/.local/share/mise"
	miseShims      = miseDataDir + "/shims"
	miseConfigPath = "/etc/mise/config.toml"
	miseEnvPath    = "/etc/mise/env.json"
	imagePath      = miseShims + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
)

func main() {
	if err := grpcclient.RunFromEnvironment(appcontext.Context(), build); err != nil {
		panic(err)
	}
}

func build(ctx context.Context, c client.Client) (*client.Result, error) {
	opts := c.BuildOpts().Opts

	// `-f mise.toml` is forwarded by buildx as the "filename" option.
	filename := opts[keyFilename]
	if filename == "" {
		filename = "mise.toml"
	}

	configData, err := readConfigFile(ctx, c, filename)
	if err != nil {
		return nil, err
	}
	cfg, err := parseConfig(configData)
	if err != nil {
		return nil, err
	}
	tools := cfg.tools()
	if len(tools) == 0 {
		return nil, errors.Errorf("%s declared no tools under a [tools] table", filename)
	}

	baseImage := opts[keyBaseImage]
	if baseImage == "" {
		baseImage = defaultBaseImage
	}

	targets, err := targetPlatforms(opts)
	if err != nil {
		return nil, err
	}

	res := client.NewResult()
	expPlatforms := &exptypes.Platforms{Platforms: make([]exptypes.Platform, len(targets))}

	for i, p := range targets {
		ref, imgConfig, err := buildPlatform(ctx, c, p, baseImage, filename, configData, tools)
		if err != nil {
			return nil, errors.Wrapf(err, "platform %s", platforms.Format(p))
		}

		key := platforms.Format(p)
		expPlatforms.Platforms[i] = exptypes.Platform{ID: key, Platform: p}

		if len(targets) == 1 {
			res.SetRef(ref)
			res.AddMeta(exptypes.ExporterImageConfigKey, imgConfig)
		} else {
			res.AddRef(key, ref)
			res.AddMeta(fmt.Sprintf("%s/%s", exptypes.ExporterImageConfigKey, key), imgConfig)
		}
	}

	if len(targets) > 1 {
		dt, err := json.Marshal(expPlatforms)
		if err != nil {
			return nil, err
		}
		res.AddMeta(exptypes.ExporterPlatformsKey, dt)
	}

	return res, nil
}

// buildPlatform produces the layered image for a single target platform and
// returns the solved reference plus its OCI image config. All exec steps run
// under platform p, so mise installs tools for p's OS/arch (cross-arch builds
// use QEMU emulation in the BuildKit worker).
func buildPlatform(ctx context.Context, c client.Client, p ocispecs.Platform, baseImage, filename string, configData []byte, tools []tool) (client.Reference, []byte, error) {
	state := llb.Image(baseImage,
		llb.Platform(p),
		llb.WithCustomNamef("FROM %s", baseImage),
	).
		AddEnv("PATH", imagePath).
		AddEnv("MISE_DATA_DIR", miseDataDir).
		AddEnv("MISE_CONFIG_FILE", miseConfigPath).
		AddEnv("MISE_YES", "1")

	// Embed the full config so the whole of mise (tools, [env], settings)
	// drives the build and is present at runtime.
	state = state.File(
		llb.Mkdir(path.Dir(miseConfigPath), 0o755, llb.WithParents(true)).
			Mkfile(miseConfigPath, 0o644, configData),
		llb.WithCustomNamef("embed %s", filename),
	)

	// Trust the embedded config so non-interactive install/env work.
	state = state.Run(
		llb.Shlexf("mise trust %s", miseConfigPath),
		llb.WithCustomName("mise trust"),
	).Root()

	// One exec — and therefore one image layer — per tool, so bumping a single
	// tool only invalidates that tool's blob (same property as `mise oci build`).
	for _, t := range tools {
		state = state.Run(
			llb.Shlexf("mise install %s", t.spec()),
			llb.WithCustomNamef("mise install %s", t.spec()),
		).Root()
	}

	// Capture the fully-resolved environment (PATH additions + [env] vars) so
	// we can bake it into the image config, like `mise oci build` does.
	state = state.Run(
		llb.Args([]string{"sh", "-c", "mise env --json > " + miseEnvPath}),
		llb.WithCustomName("mise env --json"),
	).Root()

	def, err := state.Marshal(ctx, llb.Platform(p))
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to marshal build definition")
	}
	r, err := c.Solve(ctx, client.SolveRequest{Definition: def.ToPB()})
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to solve build")
	}
	ref, err := r.SingleRef()
	if err != nil {
		return nil, nil, err
	}

	envData, err := ref.ReadFile(ctx, client.ReadRequest{Filename: miseEnvPath})
	if err != nil {
		return nil, nil, errors.Wrap(err, "failed to read resolved mise env")
	}

	imgConfig, err := imageConfig(p, tools, envData)
	if err != nil {
		return nil, nil, err
	}
	return ref, imgConfig, nil
}

// readConfigFile loads the mise config file out of the build context. It is
// fetched as its own tiny LLB op so the metadata pass never needs the full
// build context.
func readConfigFile(ctx context.Context, c client.Client, filename string) ([]byte, error) {
	src := llb.Local(
		localNameDockerfile,
		llb.IncludePatterns([]string{filename}),
		llb.SessionID(c.BuildOpts().SessionID),
		llb.WithCustomNamef("[internal] load %s", filename),
	)
	def, err := src.Marshal(ctx)
	if err != nil {
		return nil, errors.Wrap(err, "failed to marshal config source")
	}
	res, err := c.Solve(ctx, client.SolveRequest{Definition: def.ToPB()})
	if err != nil {
		return nil, errors.Wrap(err, "failed to solve config source")
	}
	ref, err := res.SingleRef()
	if err != nil {
		return nil, err
	}
	data, err := ref.ReadFile(ctx, client.ReadRequest{Filename: filename})
	if err != nil {
		return nil, errors.Wrapf(err, "failed to read %s", filename)
	}
	return data, nil
}

// targetPlatforms parses buildx's "platform" option (comma-separated), falling
// back to linux/amd64 when nothing is requested.
func targetPlatforms(opts map[string]string) ([]ocispecs.Platform, error) {
	raw := strings.TrimSpace(opts[keyPlatform])
	if raw == "" {
		return []ocispecs.Platform{platforms.Normalize(ocispecs.Platform{OS: "linux", Architecture: "amd64"})}, nil
	}
	var out []ocispecs.Platform
	for _, item := range strings.Split(raw, ",") {
		item = strings.TrimSpace(item)
		if item == "" {
			continue
		}
		p, err := platforms.Parse(item)
		if err != nil {
			return nil, errors.Wrapf(err, "invalid platform %q", item)
		}
		out = append(out, platforms.Normalize(p))
	}
	return out, nil
}

type tool struct {
	name    string
	version string
}

func (t tool) spec() string {
	if t.version == "" {
		return t.name
	}
	return t.name + "@" + t.version
}

type miseConfig struct {
	// Tools is the [tools] table. Each value may be a bare version string,
	// a list of versions, or an inline table with a `version` key — matching
	// mise's own config schema.
	Tools map[string]toml.Primitive `toml:"tools"`

	md toml.MetaData
}

func parseConfig(data []byte) (*miseConfig, error) {
	var cfg miseConfig
	md, err := toml.Decode(string(data), &cfg)
	if err != nil {
		return nil, errors.Wrap(err, "invalid mise config")
	}
	cfg.md = md
	return &cfg, nil
}

// tools normalizes the [tools] table into a sorted, deterministic list so the
// produced layers are stable across builds.
func (c *miseConfig) tools() []tool {
	names := make([]string, 0, len(c.Tools))
	for name := range c.Tools {
		names = append(names, name)
	}
	sort.Strings(names)

	var out []tool
	for _, name := range names {
		for _, v := range decodeVersions(c.md, c.Tools[name]) {
			out = append(out, tool{name: name, version: v})
		}
	}
	return out
}

// decodeVersions handles the three value shapes mise allows for a tool.
func decodeVersions(md toml.MetaData, prim toml.Primitive) []string {
	var s string
	if err := md.PrimitiveDecode(prim, &s); err == nil {
		return []string{strings.TrimSpace(s)}
	}

	var list []string
	if err := md.PrimitiveDecode(prim, &list); err == nil {
		return list
	}

	var table struct {
		Version string `toml:"version"`
	}
	if err := md.PrimitiveDecode(prim, &table); err == nil && table.Version != "" {
		return []string{table.Version}
	}

	// Unknown shape: install whatever "latest" resolves to.
	return []string{""}
}

// imageConfig builds the OCI image config JSON BuildKit attaches to the export.
// envData is the JSON map captured from `mise env --json`; its PATH and [env]
// vars are baked into the image so tools work without re-activating mise.
func imageConfig(p ocispecs.Platform, tools []tool, envData []byte) ([]byte, error) {
	now := time.Now().UTC()

	summary := make([]string, 0, len(tools))
	for _, t := range tools {
		summary = append(summary, t.spec())
	}

	img := ocispecs.Image{
		Created:  &now,
		Platform: p,
		Config: ocispecs.ImageConfig{
			Env:        bakedEnv(envData),
			Cmd:        []string{"bash"},
			WorkingDir: "/",
			Labels: map[string]string{
				"dev.mise.tools":                       strings.Join(summary, ","),
				"org.opencontainers.image.description": fmt.Sprintf("mise toolbox: %s", strings.Join(summary, ", ")),
			},
		},
	}

	return json.Marshal(img)
}

// bakedEnv merges the environment captured from `mise env --json` with the
// locations mise needs at runtime, returning a sorted KEY=VALUE list.
func bakedEnv(envData []byte) []string {
	env := map[string]string{
		"MISE_DATA_DIR":    miseDataDir,
		"MISE_CONFIG_FILE": miseConfigPath,
	}

	// `mise env --json` emits a flat {"VAR":"value"} object. If the format is
	// unexpected we fall back to a sane default PATH below.
	var fromMise map[string]string
	if len(envData) > 0 {
		_ = json.Unmarshal(envData, &fromMise)
	}
	for k, v := range fromMise {
		env[k] = v
	}
	if _, ok := env["PATH"]; !ok {
		env["PATH"] = imagePath
	}

	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	out := make([]string, 0, len(keys))
	for _, k := range keys {
		out = append(out, k+"="+env[k])
	}
	return out
}
