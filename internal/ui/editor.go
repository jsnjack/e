package ui

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/diamondburned/gotk4-adwaita/pkg/adw"
	"github.com/diamondburned/gotk4/pkg/core/glib"
	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/gio/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/jsnjack/e/internal/activity"
	"github.com/jsnjack/e/internal/ai"
	"github.com/jsnjack/e/internal/dispatch"
	"github.com/jsnjack/e/internal/document"
	"github.com/jsnjack/e/internal/editorconfig"
	"github.com/jsnjack/e/internal/logging"
	"github.com/jsnjack/e/internal/lsp"
	"github.com/jsnjack/e/internal/markdownpreview"
	"github.com/jsnjack/e/internal/source"
)

const (
	loadChunkSize = 64 * 1024
	largeFileSize = 2 * 1024 * 1024
)

var documentSequence atomic.Uint64

type editorDocument struct {
	window         *window
	page           *adw.TabPage
	view           *source.View
	buffer         *gtk.TextBuffer
	ghost          *inlineCompletionRenderer
	search         *searchState
	split          *gtk.Paned
	preview        *markdownpreview.View
	previewVisible bool
	previewTimer   *time.Timer
	previewGen     uint64
	previewBusy    bool
	previewPending bool

	id      string
	path    string
	newline document.Newline
	bom     bool
	mode    os.FileMode
	modTime int64
	props   editorconfig.Properties
	loading bool
	// afterLoad runs once when the text being loaded is in the buffer.
	afterLoad func()
	// pending is the session state of a document that is still loading, so
	// a session save during loading keeps its recovery copy.
	pending *document.Snapshot
	// fromSession is set while a tab restored without unsaved text loads its
	// file; if the file is gone, the tab closes instead of becoming new.
	fromSession bool
	// recovered marks unsaved text restored from an earlier session, until
	// it is saved or discarded.
	recovered bool
	closed    bool
	revision  uint64
	bulkEdit  bool

	completionTimer  *time.Timer
	completionCancel context.CancelFunc
	transformCancel  context.CancelFunc
	transformGen     uint64
	completionGen    uint64
	ghostText        string
	ghostOffset      int
	completionText   string
	// typedThrough is text being inserted that matches the start of the
	// visible suggestion; the changed handler then shows the rest.
	typedThrough string
	replaceStart int
	replaceEnd   int

	saveRunning bool
	saveQueue   []*saveRequest

	// lsp holds the document's connections to language servers: its
	// language's own server and tuck's.
	lsp []*lspLink
	// privateCopy marks a file that tuck opened with plaintext values, and
	// lspOwner is the tuck session that opened it (see tuck.go).
	privateCopy bool
	lspOwner    *lspSession
	// diagnosticTags underline errors and warnings.
	diagnosticTags [2]*gtk.TextTag
	// caretPopover shows hover text and server messages at the caret.
	caretPopover *gtk.Popover
	caretLabel   *gtk.Label
	// caretLinks runs the popover's command links, numbered below
	// caretLinkCount.
	caretLinks     func(int)
	caretLinkCount int
	actionMenu     *gtk.Popover
	// lspRequestGen discards hover and code-action answers that a newer
	// request replaced.
	lspRequestGen uint64
	watching      bool
	diskWarn      bool

	diff diffState

	multiCursors []multiCursor
	multiTag     *gtk.TextTag
	// verticalX is the column, in buffer pixels, kept while adding cursors
	// above or below; -1 when no vertical group is active.
	verticalX           int
	brandTag            *gtk.TextTag
	brandStyleSignals   []glib.SignalHandle
	brandScanGen        uint64
	brandRefreshPending bool
	brandRefreshStart   int
	brandRefreshEnd     int
}

type saveRequest struct {
	path            string
	text            []byte
	prepared        []byte
	newline         document.Newline
	bom             bool
	mode            os.FileMode
	props           editorconfig.Properties
	expectedModTime int64
	revision        uint64
	cursor          int
	force           bool
	after           func(bool)
}

type lspSession struct {
	key    string
	client *lsp.Client
	cancel context.CancelFunc
	docs   map[*editorDocument]bool
	ready  bool
	// tuck marks the session of tuck lsp, which answers no completion.
	tuck bool
}

// lspLink is a document's connection to one language server. version is
// the document version last sent to that server.
type lspLink struct {
	session     *lspSession
	uri         string
	language    string
	ready       bool
	opening     bool
	version     int
	diagnostics []lsp.Diagnostic
}

func (w *window) newDocument(snapshot *document.Snapshot) *editorDocument {
	view, err := source.New()
	if err != nil {
		slog.Error("create source editor", "err", err)
		fallback := gtk.NewTextView()
		view = &source.View{Widget: fallback, Buffer: fallback.Buffer()}
		w.toast("Syntax highlighting is unavailable")
	}
	doc := &editorDocument{
		window: w, view: view, buffer: view.Buffer,
		id:      fmt.Sprintf("%d-%d", time.Now().UnixNano(), documentSequence.Add(1)),
		newline: document.NewlineLF,
	}
	doc.configureView()
	scroll := gtk.NewScrolledWindow()
	scroll.SetChild(view.Widget)
	scroll.SetHExpand(true)
	scroll.SetVExpand(true)
	doc.split = gtk.NewPaned(gtk.OrientationHorizontal)
	doc.split.SetStartChild(scroll)
	doc.split.SetResizeStartChild(true)
	doc.split.SetResizeEndChild(true)
	doc.split.SetShrinkStartChild(false)
	doc.split.SetShrinkEndChild(false)
	doc.split.SetWideHandle(true)
	// Selecting the page refreshes its search when the search bar is open,
	// so the search state must exist first.
	doc.search = newSearchState(doc)
	doc.page = w.tabs.Append(doc.split)
	w.documents[doc.page] = doc
	w.tabs.SetSelectedPage(doc.page)
	doc.connectSignals()

	if snapshot != nil {
		doc.id = snapshot.ID
		doc.path = snapshot.Path
		doc.newline = snapshot.Newline
		pending := *snapshot
		doc.pending = &pending
		doc.recovered = snapshot.Modified
		if len(snapshot.Text) > 0 || snapshot.Modified || snapshot.Path == "" {
			savedModTime := snapshot.ModTime
			doc.insertChunks(snapshot.Text, snapshot.Modified, snapshot.Cursor, nil, func(complete bool) {
				if complete && doc.path != "" {
					doc.attachRestoredFile(savedModTime)
				}
			})
		} else {
			doc.fromSession = true
			doc.load(snapshot.Path, snapshot.Cursor)
		}
	} else {
		doc.buffer.SetModified(false)
		doc.updatePresentation()
	}
	view.Widget.GrabFocus()
	return doc
}

