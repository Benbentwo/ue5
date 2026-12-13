package pkg

import (
	"os"
	"path/filepath"
	"testing"
)

func TestFindEngineInRoots(t *testing.T) {
	root := t.TempDir()
	if got := findEngineInRoots("5.9", []string{root}); got != "" {
		t.Fatalf("expected no engine, got %q", got)
	}
	dir := filepath.Join(root, "UE_5.9", "Engine", "Build")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "Build.version"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(root, "UE_5.9")
	if got := findEngineInRoots("5.9", []string{filepath.Join(root, "missing"), root}); got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := findEngineInRoots("", []string{root}); got != "" {
		t.Fatalf("empty version should not match, got %q", got)
	}
}

func TestIsEngineManifest(t *testing.T) {
	cases := []struct {
		m    Manifest
		want bool
	}{
		{Manifest{DisplayName: "Unreal Engine", AppName: "UE_5.8"}, true},
		{Manifest{DisplayName: "Unreal Engine 5.9", AppName: "UE_5.9"}, true},
		{Manifest{DisplayName: "Something", AppName: "UE_5.9"}, true},
		{Manifest{DisplayName: "Fab Plugin", AppName: "abc123"}, false},
	}
	for _, c := range cases {
		if got := isEngineManifest(&c.m); got != c.want {
			t.Errorf("isEngineManifest(%+v) = %v, want %v", c.m, got, c.want)
		}
	}
}
