// Command mise-oci-frontend is a custom BuildKit (Docker buildx) frontend.
//
// It implements the BuildKit gateway protocol so that it can be used as a
// "#syntax" frontend. Instead of a Dockerfile, the build input is a mise
// config file (https://mise.jdx.dev). The frontend reads the [tools] table
// and produces a layered OCI image — one layer per tool — by installing each
// tool with `mise use --global`, much like `mise oci build`
// (https://mise.jdx.dev/cli/oci.html).
//
// Usage (see ./examples):
//
//	# mise.toml
//	#syntax=ghcr.io/hawkrives/mise-oci-frontend:latest
//	[tools]
//	node = "20"
//	python = "3.12"
//
//	docker buildx build -f mise.toml -t my-toolbox .
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/BurntSushi/toml"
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
	keyBaseImage        = "build-arg:BASE_IMAGE"
)

// defaultBaseImage already ships the `mise` binary, so we only need to run
// `mise use` on top of it. Override per-build with --build-arg BASE_IMAGE=...
const defaultBaseImage = "docker.io/jdxcode/mise:latest"

// mise's default install/data locations when running as root. Shims placed
// here expose every installed tool on PATH.
const (
	miseDataDir = "/root/.local/share/mise"
	miseShims   = miseDataDir + "/shims"
	imagePath   = miseShims + ":/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"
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

	cfg, err := readConfig(ctx, c, filename)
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

	// Build the layered state: start from the base mise image, then add one
	// exec layer per tool so the resulting OCI image is cleanly layered and
	// cacheable tool-by-tool.
	state := llb.Image(baseImage, llb.WithCustomNamef("FROM %s", baseImage)).
		AddEnv("PATH", imagePath).
		AddEnv("MISE_DATA_DIR", miseDataDir).
		AddEnv("MISE_YES", "1")

	for _, t := range tools {
		spec := t.name
		if t.version != "" {
			spec = t.name + "@" + t.version
		}
		state = state.Run(
			llb.Shlexf("mise use --global %s", spec),
			llb.WithCustomNamef("mise use %s", spec),
		).Root()
	}

	platform := ociPlatform()
	def, err := state.Marshal(ctx, llb.Platform(platform))
	if err != nil {
		return nil, errors.Wrap(err, "failed to marshal build definition")
	}

	res, err := c.Solve(ctx, client.SolveRequest{Definition: def.ToPB()})
	if err != nil {
		return nil, errors.Wrap(err, "failed to solve build")
	}
	ref, err := res.SingleRef()
	if err != nil {
		return nil, err
	}

	imgConfig, err := imageConfig(platform, tools)
	if err != nil {
		return nil, err
	}

	out := client.NewResult()
	out.AddMeta(exptypes.ExporterImageConfigKey, imgConfig)
	out.SetRef(ref)
	return out, nil
}

// readConfig loads the mise config file out of the build context and parses
// it. The file is fetched as its own tiny LLB op so we never need the full
// build context for the metadata pass.
func readConfig(ctx context.Context, c client.Client, filename string) (*miseConfig, error) {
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
	return parseConfig(data)
}

type tool struct {
	name    string
	version string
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

// ociPlatform is the platform the produced image targets. This example keeps
// it simple with a single platform; a production frontend would read the
// requested platforms from c.BuildOpts() and build a manifest list.
func ociPlatform() ocispecs.Platform {
	return ocispecs.Platform{OS: "linux", Architecture: "amd64"}
}

// imageConfig produces the OCI image config JSON that BuildKit attaches to the
// exported image. The diff IDs / rootfs are filled in by the exporter.
func imageConfig(platform ocispecs.Platform, tools []tool) ([]byte, error) {
	now := time.Now().UTC()

	summary := make([]string, 0, len(tools))
	for _, t := range tools {
		if t.version == "" {
			summary = append(summary, t.name)
		} else {
			summary = append(summary, t.name+"@"+t.version)
		}
	}

	img := ocispecs.Image{
		Created:  &now,
		Platform: platform,
		Config: ocispecs.ImageConfig{
			Env: []string{
				"PATH=" + imagePath,
				"MISE_DATA_DIR=" + miseDataDir,
			},
			Entrypoint: []string{"mise", "exec", "--"},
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