func (d *editorDocument) configureView() {
	cfg := d.window.options.Config.Editor
	d.view.SetOptions(cfg.LineNumbers, true, cfg.InsertSpaces, cfg.TabWidth, -1)
	d.view.Widget.SetMonospace(true)
	d.view.Widget.SetLeftMargin(12)
	d.view.Widget.SetRightMargin(12)
	d.view.Widget.SetTopMargin(12)
	d.view.Widget.SetBottomMargin(24)
	d.view.Widget.SetWrapMode(gtk.WrapWordChar)
	if !cfg.WordWrap {
		d.view.Widget.SetWrapMode(gtk.WrapNone)
	}
	d.view.Widget.AddCSSClass("editor")
	d.buffer.SetEnableUndo(true)
	d.view.EnableSpelling(cfg.SpellCheck)

	d.ghost = newInlineCompletionRenderer(d.view.Widget, d.view, d.tabWidth, d.dismissCompletion)
	d.configureBranding()

	d.multiTag = gtk.NewTextTag("e-multiple-selection")
	d.multiTag.SetObjectProperty("background", "#3584e455")
	d.buffer.TagTable().Add(d.multiTag)
	d.connectPointerSelection()
}

func (d *editorDocument) connectSignals() {
	d.buffer.ConnectModifiedChanged(d.updatePresentation)
	d.buffer.ConnectChanged(func() {
		if d.loading || d.closed {
			return
		}
		d.revision++
		d.closeCaretPopover()
		d.window.scheduleSessionSave()
		d.scheduleDiff()
		if d.transformCancel != nil {
			d.transformCancel()
			d.transformCancel = nil
		}
		if d.bulkEdit {
			return
		}
		if len(d.multiCursors) > 0 {
			d.clearMultipleSelections()
		}
		if !d.continueCompletion() {
			d.dismissCompletion()
			d.scheduleCompletion()
		}
		d.scheduleMarkdownPreview()
		if d.search != nil && d.search.query != "" && !d.search.replacing {
			d.search.scheduleRefresh()
		}
	})
	d.buffer.ConnectMarkSet(func(_ *gtk.TextIter, mark *gtk.TextMark) {
		// Signal parameters and GetInsert can be separate Go wrappers around the
		// same native GtkTextMark. The built-in insertion mark has the stable
		// GTK name "insert"; comparing wrapper pointers leaves stale overlays
		// behind after keyboard navigation.
		if mark != nil && mark.Name() == "insert" {
			d.dismissCompletion()
			d.closeCaretPopover()
		}
	})
	// Typing moves the caret by mark gravity, which emits no mark-set, so the
	// status bar position follows cursor-position instead.
	d.buffer.NotifyProperty("cursor-position", func() {
		if d.window.active() == d {
			d.window.updateTitle(d)
		}
	})
	d.buffer.ConnectInsertText(func(location *gtk.TextIter, text string, _ int) {
		d.typedThrough = ""
		if d.ghostText != "" && !d.loading && !d.bulkEdit && text != "" && location.Offset() == d.ghostOffset &&
			d.replaceStart == d.replaceEnd && strings.HasPrefix(d.completionText, text) {
			d.typedThrough = text
		}
		if !d.loading {
			d.scheduleBrandRange(location.Offset()-1, location.Offset()+utf8.RuneCountInString(text)+1)
		}
		if d.loading || !d.lspReady() {
			return
		}
		position := d.lspPosition(location)
		d.notifyLSPChange(lsp.Change{Range: &lsp.Range{Start: position, End: position}, Text: text})
	})
	d.buffer.ConnectDeleteRange(func(start, end *gtk.TextIter) {
		if !d.loading {
			d.scheduleBrandRange(start.Offset()-1, start.Offset()+2)
		}
		if d.loading || !d.lspReady() {
			return
		}
		d.notifyLSPChange(lsp.Change{Range: &lsp.Range{Start: d.lspPosition(start), End: d.lspPosition(end)}, Text: ""})
	})

	keys := gtk.NewEventControllerKey()
	keys.SetPropagationPhase(gtk.PhaseCapture)
	keys.ConnectKeyPressed(d.keyPressed)
	d.view.Widget.AddController(keys)
}

func (d *editorDocument) keyPressed(keyval, _ uint, state gdk.ModifierType) bool {
	// Ctrl+Shift+Up/Down (VS Code on Linux) and Shift+Alt+Up/Down add cursors.
	modifiers := state & (gdk.ShiftMask | gdk.AltMask | gdk.ControlMask | gdk.SuperMask)
	if modifiers == gdk.ShiftMask|gdk.AltMask || modifiers == gdk.ShiftMask|gdk.ControlMask {
		switch keyval {
		case gdk.KEY_Up:
			d.addCursorVertically(-1)
			return true
		case gdk.KEY_Down:
			d.addCursorVertically(1)
			return true
		}
	}
	if len(d.multiCursors) > 1 && d.editMultiple(keyval, state) {
		return true
	}
	// Ctrl+. is GtkTextView's emoji chooser, which Ctrl+; still opens. It
	// is handled here rather than as a window shortcut so that text entries
	// keep it.
	if modifiers == gdk.ControlMask && keyval == gdk.KEY_period {
		d.showCodeActions()
		return true
	}
	switch keyval {
	case gdk.KEY_Escape:
		if d.closeCaretPopover() {
			return true
		}
		if d.ghostText != "" {
			d.dismissCompletion()
			return true
		}
		d.clearMultipleSelections()
	case gdk.KEY_Tab:
		if d.ghostText != "" {
			d.acceptCompletion(false)
			return true
		}
	case gdk.KEY_y:
		// GtkTextView binds only Ctrl+Shift+Z for redo.
		if state&(gdk.ControlMask|gdk.ShiftMask|gdk.AltMask) == gdk.ControlMask {
			if d.buffer.CanRedo() {
				d.buffer.Redo()
			}
			return true
		}
	case gdk.KEY_Right:
		if d.ghostText != "" && state&gdk.ControlMask != 0 {
			d.acceptCompletion(true)
			return true
		}
	}
	return false
}

func (d *editorDocument) title() string {
	if d.path == "" {
		return "Untitled"
	}
	return filepath.Base(d.path)
}

