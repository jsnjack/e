package ui

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
)

// tuck (github.com/jsnjack/tuck) keeps secrets sealed in repository files.
// In a repository with a tuck keyring, e runs `tuck lsp` beside a file's own
// language server: it warns about plaintext secrets, shows a token's key
// version on hover, and offers code actions to seal, allow, reveal or edit
// values. Edit opens a private copy of the file's plaintext values, which
// e keeps out of the session, recent files and AI suggestions.

const (
	// tuckCommand runs tuck's language server when it is on PATH.
	tuckCommand = "tuck"
	// tuckSessionLanguage names the one tuck session per repository, which
	// serves every file type tuck checks.
	tuckSessionLanguage = "tuck"
	// tuckKeyring marks a repository that uses tuck.
	tuckKeyring = ".tuck/keyring.yaml"
)

var tuckArgs = []string{"lsp"}

// tuckInitializationOptions ask tuck for a Markdown hover whose Reveal value
// and Edit secrets in this file are links, which the caret popover runs.
var tuckInitializationOptions = map[string]bool{"commandLinks": true}

// tuckLanguage returns the LSP language id of a file that tuck checks, or ""
// for other files. It follows tuck's own rule for file names.
func tuckLanguage(path string) string {
	base := filepath.Base(path)
	switch {
	case strings.HasSuffix(base, ".yml") || strings.HasSuffix(base, ".yaml"):
		return "yaml"
	case strings.HasSuffix(base, ".json"):
		return "json"
	case strings.HasSuffix(base, ".toml"):
		return "toml"
	case base == ".env" || strings.HasSuffix(base, ".env") || strings.HasPrefix(base, ".env."):
		return "dotenv"
	}
	return ""
}

// tuckRoot returns the repository folder above path that holds a tuck
// keyring, or "".
func tuckRoot(path string) string {
	for dir := filepath.Dir(path); ; {
		if info, err := os.Stat(filepath.Join(dir, tuckKeyring)); err == nil && info.Mode().IsRegular() {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return ""
		}
		dir = parent
	}
}

type tuckServer struct {
	language, root, command string
}

// tuckServerFor says how to run tuck for path: only for the file types tuck
// checks, in a tuck repository, and when tuck is installed.
func tuckServerFor(path string) (tuckServer, bool) {
	language := tuckLanguage(path)
	if language == "" || isPrivateCopy(path) {
		return tuckServer{}, false
	}
	root := tuckRoot(path)
	if root == "" {
		return tuckServer{}, false
	}
	command, err := exec.LookPath(tuckCommand)
	if err != nil {
		return tuckServer{}, false
	}
	return tuckServer{language: language, root: root, command: command}, true
}

// privateCopyDir is where tuck writes the private copies that Edit opens:
// $XDG_RUNTIME_DIR/tuck, in memory and readable only by the user.
func privateCopyDir() string {
	base := os.Getenv("XDG_RUNTIME_DIR")
	if base == "" {
		return ""
	}
	return filepath.Join(base, "tuck")
}

// isPrivateCopy reports whether path is one of tuck's private copies, which
// hold plaintext secrets.
func isPrivateCopy(path string) bool {
	dir := privateCopyDir()
	return dir != "" && strings.HasPrefix(filepath.Clean(path), dir+string(filepath.Separator))
}

const (
	// privateCopyIcon marks the tab of a private copy.
	privateCopyIcon    = "dialog-password-symbolic"
	privateCopyTooltip = "Secrets that tuck opened. Saving seals your changes into the file; closing removes this copy."
)

// markPrivateCopy makes the document a tuck private copy that only session,
// the tuck process that opened it, receives.
func (d *editorDocument) markPrivateCopy(session *lspSession) {
	if d.privateCopy && d.lspOwner == session {
		return
	}
	d.privateCopy = true
	d.lspOwner = session
	d.dismissCompletion()
	d.updatePresentation()
	if !d.loading && d.path != "" {
		d.stopLSP()
		d.startLSP()
	}
}

func (w *window) unsavedPrivateCopies() []*editorDocument {
	var docs []*editorDocument
	for _, doc := range w.documents {
		if doc.privateCopy && !doc.closed && doc.unsaved() {
			docs = append(docs, doc)
		}
	}
	return docs
}

// confirmUnsavedPrivateCopies asks what to do with unsaved private copies
// before the window or the project closes them, because e keeps no recovery
// copy of them. It returns false when there are none. Otherwise it asks and
// returns true; proceed runs once the copies are saved or discarded.
func (w *window) confirmUnsavedPrivateCopies(proceed func()) bool {
	docs := w.unsavedPrivateCopies()
	if len(docs) == 0 {
		return false
	}
	dialog := adw.NewAlertDialog("Save the opened secrets?",
		"Changes to secrets that tuck opened will be lost: e keeps no recovery copy of them.")
	dialog.AddResponse("cancel", "Cancel")
	dialog.AddResponse("discard", "Discard")
	dialog.AddResponse("save", "Save")
	dialog.SetCloseResponse("cancel")
	dialog.SetDefaultResponse("save")
	dialog.SetResponseAppearance("discard", adw.ResponseDestructive)
	dialog.SetResponseAppearance("save", adw.ResponseSuggested)
	dialog.ConnectResponse(func(response string) {
		switch response {
		case "discard":
			for _, doc := range docs {
				doc.buffer.SetModified(false)
				w.tabs.ClosePage(doc.page)
			}
			proceed()
		case "save":
			remaining, failed := len(docs), false
			for _, doc := range docs {
				doc.saveThen(doc.path, func(saved bool) {
					remaining--
					failed = failed || !saved
					if remaining == 0 && !failed {
						proceed()
					}
				})
			}
		}
	})
	dialog.Present(w.win)
	return true
}
