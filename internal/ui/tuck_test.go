package ui

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/jsnjack/e/internal/lsp"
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

func TestHoverMarkup(t *testing.T) {
	const uri = "file:///home/alice/shop/config.yml"
	runs := func(name string) bool { return name == "tuck.reveal" || name == "tuck.edit" }
	tests := []struct {
		name     string
		hover    lsp.HoverText
		want     string
		commands []string
	}{
		{
			name:  "plain text is escaped",
			hover: lsp.HoverText{Text: "a <b> & [c](command:tuck.edit)"},
			want:  "a &lt;b&gt; &amp; [c](command:tuck.edit)",
		},
		{
			name: "tuck's links",
			hover: lsp.HoverText{Markdown: true, Text: "key version 1\n\n" +
				"[Reveal value](command:tuck.reveal?%5B%22file%3A%2F%2F%2Fhome%2Falice%2Fshop%2Fconfig.yml%22%2C2%5D) · " +
				"[Edit secrets in this file](command:tuck.edit?%5B%22file%3A%2F%2F%2Fhome%2Falice%2Fshop%2Fconfig.yml%22%5D)"},
			want: "key version 1\n\n" + `<a href="e-link:0">Reveal value</a> · <a href="e-link:1">Edit secrets in this file</a>`,
			commands: []string{
				`Reveal value tuck.reveal ["` + uri + `",2]`,
				`Edit secrets in this file tuck.edit ["` + uri + `"]`,
			},
		},
		{
			name:  "inline code",
			hover: lsp.HoverText{Markdown: true, Text: "rotate it with `tuck rotate --exposed` & <go>"},
			want:  "rotate it with <tt>tuck rotate --exposed</tt> &amp; &lt;go&gt;",
		},
		{
			name: "links the server does not run show their titles",
			hover: lsp.HoverText{Markdown: true, Text: "[Seal](command:tuck.seal?%5B%5D) [Site](https://example.test) " +
				"[Bad](command:tuck.edit?%5Bnot-json) [<x>](command:tuck.edit)"},
			want:     `Seal Site Bad <a href="e-link:0">&lt;x&gt;</a>`,
			commands: []string{"<x> tuck.edit []"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			markup, commands := hoverMarkup(test.hover, runs, nil)
			if markup != test.want {
				t.Errorf("markup = %q, want %q", markup, test.want)
			}
			var got []string
			for _, command := range commands {
				args := make([]string, len(command.Arguments))
				for i, arg := range command.Arguments {
					args[i] = string(arg)
				}
				got = append(got, command.Title+" "+command.Command+" ["+strings.Join(args, ",")+"]")
			}
			if !reflect.DeepEqual(got, test.commands) {
				t.Errorf("commands = %q, want %q", got, test.commands)
			}
		})
	}
}