// unsavedIcon marks a tab whose text differs from its file.
const unsavedIcon = "media-record-symbolic"

func (d *editorDocument) updatePresentation() {
	modified := d.buffer.Modified()
	if !modified && !d.loading {
		d.recovered = false
	}
	d.page.SetTitle(d.title())
	d.page.SetTooltip(d.path)
	if d.privateCopy {
		d.page.SetIcon(gio.NewThemedIcon(privateCopyIcon))
		d.page.SetTooltip(d.path + "\n" + privateCopyTooltip)
	}
	switch {
	case d.recovered:
		d.page.SetIndicatorIcon(gio.NewThemedIcon(unsavedIcon))
		d.page.SetIndicatorTooltip("Unsaved changes from an earlier session")
	case modified:
		d.page.SetIndicatorIcon(gio.NewThemedIcon(unsavedIcon))
		d.page.SetIndicatorTooltip("Unsaved changes")
	default:
		d.page.SetIndicatorIcon(nil)
		d.page.SetIndicatorTooltip("")
	}
	// The tab bar underlines such a tab, and lights its edge while the tab
	// is scrolled out of view.
	d.page.SetNeedsAttention(d.recovered)
	if d.window.active() == d {
		d.window.updateTitle(d)
	}
}

// unsaved reports whether closing the tab would lose text.
func (d *editorDocument) unsaved() bool {
	if d.loading {
		return d.pending != nil && (d.pending.Modified || d.pending.Path == "" && len(d.pending.Text) > 0)
	}
	return d.buffer.Modified()
}

func (d *editorDocument) load(path string, cursor int) {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	if d.pending == nil {
		d.pending = &document.Snapshot{ID: d.id, Path: path, Title: filepath.Base(path), Cursor: cursor, Newline: d.newline}
	}
	d.loading = true
	d.view.Widget.SetEditable(false)
	d.page.SetLoading(true)
	d.page.SetTitle(filepath.Base(path))
	operation := d.window.activityHub.Begin(activity.File, "Opening "+filepath.Base(path))
	go func() {
		file, err := document.Open(path)
		var props editorconfig.Properties
		if err == nil {
			props, err = editorconfig.Resolve(file.Path)
		}
		dispatch.Main(func() {
			fromSession := d.fromSession
			d.fromSession = false
			if d.closed {
				operation.Cancel()
				return
			}
			if err != nil {
				d.loading = false
				d.pending = nil
				d.afterLoad = nil
				d.view.Widget.SetEditable(true)
				d.page.SetLoading(false)
				if errors.Is(err, fs.ErrNotExist) && fromSession {
					// A restored tab without unsaved text whose file is gone
					// would otherwise come back as an empty new file forever.
					operation.Finish("no longer exists", "", false)
					d.window.toast(fmt.Sprintf("“%s” no longer exists", filepath.Base(path)))
					d.path = ""
					d.window.tabs.ClosePage(d.page)
					return
				}
				if errors.Is(err, fs.ErrNotExist) {
					// A missing path opens as a new, empty file with that name.
					d.path, d.modTime = path, 0
					d.view.SetLanguage(path, "")
					d.updatePresentation()
					operation.Finish("new file", "", false)
					return
				}
				operation.Fail(err)
				slog.Warn("open document", "path", path, "err", err)
				d.window.toast(fmt.Sprintf("Couldn’t open “%s”", filepath.Base(path)))
				if d.buffer.CharCount() > 0 {
					// A failed reload keeps the previous text and stops retrying.
					d.diskWarn = true
					return
				}
				// Never keep a path whose content was not loaded: saving would
				// replace the real file with an empty buffer.
				d.path = ""
				d.window.tabs.ClosePage(d.page)
				return
			}
			d.path, d.newline, d.bom, d.mode, d.modTime, d.props = file.Path, file.Newline, file.BOM, file.Mode, file.ModTime, props
			d.diskWarn = false
			d.insertChunks(file.Text, false, cursor, func(current, total int) {
				operation.Progress(int64(current), int64(total))
			}, func(complete bool) {
				if !complete {
					operation.Cancel()
					return
				}
				operation.Finish(humanByteCount(len(file.Text)), "", false)
				d.startLSP()
				d.startExternalWatch()
				d.refreshDiffBase()
			})
		})
	}()
}

func (d *editorDocument) insertChunks(data []byte, modified bool, cursor int, progress func(int, int), done func(bool)) {
	d.loading = true
	d.view.Widget.SetEditable(false)
	d.page.SetLoading(true)
	d.view.SetHighlighting(false)
	d.buffer.BeginIrreversibleAction()
	d.buffer.SetText("")
	offset := 0
	glib.IdleAdd(func() bool {
		if d.closed {
			d.buffer.EndIrreversibleAction()
			if done != nil {
				done(false)
			}
			return false
		}
		if offset < len(data) {
			end := min(offset+loadChunkSize, len(data))
			for end > offset && end < len(data) && !utf8.RuneStart(data[end]) {
				end--
			}
			d.buffer.Insert(d.buffer.EndIter(), string(data[offset:end]))
			offset = end
			if progress != nil {
				progress(offset, len(data))
			}
			return true
		}
		d.buffer.EndIrreversibleAction()
		d.applyEditorConfig()
		d.view.SetLanguage(d.path, "")
		d.view.SetHighlighting(true)
		d.scanBranding()
		d.buffer.SetModified(modified)
		d.buffer.PlaceCursor(d.buffer.IterAtOffset(min(cursor, d.buffer.CharCount())))
		d.loading = false
		d.pending = nil
		d.view.Widget.SetEditable(true)
		d.page.SetLoading(false)
		d.updatePresentation()
		d.scheduleMarkdownPreview()
		if done != nil {
			done(true)
		}
		if after := d.afterLoad; after != nil {
			d.afterLoad = nil
			after()
		}
		return false
	})
}

