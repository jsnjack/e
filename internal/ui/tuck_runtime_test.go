package ui

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	coreglib "github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/jsnjack/e/internal/ai"
	"github.com/jsnjack/e/internal/config"
)

// Made-up values: the test fails if one reaches a session file or an AI
// request, and never prints them.
const (
	tuckTestValue   = "made-up-Qp81vW3z"
	tuckEditedValue = "changed-Lm42zR8t"
)

// recordingProvider records every AI request e sends.
type recordingProvider struct {
	mu       sync.Mutex
	requests []ai.Request
}

func (p *recordingProvider) Complete(_ context.Context, request ai.Request) (string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests = append(p.requests, request)
	return "", nil
}
func (*recordingProvider) Healthy(context.Context) error { return nil }
func (*recordingProvider) Label() string                 { return "recording" }

func (p *recordingProvider) sent(text string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, request := range p.requests {
		if strings.Contains(request.Prefix+request.Suffix+request.Instruction, text) {
			return true
		}
	}
	return false
}

// TestTuckRuntime runs e against a real tuck lsp in a throwaway tuck
// repository and identity, as tuck's own editor tests do. tuck's container
// test names its build in E_TEST_TUCK; otherwise tuck on PATH is used.
func TestTuckRuntime(t *testing.T) {
	if os.Getenv("E_UI_RUNTIME_TEST") != "1" {
		t.Skip("set E_UI_RUNTIME_TEST=1 on a graphical test display")
	}
	binary := os.Getenv("E_TEST_TUCK")
	if binary == "" {
		found, err := exec.LookPath(tuckCommand)
		if err != nil {
			t.Skip("tuck is not installed; set E_TEST_TUCK to a tuck binary")
		}
		binary = found
	}
	binary, err := filepath.Abs(binary)
	if err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(binary); err != nil || info.IsDir() {
		t.Fatalf("no tuck binary at %s: %v", binary, err)
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	gtk.Init()
	app := adw.NewApplication("com.jsnjack.e.TuckRuntimeTest", gio.ApplicationNonUnique)
	if err := app.Register(context.Background()); err != nil {
		t.Fatalf("register test application: %v", err)
	}

	base := t.TempDir()
	home, run, repo, wrappers := filepath.Join(base, "home"), filepath.Join(base, "run"), filepath.Join(base, "app"), filepath.Join(base, "bin")
	for _, dir := range []string{home, run, repo, wrappers} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	// tuck gets its own home, so it never sees the person's identity, agent
	// or keys. e and tuck share the runtime folder, where tuck writes private
	// copies; GTK and D-Bus are already connected.
	t.Setenv("XDG_RUNTIME_DIR", run)
	tuckEnv := []string{
		"HOME=" + home, "XDG_DATA_HOME=" + filepath.Join(home, "data"), "XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
		"XDG_CACHE_HOME=" + filepath.Join(home, "cache"), "GIT_CONFIG_GLOBAL=/dev/null", "TUCK_IDENTITY=",
	}
	script := "#!/bin/sh\nexec env"
	for _, variable := range tuckEnv {
		script += " " + shellQuote(variable)
	}
	script += " " + shellQuote(binary) + " \"$@\"\n"
	if err := os.WriteFile(filepath.Join(wrappers, tuckCommand), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", wrappers+string(os.PathListSeparator)+os.Getenv("PATH"))
	command := func(name string, args ...string) {
		t.Helper()
		cmd := exec.Command(name, args...)
		cmd.Dir = repo
		cmd.Env = append(os.Environ(), tuckEnv...)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("%s %s: %v\n%s", name, strings.Join(args, " "), err, out)
		}
	}
	command("git", "init", "-q", "-b", "main")
	command(tuckCommand, "identity", "new", "--protect", "none")
	recovery := filepath.Join(home, "recovery.txt")
	command(tuckCommand, "identity", "recovery", "--out", recovery)
	command(tuckCommand, "init", "--name", "alice", "--recovery-file", recovery)
	file := filepath.Join(repo, "config.yml")
	if err := os.WriteFile(file, []byte("url: https://app.example\npassword: tuck!"+tuckTestValue+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	provider := &recordingProvider{}
	cfg := config.Default()
	cfg.AI.Enabled, cfg.AI.Consented, cfg.AI.DebounceMS = true, true, 10
	cfg.Editor.SpellCheck = false
	state := filepath.Join(base, "state")
	w := newWindow(app, Options{
		Config: cfg, ConfigPath: filepath.Join(base, "config", "config.toml"),
		Paths:     config.Paths{StateDir: state, CacheDir: filepath.Join(base, "cache")},
		Completer: ai.NewCompleter([]ai.Provider{provider}),
	})
	stopped := false
	defer func() {
		if !stopped {
			w.stop()
		}
		w.win.Destroy()
	}()
	w.present()
	waitForUI(t, func() bool { return w.win.Width() > 0 && w.win.Height() > 0 })

	// Steps run inline: GTK must stay on this locked thread, and t.Run would
	// move each one to a goroutine of its own.
	step := func(name string, run func()) {
		t.Logf("step: %s", name)
		run()
	}

	w.openPath(file)
	var doc *editorDocument
	waitWithin(t, 5*time.Second, "the file to load", func() bool {
		doc, _ = w.documentForPath(file)
		return doc != nil && !doc.loading
	})
	var link *lspLink
	waitWithin(t, 30*time.Second, "tuck's diagnostics", func() bool {
		for _, candidate := range doc.lsp {
			if candidate.session.tuck && candidate.ready && len(candidate.diagnostics) > 0 {
				link = candidate
			}
		}
		return link != nil
	})

	step("plaintext is underlined", func() {
		line, _ := doc.buffer.IterAtLine(1)
		if !doc.buffer.IterAtOffset(line.Offset() + 3).HasTag(doc.diagnosticTags[diagnosticWarningTag]) {
			t.Fatal("the marked value has no warning underline")
		}
		if !strings.Contains(w.title.Subtitle(), "1 diagnostics") {
			t.Fatalf("subtitle = %q", w.title.Subtitle())
		}
	})

	step("hover lists the warning", func() {
		placeCaret(doc, 1, 0)
		doc.showHover()
		text := waitForPopover(t, doc)
		if !strings.Contains(text, "(tuck)") || !strings.Contains(text, "not sealed") {
			t.Fatalf("hover = %q", text)
		}
		doc.closeCaretPopover()
	})

	step("seal value", func() {
		placeCaret(doc, 1, 0)
		runMenuAction(t, doc, "Seal value", "Not a secret")
		waitWithin(t, 15*time.Second, "the sealed value", func() bool {
			text := bufferText(doc.buffer)
			return strings.Contains(text, "password: tuck1.") && !strings.Contains(text, tuckTestValue)
		})
	})

	step("hover shows the key version", func() {
		start := strings.Index(bufferText(doc.buffer), "tuck1.")
		doc.buffer.PlaceCursor(doc.buffer.IterAtOffset(start + 3))
		doc.showHover()
		if text := waitForPopover(t, doc); !strings.Contains(text, "key version 1") {
			t.Fatalf("hover = %q", text)
		}
		// e asks tuck for links in the hover; the label's markup holds them.
		markup := doc.caretLabel.Label()
		if !strings.Contains(markup, `<a href="e-link:0">Reveal value</a>`) || !strings.Contains(markup, ">Edit secrets in this file</a>") {
			t.Fatalf("hover markup = %q; tuck 0.45.1 or later puts links in it", markup)
		}
	})

	step("the hover's Reveal value link shows the value", func() {
		// The hover from the last step is still open at the token.
		coreglib.BaseObject(doc.caretLabel).Emit("activate-link", "e-link:0")
		waitWithin(t, 15*time.Second, "the revealed value at the caret", func() bool {
			return doc.caretPopover.IsVisible() && strings.Contains(doc.caretLabel.Text(), tuckTestValue)
		})
		if strings.Contains(doc.caretLabel.Label(), "<a ") || doc.caretLinks != nil {
			t.Fatal("the revealed value still carries the hover's links")
		}
		doc.closeCaretPopover()
	})

	step("reveal value", func() {
		placeCaret(doc, 1, 0)
		runMenuAction(t, doc, "Reveal value", "")
		waitWithin(t, 15*time.Second, "the revealed value at the caret", func() bool {
			return doc.caretPopover != nil && doc.caretPopover.IsVisible() && strings.Contains(doc.caretLabel.Text(), tuckTestValue)
		})
		doc.closeCaretPopover()
		waitWithin(t, 2*time.Second, "the popover to forget the value", func() bool { return doc.caretLabel.Text() == "" })
	})

	saveDocument(t, doc)
	sealed := readFile(t, file)
	if strings.Contains(sealed, tuckTestValue) || !strings.Contains(sealed, "tuck1.") {
		t.Fatal("the saved file does not hold the sealed value")
	}

	var copyDoc *editorDocument
	step("edit opens a private copy", func() {
		placeCaret(doc, 1, 0)
		runMenuAction(t, doc, "Edit secrets in this file", "")
		waitWithin(t, 15*time.Second, "the private copy", func() bool {
			for _, candidate := range w.documents {
				if candidate.privateCopy && !candidate.loading && candidate.lspReady() {
					copyDoc = candidate
				}
			}
			return copyDoc != nil
		})
		if !strings.HasPrefix(copyDoc.path, filepath.Join(run, "tuck")+string(filepath.Separator)) {
			t.Fatalf("private copy at %s, outside tuck's runtime folder", copyDoc.path)
		}
		if len(copyDoc.lsp) != 1 || copyDoc.lsp[0].session != link.session {
			t.Fatal("the private copy is not open in exactly the tuck lsp that opened it")
		}
		if !strings.Contains(bufferText(copyDoc.buffer), tuckTestValue) {
			t.Fatal("the private copy does not hold the opened value")
		}
		for _, snapshot := range w.sessionSnapshots() {
			if snapshot.Path == copyDoc.path {
				t.Fatal("the private copy is in the session")
			}
		}
	})
	if copyDoc == nil {
		t.FailNow()
	}

	step("saving the copy seals it into the file", func() {
		text := bufferText(copyDoc.buffer)
		start := strings.Index(text, tuckTestValue)
		copyDoc.buffer.Delete(copyDoc.buffer.IterAtOffset(start), copyDoc.buffer.IterAtOffset(start+len(tuckTestValue)))
		copyDoc.buffer.Insert(copyDoc.buffer.IterAtOffset(start), tuckEditedValue)
		if err := w.persistSession(true); err != nil {
			t.Fatal(err)
		}
		saveDocument(t, copyDoc)
		waitWithin(t, 15*time.Second, "the edited value sealed into the file", func() bool {
			disk := readFile(t, file)
			return disk != sealed && strings.Contains(disk, "tuck1.") && !strings.Contains(disk, tuckEditedValue)
		})
		if provider.sent(tuckEditedValue) {
			t.Fatal("the private copy's text reached the AI model")
		}
		assertNoValueUnder(t, state)
	})

	step("closing the copy removes it", func() {
		path := copyDoc.path
		w.tabs.ClosePage(copyDoc.page)
		waitWithin(t, 15*time.Second, "tuck to remove the private copy", func() bool {
			_, err := os.Stat(path)
			return os.IsNotExist(err)
		})
	})

	w.stop()
	stopped = true
	assertNoValueUnder(t, state)
}

func shellQuote(value string) string {
	return "'" + strings.ReplaceAll(value, "'", `'\''`) + "'"
}

func placeCaret(doc *editorDocument, line, column int) {
	iter, _ := doc.buffer.IterAtLineOffset(line, column)
	doc.buffer.PlaceCursor(iter)
}

func waitWithin(t *testing.T, within time.Duration, what string, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	context := glib.MainContextDefault()
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		for context.Pending() {
			context.Iteration(false)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// waitForPopover returns the caret popover's text once it shows.
func waitForPopover(t *testing.T, doc *editorDocument) string {
	t.Helper()
	waitWithin(t, 10*time.Second, "the popover at the caret", func() bool {
		return doc.caretPopover != nil && doc.caretPopover.IsVisible() && doc.caretLabel.Text() != ""
	})
	return doc.caretLabel.Text()
}

// runMenuAction opens the code-action menu and activates title; absent must
// not be listed.
func runMenuAction(t *testing.T, doc *editorDocument, title, absent string) {
	t.Helper()
	doc.showCodeActions()
	waitWithin(t, 10*time.Second, "the code-action menu", func() bool { return doc.actionMenu != nil })
	list, ok := doc.actionMenu.Child().(*gtk.ListBox)
	if !ok {
		t.Fatal("the code-action menu holds no list")
	}
	var titles []string
	var chosen *gtk.ListBoxRow
	for i := 0; ; i++ {
		row := list.RowAtIndex(i)
		if row == nil {
			break
		}
		label, ok := row.Child().(*gtk.Label)
		if !ok {
			t.Fatal("a menu row holds no label")
		}
		titles = append(titles, label.Text())
		if label.Text() == title {
			chosen = row
		}
	}
	if chosen == nil || (absent != "" && strings.Contains(strings.Join(titles, "\n"), absent)) {
		t.Fatalf("menu = %q, want %q without %q", titles, title, absent)
	}
	chosen.Activate()
	waitWithin(t, 2*time.Second, "the menu to close", func() bool { return doc.actionMenu == nil })
}

func saveDocument(t *testing.T, doc *editorDocument) {
	t.Helper()
	saved, done := false, false
	doc.saveThen(doc.path, func(ok bool) { saved, done = ok, true })
	waitWithin(t, 10*time.Second, "the save", func() bool { return done })
	if !saved {
		t.Fatalf("saving %s failed", filepath.Base(doc.path))
	}
}

func readFile(t *testing.T, path string) string {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// assertNoValueUnder fails when a file under dir holds a test value.
func assertNoValueUnder(t *testing.T, dir string) {
	t.Helper()
	err := filepath.WalkDir(dir, func(path string, entry os.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if bytes.Contains(data, []byte(tuckTestValue)) || bytes.Contains(data, []byte(tuckEditedValue)) {
			t.Errorf("%s holds a secret value", path)
		}
		return nil
	})
	if err != nil && !os.IsNotExist(err) {
		t.Fatal(err)
	}
}
