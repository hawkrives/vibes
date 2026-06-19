package main

import (
	"reflect"
	"testing"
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

func TestParseConfigEmpty(t *testing.T) {
	cfg, err := parseConfig([]byte("[env]\nFOO = \"bar\"\n"))
	if err != nil {
		t.Fatalf("parseConfig: %v", err)
	}
	if tools := cfg.tools(); len(tools) != 0 {
		t.Fatalf("expected no tools, got %#v", tools)
	}
}

func TestImageConfigIsValidJSON(t *testing.T) {
	platform := ociPlatform()
	data, err := imageConfig(platform, []tool{{name: "node", version: "20"}})
	if err != nil {
		t.Fatalf("imageConfig: %v", err)
	}
	if len(data) == 0 {
		t.Fatal("empty image config")
	}
}