// attachRestoredFile reads the metadata of a file whose unsaved text came from
// the session. A savedModTime that differs from the disk makes the next save
// ask before overwriting changes made while E was closed.
func (d *editorDocument) attachRestoredFile(savedModTime int64) {
	path := d.path
	go func() {
		info, statErr := os.Stat(path)
		bom := false
		if statErr == nil {
			if file, err := os.Open(path); err == nil {
				head := make([]byte, 3)
				n, _ := io.ReadFull(file, head)
				bom = bytes.Equal(head[:n], []byte{0xef, 0xbb, 0xbf})
				if err := file.Close(); err != nil {
					logging.Trace("close restored file", "path", path, "err", err)
				}
			}
		}
		props, propsErr := editorconfig.Resolve(path)
		dispatch.Main(func() {
			if d.closed || d.path != path {
				return
			}
			if statErr == nil {
				d.mode = info.Mode() & (os.ModePerm | os.ModeSetuid | os.ModeSetgid | os.ModeSticky)
				d.bom = bom
				d.modTime = savedModTime
				if d.modTime == 0 {
					d.modTime = info.ModTime().UnixNano()
				}
			}
			if propsErr == nil {
				d.props = props
				d.applyEditorConfig()
			}
			d.startLSP()
			d.startExternalWatch()
			d.refreshDiffBase()
		})
	}()
}

func (d *editorDocument) textSnapshotAsync(valid func() bool, done func(string)) {
	total := d.buffer.CharCount()
	offset := 0
	var text strings.Builder
	text.Grow(total)
	glib.IdleAdd(func() bool {
		if d.closed || !valid() {
			return false
		}
		if offset < total {
			end := min(offset+loadChunkSize, total)
			text.WriteString(d.buffer.Text(d.buffer.IterAtOffset(offset), d.buffer.IterAtOffset(end), true))
			offset = end
			return true
		}
		done(text.String())
		return false
	})
}

// indentation returns whether Tab inserts spaces, and the indent width in
// columns, after EditorConfig overrides.
func (d *editorDocument) indentation() (spaces bool, width int) {
	spaces = d.window.options.Config.Editor.InsertSpaces
	if d.props.IndentStyle != "" {
		spaces = d.props.IndentStyle == "space"
	}
	width = d.tabWidth()
	if d.props.IndentSize > 0 {
		width = d.props.IndentSize
	}
	return spaces, width
}

func (d *editorDocument) applyEditorConfig() {
	indentWidth := -1
	if d.props.IndentSize > 0 {
		indentWidth = d.props.IndentSize
	}
	spaces, _ := d.indentation()
	d.view.SetOptions(d.window.options.Config.Editor.LineNumbers, true, spaces, d.tabWidth(), indentWidth)
	d.newline = newlineFromConfig(d.props.EndOfLine, d.newline)
	d.bom = bomFromConfig(d.props.Charset, d.bom)
}

// bomFromConfig applies an EditorConfig charset to the file's BOM; other
// charsets and an unset value keep what the file had.
func bomFromConfig(charset string, current bool) bool {
	switch charset {
	case "utf-8-bom":
		return true
	case "utf-8":
		return false
	}
	return current
}

func (d *editorDocument) save(path string) { d.saveThen(path, nil) }

func (d *editorDocument) saveThen(path string, after func(bool)) {
	if d.loading {
		// The buffer holds only part of the file until loading finishes.
		d.window.toast("Wait for the document to finish loading")
		if after != nil {
			after(false)
		}
		return
	}
	if path != d.path {
		go func() {
			props, err := editorconfig.Resolve(path)
			dispatch.Main(func() {
				if d.closed {
					if after != nil {
						after(false)
					}
					return
				}
				if err != nil {
					slog.Debug("resolve EditorConfig before Save As", "path", path, "err", err)
					props = editorconfig.Properties{}
				}
				d.queueSave(path, props, after)
			})
		}()
		return
	}
	d.queueSave(path, d.props, after)
}

func (d *editorDocument) queueSave(path string, props editorconfig.Properties, after func(bool)) {
	start, end := d.buffer.Bounds()
	text := []byte(d.buffer.Text(start, end, true))
	newline := newlineFromConfig(props.EndOfLine, d.newline)
	bom := bomFromConfig(props.Charset, d.bom)
	expectedModTime := int64(0)
	if path == d.path {
		expectedModTime = d.modTime
	}
	d.saveQueue = append(d.saveQueue, &saveRequest{
		path: path, text: text,
		newline: newline, bom: bom, mode: d.mode, props: props, expectedModTime: expectedModTime,
		revision: d.revision, cursor: d.buffer.IterAtMark(d.buffer.GetInsert()).Offset(),
		after: after,
	})
	d.runNextSave()
}

func (d *editorDocument) runNextSave() {
	if d.saveRunning || len(d.saveQueue) == 0 || d.closed {
		return
	}
	request := d.saveQueue[0]
	d.saveQueue = d.saveQueue[1:]
	d.saveRunning = true
	d.page.SetLoading(true)
	operation := d.window.activityHub.Begin(activity.File, "Saving "+filepath.Base(request.path))
	go func() {
		request.prepared = document.PrepareSave(request.text,
			boolOr(request.props.TrimTrailingWhitespace, false), boolOr(request.props.InsertFinalNewline, false))
		modTime, err := d.window.saveFile(request)
		dispatch.Main(func() {
			d.saveRunning = false
			if d.closed {
				operation.Cancel()
				if request.after != nil {
					request.after(false)
				}
				return
			}
			if errors.Is(err, document.ErrChangedOnDisk) {
				operation.Fail(err)
				d.confirmOverwrite(request)
				return
			}
			if err != nil {
				slog.Warn("save document", "path", request.path, "err", err)
				operation.Fail(err)
				if request.after != nil {
					request.after(false)
				}
				d.page.SetLoading(len(d.saveQueue) > 0)
				d.runNextSave()
				return
			}
			oldPath := d.path
			d.modTime = modTime
			if oldPath != request.path {
				d.applyPathChange(request.path, request.props)
			} else {
				d.path = request.path
				d.refreshDiffBase()
			}
			d.diskWarn = false
			for _, queued := range d.saveQueue {
				if queued.path == request.path && !queued.force {
					queued.expectedModTime = modTime
				}
			}
			savedCurrentRevision := d.revision == request.revision
			if savedCurrentRevision {
				if !bytes.Equal(request.text, request.prepared) {
					d.applySaveCleanup(request.text, request.prepared)
				}
				d.buffer.SetModified(false)
			}
			d.view.SetLanguage(request.path, "")
			d.updatePresentation()
			operation.Finish(humanByteCount(len(request.prepared)), "", false)
			if len(d.lsp) == 0 {
				d.startLSP()
			} else if oldPath == request.path {
				d.notifyLSPSave()
			}
			d.startExternalWatch()
			if request.after != nil {
				request.after(savedCurrentRevision)
			}
			d.page.SetLoading(len(d.saveQueue) > 0)
			d.runNextSave()
		})
	}()
}

