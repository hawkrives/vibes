package main

import (
	"encoding/json"
	"reflect"
	"testing"

	ocispecs "github.com/opencontainers/image-spec/specs-go/v1"
)

func TestParseConfigTools(t *testing.T) {
	src := []byte(`
#syntax=ghcr.io/hawkrives/mise-oci-frontend:latest

[tools]
node = "20"
ripgrep = "latest"
python = ["3.11", "3.12"]
go = { version = "1.22" }

[env]
FOO = "bar"
`)

	cfg, err := parseConfig(src)
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}

	got := cfg.tools()
	want := []tool{
		{name: "go", version: "1.22"},
		{name: "node", version: "20"},
		{name: "python", version: "3.11"},
		{name: "python", version: "3.12"},
		{name: "ripgrep", version: "latest"},
	}

	if !reflect.DeepEqual(got, want) {
		t.Fatalf("tools mismatch:\n got: %#v\nwant: %#v", got, want)
	}
}

func TestToolSpec(t *testing.T) {
	if got := (tool{name: "node", version: "20"}).spec(); got != "node@20" {
		t.Errorf("spec() = %q, want node@20", got)
	}
	if got := (tool{name: "ripgrep"}).spec(); got != "ripgrep" {
		t.Errorf("spec() = %q, want ripgrep", got)
	}
}

func TestParseConfigEmpty(t *testing.T) {
	cfg, err := parseConfig([]byte("[env]\nFOO = \"bar\"\n"))
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if tools := cfg.tools(); len(tools) != 0 {
		t.Fatalf("expected no tools, got %#v", tools)
	}
}

func TestTargetPlatformsDefault(t *testing.T) {
	got, err := targetPlatforms(map[string]string{})
	if err != nil {
		t.Fatalf("targetPlatforms: %v", err)
	}
	if len(got) != 1 || got[0].OS != "linux" || got[0].Architecture != "amd64" {
		t.Fatalf("unexpected default platforms: %#v", got)
	}
}

func TestTargetPlatformsMulti(t *testing.T) {
	got, err := targetPlatforms(map[string]string{"platform": "linux/amd64, linux/arm64"})
	if err != nil {
		t.Fatalf("targetPlatforms: %v", err)
	}
	if len(got) != 2 {
		t.Fatalf("expected 2 platforms, got %#v", got)
	}
	if got[1].Architecture != "arm64" {
		t.Errorf("second platform arch = %q, want arm64", got[1].Architecture)
	}
}

func TestBakedEnvMergesMiseOutput(t *testing.T) {
	env := bakedEnv([]byte(`{"PATH":"/opt/tools/bin:/usr/bin","NODE_ENV":"production"}`))

	want := map[string]string{
		"PATH":             "/opt/tools/bin:/usr/bin",
		"NODE_ENV":         "production",
		"MISE_DATA_DIR":    miseDataDir,
		"MISE_CONFIG_FILE": miseConfigPath,
	}
	got := splitEnv(env)
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("bakedEnv mismatch:\n got: %#v\nwant: %#v", got, want)
	}
	if !sortedAscending(env) {
		t.Errorf("env not sorted: %#v", env)
	}
}

func TestBakedEnvFallsBackToDefaultPath(t *testing.T) {
	env := splitEnv(bakedEnv(nil))
	if env["PATH"] != imagePath {
		t.Errorf("PATH = %q, want default %q", env["PATH"], imagePath)
	}
}

func TestImageConfigIsValidJSON(t *testing.T) {
	p := ocispecs.Platform{OS: "linux", Architecture: "arm64"}
	data, err := imageConfig(p, []tool{{name: "node", version: "20"}}, []byte(`{"PATH":"/x"}`))
	if err != nil {
		t.Fatalf("imageConfig: %v", err)
	}
	var img ocispecs.Image
	if err := json.Unmarshal(data, &img); err != nil {
		t.Fatalf("image config is not valid JSON: %v", err)
	}
	if img.Architecture != "arm64" {
		t.Errorf("architecture = %q, want arm64", img.Architecture)
	}
	if img.Config.Labels["dev.mise.tools"] != "node@20" {
		t.Errorf("missing tool label: %#v", img.Config.Labels)
	}
}

func splitEnv(env []string) map[string]string {
	m := map[string]string{}
	for _, e := range env {
		for i := 0; i < len(e); i++ {
			if e[i] == '=' {
				m[e[:i]] = e[i+1:]
				break
			}
		}
	}
	return m
}

func sortedAscending(env []string) bool {
	for i := 1; i < len(env); i++ {
		if env[i-1] > env[i] {
			return false
		}
	}
	return true
}
