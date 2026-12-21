package ui

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTuckLanguage(t *testing.T) {
	tests := []struct {
		path, want string
	}{
		{"/r/config.yml", "yaml"},
		{"/r/config.yaml", "yaml"},
		{"/r/app.json", "json"},
		{"/r/Cargo.toml", "toml"},
		{"/r/.env", "dotenv"},
		{"/r/prod.env", "dotenv"},
		{"/r/.env.local", "dotenv"},
		{"/r/main.go", ""},
		{"/r/settings.jsonc", ""},
		{"/r/environment", ""},
	}
	for _, test := range tests {
		t.Run(filepath.Base(test.path), func(t *testing.T) {
			if got := tuckLanguage(test.path); got != test.want {
				t.Fatalf("tuckLanguage(%q) = %q, want %q", test.path, got, test.want)
			}
		})
	}
}

func TestTuckRoot(t *testing.T) {
	repo := t.TempDir()
	if err := os.MkdirAll(filepath.Join(repo, ".tuck"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(repo, tuckKeyring), []byte("tuck: 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	other := t.TempDir()
	tests := []struct {
		name, path, want string
	}{
		{"file at the root", filepath.Join(repo, "config.yml"), repo},
		{"nested file", filepath.Join(repo, "deploy", "prod", "values.yaml"), repo},
		{"outside a tuck repository", filepath.Join(other, "config.yml"), ""},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := tuckRoot(test.path); got != test.want {
				t.Fatalf("tuckRoot(%q) = %q, want %q", test.path, got, test.want)
			}
		})
	}
}

func TestIsPrivateCopy(t *testing.T) {
	runtime := t.TempDir()
	t.Setenv("XDG_RUNTIME_DIR", runtime)
	tests := []struct {
		name string
		path string
		want bool
	}{
		{"copy", filepath.Join(runtime, "tuck", "edit-1", "config.yml"), true},
		{"tuck folder itself", filepath.Join(runtime, "tuck"), false},
		{"neighbour with the same prefix", filepath.Join(runtime, "tuckish", "config.yml"), false},
		{"elsewhere", "/home/someone/app/config.yml", false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if got := isPrivateCopy(test.path); got != test.want {
				t.Fatalf("isPrivateCopy(%q) = %v, want %v", test.path, got, test.want)
			}
		})
	}
	t.Run("no runtime folder", func(t *testing.T) {
		t.Setenv("XDG_RUNTIME_DIR", "")
		if isPrivateCopy("/tuck/edit-1/config.yml") {
			t.Fatal("a path counted as a private copy without XDG_RUNTIME_DIR")
		}
	})
}