// applySaveCleanup brings the buffer in line with the saved text as small
// edits, so undo, LSP, search, and branding see each change. PrepareSave only
// removes trailing spaces and tabs per line and may add a final newline.
func (d *editorDocument) applySaveCleanup(text, prepared []byte) {
	type cut struct{ start, end int }
	var cuts []cut
	offset := 0
	savedLines := bytes.Split(prepared, []byte("\n"))
	for index, line := range bytes.Split(text, []byte("\n")) {
		length := utf8.RuneCount(line)
		if index < len(savedLines) && len(savedLines[index]) < len(line) {
			cuts = append(cuts, cut{offset + utf8.RuneCount(savedLines[index]), offset + length})
		}
		offset += length + 1
	}
	d.buffer.BeginUserAction()
	defer d.buffer.EndUserAction()
	for index := len(cuts) - 1; index >= 0; index-- {
		d.buffer.Delete(d.buffer.IterAtOffset(cuts[index].start), d.buffer.IterAtOffset(cuts[index].end))
	}
	if len(prepared) > 0 && prepared[len(prepared)-1] == '\n' {
		if end := d.buffer.EndIter(); !end.BackwardChar() || end.Char() != '\n' {
			d.buffer.Insert(d.buffer.EndIter(), "\n")
		}
	}
}

func (d *editorDocument) changePath(path string) {
	d.applyPathChange(path, editorconfig.Properties{})
	go func() {
		props, err := editorconfig.Resolve(path)
		dispatch.Main(func() {
			if d.closed || d.path != path {
				return
			}
			if err != nil {
				slog.Debug("resolve EditorConfig after path change", "path", path, "err", err)
				return
			}
			d.props = props
			d.applyEditorConfig()
		})
	}()
}

func (d *editorDocument) applyPathChange(path string, props editorconfig.Properties) {
	d.stopLSP()
	d.path = path
	d.props = props
	d.applyEditorConfig()
	d.view.SetLanguage(path, "")
	d.updatePresentation()
	d.startLSP()
	d.refreshDiffBase()
}

func (d *editorDocument) confirmOverwrite(request *saveRequest) {
	dialog := adw.NewAlertDialog(
		"File changed on disk",
		fmt.Sprintf("“%s” was changed by another program. Saving will overwrite those changes.", filepath.Base(request.path)),
	)
	dialog.AddResponse("cancel", "Cancel")
	dialog.AddResponse("overwrite", "Save Anyway")
	dialog.SetCloseResponse("cancel")
	dialog.SetResponseAppearance("overwrite", adw.ResponseDestructive)
	dialog.ConnectResponse(func(response string) {
		if response == "overwrite" && !d.closed {
			request.force = true
			for _, queued := range d.saveQueue {
				if queued.path == request.path {
					queued.force = true
				}
			}
			d.saveQueue = append([]*saveRequest{request}, d.saveQueue...)
		} else if request.after != nil {
			request.after(false)
		}
		d.page.SetLoading(len(d.saveQueue) > 0)
		d.runNextSave()
	})
	dialog.Present(d.window.win)
}

func (d *editorDocument) snapshot() document.Snapshot {
	if d.loading && d.pending != nil {
		return *d.pending
	}
	snapshot := document.Snapshot{
		ID: d.id, Path: d.path, Title: d.title(), Modified: d.buffer.Modified(),
		Cursor: d.buffer.IterAtMark(d.buffer.GetInsert()).Offset(), Newline: d.newline, ModTime: d.modTime,
	}
	// SaveSession writes text only for unsaved or untitled documents.
	if snapshot.Modified || snapshot.Path == "" {
		start, end := d.buffer.Bounds()
		snapshot.Text = []byte(d.buffer.Text(start, end, true))
	}
	return snapshot
}

func (d *editorDocument) scheduleCompletion() {
	if d.window.completer == nil || !d.window.options.Config.AI.Enabled || !d.window.options.Config.AI.Consented ||
		len(d.multiCursors) > 1 || d.privateCopy {
		return
	}
	if d.completionTimer != nil {
		d.completionTimer.Stop()
	}
	d.completionGen++
	gen := d.completionGen
	delay := time.Duration(d.window.options.Config.AI.DebounceMS) * time.Millisecond
	d.completionTimer = time.AfterFunc(delay, func() {
		dispatch.Main(func() {
			if !d.closed && gen == d.completionGen {
				d.requestCompletion(false)
			}
		})
	})
}

func (d *editorDocument) requestCompletion(manual bool) {
	logging.Trace("ui: completion requested", "manual", manual, "configured", d.window.completer != nil,
		"automatic", d.window.options.Config.AI.Enabled, "consented", d.window.options.Config.AI.Consented)
	// Cheap checks run before the activity starts, so automatic requests that
	// send nothing do not flash in the status bar. Only manual ones report why.
	skip := func(reason string) {
		if manual {
			d.window.activityHub.Begin(activity.AI, "Generating suggestion").Fail(errors.New(reason))
		}
	}
	if d.closed {
		return
	}
	if d.window.completer == nil {
		skip("no AI autocomplete models are configured")
		return
	}
	if d.privateCopy {
		// The model would receive the opened secrets as context.
		skip("AI suggestions are off for secrets that tuck opened")
		return
	}
	if d.loading {
		skip("document is still loading")
		return
	}
	if _, _, selected := d.buffer.SelectionBounds(); selected {
		skip("move the caret to request a suggestion")
		return
	}
	cursor := d.buffer.IterAtMark(d.buffer.GetInsert())
	offset := cursor.Offset()
	if !manual && offset == 0 {
		return
	}
	// Suggestions are drawn only beside the caret at a line end.
	if !cursor.EndsLine() {
		skip("move the caret to the end of a line")
		return
	}
	maxPrefix := d.window.options.Config.AI.PrefixSize
	maxSuffix := d.window.options.Config.AI.SuffixSize
	start := d.buffer.IterAtOffset(max(0, offset-maxPrefix))
	end := d.buffer.IterAtOffset(min(d.buffer.CharCount(), offset+maxSuffix))
	req := ai.Request{
		Prefix: d.buffer.Text(start, cursor, true), Suffix: d.buffer.Text(cursor, end, true),
		Filename: filepath.Base(d.path), Language: languageForPath(d.path),
	}
	if strings.TrimSpace(req.Prefix) == "" && !manual {
		return
	}
	operation := d.window.activityHub.Begin(activity.AI, "Generating suggestion")
	if d.completionCancel != nil {
		d.completionCancel()
	}
	d.completionGen++
	gen := d.completionGen
	ctx, cancel := context.WithCancel(d.window.ctx)
	d.completionCancel = cancel
	completer := d.window.completer
	requestedAt := time.Now()
	go func() {
		completion, err := completer.CompleteDetailed(ctx, req)
		if errors.Is(err, context.Canceled) {
			// Typing cancelled it; that is not a failure.
			operation.Cancel()
			return
		}
		if err != nil {
			operation.Fail(err)
			slog.Debug("AI completion", "duration", time.Since(requestedAt), "err", err)
			return
		}
		logging.Trace("ui: completion returned", "model", completion.Model, "characters", utf8.RuneCountInString(completion.Text),
			"cached", completion.Cached, "fallback", completion.Fallback, "duration", time.Since(requestedAt))
		dispatch.Main(func() {
			if d.closed || gen != d.completionGen || d.buffer.IterAtMark(d.buffer.GetInsert()).Offset() != offset {
				operation.Cancel()
				return
			}
			d.showCompletion(completion.Text, offset)
			note := ""
			if completion.Cached {
				note = "cached"
			} else if completion.Text == "" {
				note = "no suggestion"
			}
			operation.Finish(note, completion.Model, completion.Fallback)
		})
	}()
}

func (d *editorDocument) showCompletion(text string, offset int) {
	text = inlineCompletionText(text)
	d.showCompletionEdit(text, text, offset, offset, offset)
}

func (d *editorDocument) showCompletionEdit(display, insertion string, offset, replaceStart, replaceEnd int) {
	display = inlineCompletionText(display)
	insertion = inlineCompletionText(insertion)
	if display == "" || replaceStart < 0 || replaceEnd < replaceStart || replaceEnd > d.buffer.CharCount() {
		return
	}
	logging.Trace("ui: show completion", "active", d.window.win.IsActive(),
		"sensitive", d.window.content.IsSensitive(), "preferences", d.window.preferences != nil,
		"characters", utf8.RuneCountInString(display), "lines", strings.Count(display, "\n")+1)
	if !d.ghost.show(display, d.buffer.IterAtOffset(offset)) {
		d.ghostText = ""
		return
	}
	d.ghostText, d.ghostOffset = display, offset
	d.completionText = insertion
	d.replaceStart, d.replaceEnd = replaceStart, replaceEnd
	logging.Trace("ui: completion visible", "offset", offset)
}

func (d *editorDocument) dismissCompletion() {
	d.completionGen++
	if d.completionCancel != nil {
		d.completionCancel()
		d.completionCancel = nil
	}
	d.ghostText = ""
	d.completionText = ""
	d.replaceStart, d.replaceEnd = 0, 0
	if d.ghost != nil {
		d.ghost.hide()
	}
}

// continueCompletion keeps a suggestion while the user types the text it
// predicted: the rest is shown at once, with no new request.
func (d *editorDocument) continueCompletion() bool {
	typed := d.typedThrough
	d.typedThrough = ""
	if typed == "" || d.ghostText == "" {
		return false
	}
	rest := strings.TrimPrefix(d.completionText, typed)
	offset := d.ghostOffset + utf8.RuneCountInString(typed)
	d.dismissCompletion()
	if rest == "" || d.buffer.IterAtMark(d.buffer.GetInsert()).Offset() != offset {
		// Fully typed or moved away: request a fresh suggestion as usual.
		return false
	}
	d.showCompletion(rest, offset)
	return d.ghostText != ""
}

func (d *editorDocument) acceptCompletion(oneWord bool) {
	text := d.completionText
	if oneWord && d.replaceEnd == d.replaceStart {
		// Insert the next word in place; continueCompletion keeps the rest
		// of the suggestion visible.
		word := completionWord(text)
		if word == "" {
			return
		}
		start := d.replaceStart
		d.buffer.BeginUserAction()
		d.buffer.Insert(d.buffer.IterAtOffset(start), word)
		d.buffer.EndUserAction()
		d.applyBrandRange(start-1, start+utf8.RuneCountInString(word)+1)
		return
	}
	if oneWord {
		if d.replaceEnd > d.replaceStart {
			existing := d.buffer.Text(d.buffer.IterAtOffset(d.replaceStart), d.buffer.IterAtOffset(d.replaceEnd), true)
			if strings.HasPrefix(text, existing) {
				text = existing + completionWord(strings.TrimPrefix(text, existing))
			}
		} else {
			text = completionWord(text)
		}
	}
	if text == "" {
		return
	}
	start, end := d.replaceStart, d.replaceEnd
	d.dismissCompletion()
	d.buffer.BeginUserAction()
	if end > start {
		d.buffer.Delete(d.buffer.IterAtOffset(start), d.buffer.IterAtOffset(end))
	}
	d.buffer.Insert(d.buffer.IterAtOffset(start), text)
	d.buffer.EndUserAction()
	// Style accepted text now so it does not change color a frame later.
	d.applyBrandRange(start-1, start+utf8.RuneCountInString(text)+1)
}

func (d *editorDocument) tabWidth() int {
	if d.props.TabWidth > 0 {
		return d.props.TabWidth
	}
	return d.window.options.Config.Editor.TabWidth
}

func completionWord(text string) string {
	for index, r := range text {
		if index > 0 && (r == ' ' || r == '\t' || r == '\n' || strings.ContainsRune(".,;:()[]{}", r)) {
			return text[:index]
		}
	}
	return text
}

// startLSP connects the document to its language's server and, in a tuck
// repository, to tuck's. A private copy connects only to the tuck session
// that opened it.
func (d *editorDocument) startLSP() {
	if d.path == "" || d.buffer.CharCount() > largeFileSize {
		return
	}
	if len(d.lsp) > 0 {
		// Links made before the text loaded, as for a private copy, open now.
		for _, link := range d.lsp {
			d.openLSPDocument(link)
		}
		return
	}
	if d.privateCopy {
		if owner := d.lspOwner; owner != nil && d.window.lspSessions[owner.key] == owner {
			d.linkLSP(owner, tuckLanguage(d.path))
		}
		return
	}
	language := languageForPath(d.path)
	if command, args, ok := lsp.CommandFor(language, d.window.options.Config.LSP); ok {
		root := filepath.Dir(d.path)
		if d.window.projectRoot != "" {
			if relative, err := filepath.Rel(d.window.projectRoot, d.path); err == nil &&
				relative != ".." && !strings.HasPrefix(relative, ".."+string(filepath.Separator)) {
				root = d.window.projectRoot
			}
		}
		d.linkLSP(d.window.lspSessionFor(root, language, command, args), language)
	}
	if server, ok := tuckServerFor(d.path); ok {
		d.linkLSP(d.window.lspSessionFor(server.root, tuckSessionLanguage, server.command, tuckArgs), server.language)
	}
}

// lspSessionFor returns the running session for a project root, language
// and command, or starts one.
func (w *window) lspSessionFor(root, language, command string, args []string) *lspSession {
	key := strings.Join(append([]string{root, language, command}, args...), "\x00")
	if session := w.lspSessions[key]; session != nil {
		return session
	}
	// The server's lifetime is not tied to the window's context: cancelling
	// would kill it before it can clean up, and tuck removes its private
	// copies only when it exits by itself. Close stops it instead.
	ctx, cancel := context.WithCancel(context.Background())
	session := &lspSession{key: key, cancel: cancel, docs: make(map[*editorDocument]bool), tuck: language == tuckSessionLanguage}
	config := lsp.Config{
		Command: command, Args: args, Root: root, ClientVersion: w.options.Version, Handler: w.lspHandler(session),
	}
	if session.tuck {
		config.InitializationOptions = tuckInitializationOptions
	}
	session.client = lsp.New(config)
	w.lspSessions[key] = session
	go func() {
		err := session.client.Start(ctx)
		dispatch.Main(func() {
			if w.lspSessions[key] != session {
				return
			}
			if err != nil {
				slog.Debug("start LSP", "language", language, "err", err)
				delete(w.lspSessions, key)
				for doc := range session.docs {
					doc.dropLSPLink(session)
				}
				cancel()
				return
			}
			session.ready = true
			for doc := range session.docs {
				if link := doc.lspLinkFor(session); link != nil {
					doc.openLSPDocument(link)
				}
			}
		})
	}()
	return session
}

// linkLSP connects the document to a session and opens it there once both
// the server and the text are ready.
func (d *editorDocument) linkLSP(session *lspSession, language string) *lspLink {
	if link := d.lspLinkFor(session); link != nil {
		return link
	}
	link := &lspLink{session: session, uri: lsp.FileURI(d.path), language: language}
	d.lsp = append(d.lsp, link)
	session.docs[d] = true
	d.openLSPDocument(link)
	return link
}

func (d *editorDocument) lspLinkFor(session *lspSession) *lspLink {
	for _, link := range d.lsp {
		if link.session == session {
			return link
		}
	}
	return nil
}

// dropLSPLink forgets a session whose server could not start.
func (d *editorDocument) dropLSPLink(session *lspSession) {
	for i, link := range d.lsp {
		if link.session == session {
			d.lsp = append(d.lsp[:i], d.lsp[i+1:]...)
			d.refreshDiagnostics()
			return
		}
	}
}

func (d *editorDocument) lspReady() bool {
	for _, link := range d.lsp {
		if link.ready {
			return true
		}
	}
	return false
}

// notifyLSPChange sends one edit to every server the document is open in.
func (d *editorDocument) notifyLSPChange(change lsp.Change) {
	for _, link := range d.lsp {
		if !link.ready {
			continue
		}
		link.version++
		if err := link.session.client.Change(link.uri, link.version, []lsp.Change{change}); err != nil {
			slog.Debug("LSP change", "language", link.language, "err", err)
		}
	}
}

func (d *editorDocument) notifyLSPSave() {
	for _, link := range d.lsp {
		if !link.ready {
			continue
		}
		if err := link.session.client.Save(link.uri); err != nil {
			slog.Debug("LSP save", "language", link.language, "err", err)
		}
	}
}

func (d *editorDocument) openLSPDocument(link *lspLink) {
	if d.closed || d.loading || link.ready || link.opening || !link.session.ready || d.lspLinkFor(link.session) != link {
		return
	}
	link.opening = true
	revision := d.revision
	d.textSnapshotAsync(func() bool {
		return !d.closed && d.lspLinkFor(link.session) == link
	}, func(text string) {
		link.opening = false
		if d.revision != revision {
			d.openLSPDocument(link)
			return
		}
		if err := link.session.client.Open(link.uri, link.language, 1, text); err != nil {
			slog.Debug("open LSP document", "language", link.language, "err", err)
			return
		}
		link.version = 1
		link.ready = true
	})
}

// primaryLSPLink is the link to the document's own language server, which
// answers completion; tuck's never does.
func (d *editorDocument) primaryLSPLink() *lspLink {
	for _, link := range d.lsp {
		if link.ready && !link.session.tuck {
			return link
		}
	}
	return nil
}

func (d *editorDocument) requestLSPCompletion() {
	link := d.primaryLSPLink()
	if link == nil {
		d.window.toast("No language server is available for this file")
		return
	}
	iter := d.buffer.IterAtMark(d.buffer.GetInsert())
	position := d.lspPosition(iter)
	offset := iter.Offset()
	word := d.wordBeforeCaret(iter)
	// A new request replaces any pending AI or LSP suggestion request.
	d.dismissCompletion()
	gen := d.completionGen
	ctx, cancel := context.WithTimeout(d.window.ctx, 2*time.Second)
	d.completionCancel = cancel
	client, uri := link.session.client, link.uri
	go func() {
		defer cancel()
		items, err := client.Completions(ctx, uri, position)
		if err != nil {
			slog.Debug("LSP completion", "err", err)
			return
		}
		item, ok := bestCompletion(items, word)
		if !ok {
			return
		}
		dispatch.Main(func() {
			if d.closed || gen != d.completionGen || d.buffer.IterAtMark(d.buffer.GetInsert()).Offset() != offset {
				return
			}
			if !d.buffer.IterAtOffset(offset).EndsLine() {
				d.window.toast("Completions show only at the end of a line")
				return
			}
			insertion := item.InsertText
			if insertion == "" {
				insertion = item.Label
			}
			display := insertion
			start, end := offset, offset
			if word != "" && strings.HasPrefix(insertion, word) {
				// The server returned the whole word; replace what is typed.
				start = offset - utf8.RuneCountInString(word)
				display = strings.TrimPrefix(insertion, word)
			}
			if item.TextEdit != nil {
				var ok bool
				start, ok = d.offsetForLSPPosition(item.TextEdit.Range.Start)
				if !ok {
					return
				}
				end, ok = d.offsetForLSPPosition(item.TextEdit.Range.End)
				if !ok || end != offset || start > end {
					return
				}
				insertion = item.TextEdit.NewText
				existing := d.buffer.Text(d.buffer.IterAtOffset(start), d.buffer.IterAtOffset(end), true)
				display = insertion
				if strings.HasPrefix(insertion, existing) {
					display = strings.TrimPrefix(insertion, existing)
				}
			}
			d.showCompletionEdit(display, insertion, offset, start, end)
		})
	}()
}

// wordBeforeCaret returns the identifier characters right before iter.
func (d *editorDocument) wordBeforeCaret(iter *gtk.TextIter) string {
	start := iter.Copy()
	for {
		previous := start.Copy()
		if !previous.BackwardChar() || !isIdentifierRune(rune(previous.Char())) {
			break
		}
		start = previous
	}
	return d.buffer.Text(start, iter, true)
}

// bestCompletion picks the first item, in server order, whose filter text
// starts with the typed word, ignoring case. Servers often return items that
// do not match what is typed.
func bestCompletion(items []lsp.Completion, word string) (lsp.Completion, bool) {
	lowered := strings.ToLower(word)
	for _, item := range items {
		key := item.FilterText
		if key == "" {
			key = item.Label
		}
		if strings.HasPrefix(strings.ToLower(key), lowered) {
			return item, true
		}
	}
	return lsp.Completion{}, false
}

func (d *editorDocument) offsetForLSPPosition(position lsp.Position) (int, bool) {
	start, ok := d.buffer.IterAtLine(position.Line)
	if !ok || position.Character < 0 {
		return 0, false
	}
	end := start.Copy()
	end.ForwardToLineEnd()
	line := d.buffer.Text(start, end, true)
	units := 0
	runes := 0
	for _, value := range line {
		if units == position.Character {
			return start.Offset() + runes, true
		}
		width := 1
		if value > 0xffff {
			width = 2
		}
		if units+width > position.Character {
			return 0, false
		}
		units += width
		runes++
	}
	if units == position.Character {
		return start.Offset() + runes, true
	}
	return 0, false
}

// setDiagnostics stores one server's diagnostics for a document; each
// server's set replaces only its own.
func (w *window) setDiagnostics(session *lspSession, uri string, diagnostics []lsp.Diagnostic) {
	for doc := range session.docs {
		if doc.closed {
			continue
		}
		if link := doc.lspLinkFor(session); link != nil && link.uri == uri {
			link.diagnostics = diagnostics
			doc.refreshDiagnostics()
		}
	}
}

func (d *editorDocument) diagnosticCount() int {
	count := 0
	for _, link := range d.lsp {
		count += len(link.diagnostics)
	}
	return count
}

func (d *editorDocument) stopLSP() {
	if len(d.lsp) == 0 {
		return
	}
	for _, link := range d.lsp {
		if link.ready {
			if err := link.session.client.CloseDocument(link.uri); err != nil {
				slog.Debug("close LSP document", "language", link.language, "err", err)
			}
		}
		d.window.releaseLSPSession(link.session, d)
	}
	d.lsp = nil
	d.refreshDiagnostics()
}

// releaseLSPSession stops a session's server once its last document is gone.
// Close lets the server exit by itself, which tuck needs to remove its
// private copies; cancel only releases the context afterwards.
func (w *window) releaseLSPSession(session *lspSession, doc *editorDocument) {
	delete(session.docs, doc)
	if len(session.docs) > 0 || w.lspSessions[session.key] != session {
		return
	}
	delete(w.lspSessions, session.key)
	session.client.Close()
	go func() {
		<-session.client.Stopped()
		session.cancel()
	}()
}

func (d *editorDocument) startExternalWatch() {
	if d.watching || d.path == "" {
		return
	}
	d.watching = true
	glib.TimeoutAdd(2000, func() bool {
		if d.closed {
			return false
		}
		path, modTime := d.path, d.modTime
		if d.diskWarn || d.loading || d.saveRunning {
			return true
		}
		go func() {
			changed, err := document.ChangedOnDisk(path, modTime)
			exists := pathExists(path)
			dispatch.Main(func() {
				if d.closed || path != d.path || modTime != d.modTime || d.diskWarn || d.loading || d.saveRunning {
					return
				}
				if err != nil {
					slog.Debug("check external document change", "path", path, "err", err)
					return
				}
				if !changed {
					return
				}
				if exists && !d.buffer.Modified() {
					// Nothing unsaved can be lost, so follow the file on disk.
					d.stopLSP()
					d.load(path, d.buffer.IterAtMark(d.buffer.GetInsert()).Offset())
					return
				}
				d.diskWarn = true
				d.window.toast(filepath.Base(path) + " changed on disk")
			})
		}()
		return true
	})
}

func (d *editorDocument) lspPosition(iter *gtk.TextIter) lsp.Position {
	lineStart, ok := d.buffer.IterAtLine(iter.Line())
	if !ok {
		return lsp.Position{Line: iter.Line(), Character: iter.LineOffset()}
	}
	// UTF-16 length is the character count plus one per rune outside the
	// BMP, which are exactly the 4-byte UTF-8 sequences.
	units := iter.LineOffset()
	for _, b := range []byte(d.buffer.Text(lineStart, iter, true)) {
		if b >= 0xf0 {
			units++
		}
	}
	return lsp.Position{Line: iter.Line(), Character: units}
}

func (d *editorDocument) close() {
	if d.closed {
		return
	}
	d.closed = true
	for _, request := range d.saveQueue {
		if request.after != nil {
			request.after(false)
		}
	}
	d.saveQueue = nil
	d.stopDiff()
	d.dismissCompletion()
	if d.completionTimer != nil {
		d.completionTimer.Stop()
	}
	if d.previewTimer != nil {
		d.previewTimer.Stop()
	}
	d.stopLSP()
	d.destroyLSPPopovers()
	d.closeBranding()
	if d.ghost != nil {
		d.ghost.close()
	}
	d.view.Close()
}

func languageForPath(path string) string {
	extension := strings.ToLower(filepath.Ext(path))
	return map[string]string{
		".go": "go", ".py": "python", ".rs": "rust", ".c": "c", ".h": "c",
		".cc": "cpp", ".cpp": "cpp", ".hpp": "cpp", ".js": "javascript", ".jsx": "javascript",
		".ts": "typescript", ".tsx": "typescript", ".json": "json", ".md": "markdown",
		".html": "html", ".css": "css", ".sh": "shellscript", ".yaml": "yaml", ".yml": "yaml",
	}[extension]
}
