package ui

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/diamondburned/gotk4/pkg/gdk/v4"
	"github.com/diamondburned/gotk4/pkg/glib/v2"
	"github.com/diamondburned/gotk4/pkg/gtk/v4"
	"github.com/diamondburned/gotk4/pkg/pango"
	"github.com/jsnjack/e/internal/activity"
	"github.com/jsnjack/e/internal/dispatch"
	"github.com/jsnjack/e/internal/lsp"
	"github.com/jsnjack/e/internal/source"
)

const (
	// hoverTimeout and codeActionTimeout bound the wait for the answers to
	// a shortcut; commandTimeout covers a command that waits for a passphrase.
	hoverTimeout      = 3 * time.Second
	codeActionTimeout = 5 * time.Second
	commandTimeout    = 2 * time.Minute
	// hoverShortcut and codeActionShortcut are documented in the palette,
	// the shortcut list and the README.
	hoverShortcut      = "Ctrl+K Ctrl+I"
	codeActionShortcut = "Ctrl+."
	// errorToastSeconds keeps a server's error readable for longer; a toast
	// that never expired would hold back every toast after it.
	errorToastSeconds = 10
)

// lspHandler answers what a session's server sends on its own. Everything
// runs on the GTK thread; a reply after the window stopped declines.
func (w *window) lspHandler(session *lspSession) lsp.Handler {
	return lsp.Handler{
		Diagnostics: func(uri string, diagnostics []lsp.Diagnostic) {
			dispatch.Main(func() { w.setDiagnostics(session, uri, diagnostics) })
		},
		ShowMessage: func(message lsp.Message) {
			dispatch.Main(func() { w.showServerMessage(session, message) })
		},
		ApplyEdit: func(edit lsp.WorkspaceEdit, reply func(bool, string)) {
			dispatch.Main(func() {
				if w.ctx.Err() != nil {
					reply(false, "e is closing")
					return
				}
				reply(w.applyWorkspaceEdit(session, edit))
			})
		},
		ShowDocument: func(uri string, _ bool, reply func(bool)) {
			dispatch.Main(func() { reply(w.ctx.Err() == nil && w.showServerDocument(session, uri)) })
		},
	}
}

// editSpan is a text edit as buffer offsets.
type editSpan struct {
	start, end int
	text       string
}

// applyWorkspaceEdit applies a server's edit to open documents, each as one
// undo step. It applies nothing when any part cannot be applied, such as a
// document that changed after the server computed the edit.
func (w *window) applyWorkspaceEdit(session *lspSession, edit lsp.WorkspaceEdit) (bool, string) {
	if edit.Unsupported != "" {
		return false, edit.Unsupported
	}
	type planned struct {
		doc   *editorDocument
		spans []editSpan
	}
	plans := make([]planned, 0, len(edit.Documents))
	for _, change := range edit.Documents {
		doc, link := w.linkedDocument(session, change.URI)
		switch {
		case doc == nil:
			return false, "the document is not open in e"
		case doc.loading:
			return false, "the document is still loading"
		case change.Version != nil && *change.Version != link.version:
			return false, "the document changed"
		}
		spans, err := doc.editSpans(change.Edits)
		if err != nil {
			return false, err.Error()
		}
		plans = append(plans, planned{doc: doc, spans: spans})
	}
	for _, plan := range plans {
		plan.doc.applyEditSpans(plan.spans)
	}
	return true, ""
}

// linkedDocument finds the open document that a session knows by uri.
func (w *window) linkedDocument(session *lspSession, uri string) (*editorDocument, *lspLink) {
	for doc := range session.docs {
		if link := doc.lspLinkFor(session); link != nil && link.uri == uri && !doc.closed {
			return doc, link
		}
	}
	return nil, nil
}

// editSpans converts edits to offsets, last first, and rejects overlaps.
func (d *editorDocument) editSpans(edits []lsp.TextEdit) ([]editSpan, error) {
	spans := make([]editSpan, 0, len(edits))
	for _, edit := range edits {
		start, end := d.lspOffset(edit.Range.Start), d.lspOffset(edit.Range.End)
		if end < start {
			return nil, errors.New("an edit ends before it starts")
		}
		spans = append(spans, editSpan{start: start, end: end, text: edit.NewText})
	}
	sort.SliceStable(spans, func(i, j int) bool { return spans[i].start > spans[j].start })
	for i := 1; i < len(spans); i++ {
		if spans[i].end > spans[i-1].start {
			return nil, errors.New("the edits overlap")
		}
	}
	return spans, nil
}

// applyEditSpans applies spans, ordered last first, as one undo step. Each
// change reaches the language servers through the buffer's signals.
func (d *editorDocument) applyEditSpans(spans []editSpan) {
	d.buffer.BeginUserAction()
	for _, span := range spans {
		start, end := d.buffer.IterAtOffset(span.start), d.buffer.IterAtOffset(span.end)
		if span.end > span.start {
			d.buffer.Delete(start, end)
		}
		if span.text != "" {
			d.buffer.Insert(d.buffer.IterAtOffset(span.start), span.text)
		}
	}
	d.buffer.EndUserAction()
}

// lspOffset converts a position to a buffer offset. As the protocol says, a
// character past the line end means the line end, and a line past the last
// one means the end of the buffer.
func (d *editorDocument) lspOffset(position lsp.Position) int {
	if position.Line < 0 {
		return 0
	}
	start, ok := d.buffer.IterAtLine(position.Line)
	if !ok || position.Line >= d.buffer.LineCount() {
		return d.buffer.CharCount()
	}
	end := start.Copy()
	if !end.EndsLine() {
		end.ForwardToLineEnd()
	}
	units, runes := 0, 0
	for _, value := range d.buffer.Text(start, end, true) {
		width := 1
		if value > 0xffff {
			width = 2
		}
		if units+width > position.Character {
			break
		}
		units += width
		runes++
	}
	return start.Offset() + runes
}

// showServerDocument opens a document a server asked for. A tuck private
// copy joins only the session that opened it; see tuck.go.
func (w *window) showServerDocument(session *lspSession, uri string) bool {
	parsed, err := url.Parse(uri)
	if err != nil || parsed.Scheme != "file" || parsed.Path == "" {
		return false
	}
	path := parsed.Path
	if !isPrivateCopy(path) {
		w.openPath(path)
		return true
	}
	if doc, page := w.documentForPath(path); doc != nil {
		w.tabs.SetSelectedPage(page)
		doc.view.Widget.GrabFocus()
		doc.markPrivateCopy(session)
		return true
	}
	doc := w.newDocument(nil)
	doc.markPrivateCopy(session)
	doc.load(path, 0)
	return true
}

// showServerMessage shows a server's message. Information that answers a
// command the person ran, such as a revealed value, appears at the caret;
// other messages appear as toasts. The text is never logged.
func (w *window) showServerMessage(session *lspSession, message lsp.Message) {
	text := strings.TrimSpace(message.Text)
	if text == "" || message.Type == lsp.MessageLog {
		return
	}
	if message.Type == lsp.MessageInfo && message.DuringCommand {
		if doc := w.active(); doc != nil && doc.lspLinkFor(session) != nil {
			doc.showCaretPopover(text)
			return
		}
	}
	toast := newPlainToast(text)
	if message.Type == lsp.MessageError {
		toast.SetTimeout(errorToastSeconds)
	}
	w.toastOverlay.AddToast(toast)
}

func (w *window) showHover() {
	if doc := w.active(); doc != nil {
		doc.showHover()
	}
}

func (w *window) showCodeActions() {
	if doc := w.active(); doc != nil {
		doc.showCodeActions()
	}
}

// readyLSPLinks returns the links whose server answers a feature.
func (d *editorDocument) readyLSPLinks(answers func(*lsp.Client) bool) []*lspLink {
	var links []*lspLink
	for _, link := range d.lsp {
		if link.ready && answers(link.session.client) {
			links = append(links, link)
		}
	}
	return links
}

// lspRequest starts a hover or code-action request and returns a check that
// its answer is still wanted: the text, the caret and the request are the
// same.
func (d *editorDocument) lspRequest() func() bool {
	d.lspRequestGen++
	gen, revision := d.lspRequestGen, d.revision
	caret := d.buffer.IterAtMark(d.buffer.GetInsert()).Offset()
	return func() bool {
		return !d.closed && gen == d.lspRequestGen && revision == d.revision &&
			caret == d.buffer.IterAtMark(d.buffer.GetInsert()).Offset()
	}
}

// showHover shows, at the caret, the diagnostics on its line and what each
// server says about the text there.
func (d *editorDocument) showHover() {
	if len(d.lsp) == 0 {
		d.window.toast("No language server is running for this file")
		return
	}
	iter := d.buffer.IterAtMark(d.buffer.GetInsert())
	position := d.lspPosition(iter)
	var parts []string
	for _, diagnostic := range d.lineDiagnostics(iter.Line(), iter.Line()) {
		parts = append(parts, glib.MarkupEscapeText(diagnosticText(diagnostic)))
	}
	links := d.readyLSPLinks((*lsp.Client).HasHover)
	current := d.lspRequest()
	answers := make([]lsp.HoverText, len(links))
	ctx, cancel := context.WithTimeout(d.window.ctx, hoverTimeout)
	var wg sync.WaitGroup
	for i, link := range links {
		wg.Add(1)
		go func() {
			defer wg.Done()
			text, err := link.session.client.Hover(ctx, link.uri, position)
			if err != nil {
				slog.Debug("LSP hover", "language", link.language, "err", err)
				return
			}
			answers[i] = text
		}()
	}
	go func() {
		wg.Wait()
		cancel()
		dispatch.Main(func() {
			if !current() {
				return
			}
			var commands []lsp.Command
			var sessions []*lspSession
			for i, answer := range answers {
				if answer.Text == "" {
					continue
				}
				session := links[i].session
				var markup string
				markup, commands = hoverMarkup(answer, session.client.RunsCommand, commands)
				for len(sessions) < len(commands) {
					sessions = append(sessions, session)
				}
				parts = append(parts, markup)
			}
			if len(parts) == 0 {
				d.window.toast("Nothing to show here")
				return
			}
			d.showCaretMarkup(strings.Join(parts, "\n\n"), func(index int) {
				d.runCodeAction(codeActionItem{session: sessions[index], action: lsp.CodeAction{
					Title: commands[index].Title, Command: &commands[index],
				}})
			}, len(commands))
		})
	}()
}

func diagnosticText(diagnostic lsp.Diagnostic) string {
	if diagnostic.Source == "" {
		return diagnostic.Message
	}
	return diagnostic.Message + " (" + diagnostic.Source + ")"
}

// lineDiagnostics returns the diagnostics of every server that touch lines
// first to last.
func (d *editorDocument) lineDiagnostics(first, last int) []lsp.Diagnostic {
	var out []lsp.Diagnostic
	for _, link := range d.lsp {
		out = append(out, linkDiagnostics(link, first, last)...)
	}
	return out
}

func linkDiagnostics(link *lspLink, first, last int) []lsp.Diagnostic {
	var out []lsp.Diagnostic
	for _, diagnostic := range link.diagnostics {
		if diagnostic.Range.Start.Line <= last && diagnostic.Range.End.Line >= first {
			out = append(out, diagnostic)
		}
	}
	return out
}

// codeActionItem is an action and the session that offered it.
type codeActionItem struct {
	session *lspSession
	action  lsp.CodeAction
}

// showCodeActions asks every server for actions on the selection, or the
// caret, with its own diagnostics on those lines, and shows them in a menu.
func (d *editorDocument) showCodeActions() {
	links := d.readyLSPLinks((*lsp.Client).HasCodeActions)
	if len(links) == 0 {
		d.window.toast("No language server offers actions for this file")
		return
	}
	start, end, _ := d.buffer.SelectionBounds()
	span := lsp.Range{Start: d.lspPosition(start), End: d.lspPosition(end)}
	first, last := start.Line(), end.Line()
	current := d.lspRequest()
	answers := make([][]codeActionItem, len(links))
	ctx, cancel := context.WithTimeout(d.window.ctx, codeActionTimeout)
	var wg sync.WaitGroup
	for i, link := range links {
		diagnostics := linkDiagnostics(link, first, last)
		wg.Add(1)
		go func() {
			defer wg.Done()
			actions, err := link.session.client.CodeActions(ctx, link.uri, span, diagnostics)
			if err != nil {
				slog.Debug("LSP code actions", "language", link.language, "err", err)
				return
			}
			for _, action := range actions {
				answers[i] = append(answers[i], codeActionItem{session: link.session, action: action})
			}
		}()
	}
	go func() {
		wg.Wait()
		cancel()
		dispatch.Main(func() {
			if !current() {
				return
			}
			var items []codeActionItem
			for _, answer := range answers {
				items = append(items, answer...)
			}
			if len(items) == 0 {
				d.window.toast("No actions here")
				return
			}
			d.showCodeActionMenu(items)
		})
	}()
}

// showCodeActionMenu lists actions in a popover at the caret; Enter or a
// click runs one, Escape closes the menu.
func (d *editorDocument) showCodeActionMenu(items []codeActionItem) {
	d.closeCodeActionMenu()
	list := gtk.NewListBox()
	list.SetSelectionMode(gtk.SelectionBrowse)
	list.AddCSSClass("menu")
	for _, item := range items {
		label := gtk.NewLabel(item.action.Title)
		label.SetXAlign(0)
		label.SetMarginStart(6)
		label.SetMarginEnd(6)
		label.SetMarginTop(4)
		label.SetMarginBottom(4)
		list.Append(label)
	}
	popover := gtk.NewPopover()
	popover.SetChild(list)
	popover.SetParent(d.view.Widget)
	popover.SetPosition(gtk.PosBottom)
	popover.SetHasArrow(false)
	rect := d.caretRect()
	popover.SetPointingTo(&rect)
	list.ConnectRowActivated(func(row *gtk.ListBoxRow) {
		index := row.Index()
		popover.Popdown()
		if index >= 0 && index < len(items) {
			d.runCodeAction(items[index])
		}
	})
	popover.ConnectClosed(func() {
		if d.actionMenu == popover {
			d.actionMenu = nil
			// Unparenting inside the closed signal would remove the popover
			// while GTK still emits it.
			glib.IdleAdd(popover.Unparent)
		}
		if !d.closed {
			d.view.Widget.GrabFocus()
		}
	})
	d.actionMenu = popover
	popover.Popup()
	if row := list.RowAtIndex(0); row != nil {
		list.SelectRow(row)
		row.GrabFocus()
	}
}

func (d *editorDocument) closeCodeActionMenu() {
	if d.actionMenu == nil {
		return
	}
	popover := d.actionMenu
	d.actionMenu = nil
	popover.Popdown()
	popover.Unparent()
}

// runCodeAction resolves an action when its server computes the edit only
// on demand, applies its edit, then runs its command. The status bar shows
// it while it runs.
func (d *editorDocument) runCodeAction(item codeActionItem) {
	client := item.session.client
	operation := d.window.activityHub.Begin(activity.Language, item.action.Title)
	fail := func(err error) {
		operation.Fail(err)
		d.window.toast(fmt.Sprintf("%s failed: %v", item.action.Title, err))
	}
	ctx, cancel := context.WithTimeout(d.window.ctx, commandTimeout)
	go func() {
		action := item.action
		if action.NeedsResolve() {
			resolved, err := client.ResolveCodeAction(ctx, action)
			if err != nil {
				cancel()
				dispatch.Main(func() { fail(err) })
				return
			}
			action = resolved
		}
		dispatch.Main(func() {
			if action.Edit != nil {
				if applied, reason := d.window.applyWorkspaceEdit(item.session, *action.Edit); !applied {
					cancel()
					fail(errors.New(reason))
					return
				}
			}
			if action.Command == nil {
				cancel()
				operation.Finish("", "", false)
				return
			}
			command := *action.Command
			go func() {
				defer cancel()
				err := client.ExecuteCommand(ctx, command)
				dispatch.Main(func() {
					if err != nil {
						fail(err)
						return
					}
					operation.Finish("", "", false)
				})
			}()
		})
	}()
}

// caretRect is the caret's rectangle in the view's widget coordinates.
func (d *editorDocument) caretRect() gdk.Rectangle {
	location := d.view.Widget.IterLocation(d.buffer.IterAtMark(d.buffer.GetInsert()))
	x, y := d.view.Widget.BufferToWindowCoords(gtk.TextWindowWidget, location.X(), location.Y())
	return gdk.NewRectangle(x, y, 1, location.Height())
}

// showCaretPopover shows text below the caret. It closes on Escape, when the
// caret moves or the text changes, and forgets the text when it closes,
// because the text can be a revealed secret.
func (d *editorDocument) showCaretPopover(text string) {
	d.ensureCaretPopover()
	d.caretLinks, d.caretLinkCount = nil, 0
	d.caretLabel.SetText(text)
	d.popupAtCaret()
}

// showCaretMarkup shows Pango markup below the caret, as showCaretPopover
// shows text. A link with the href hoverLinkPrefix N runs run(N), for N
// below count.
func (d *editorDocument) showCaretMarkup(markup string, run func(int), count int) {
	d.ensureCaretPopover()
	d.caretLinks, d.caretLinkCount = run, count
	d.caretLabel.SetMarkup(markup)
	d.popupAtCaret()
}

// activateCaretLink runs the link that the popover's label activates. It
// handles every link, so that GTK never opens one as a URI.
func (d *editorDocument) activateCaretLink(uri string) bool {
	number, ok := strings.CutPrefix(uri, hoverLinkPrefix)
	index, err := strconv.Atoi(number)
	if ok && err == nil && index >= 0 && index < d.caretLinkCount && d.caretLinks != nil {
		d.caretLinks(index)
	}
	return true
}

func (d *editorDocument) popupAtCaret() {
	rect := d.caretRect()
	d.caretPopover.SetPointingTo(&rect)
	d.caretPopover.Popup()
}

func (d *editorDocument) ensureCaretPopover() {
	if d.caretPopover == nil {
		label := gtk.NewLabel("")
		label.SetWrap(true)
		label.SetWrapMode(pango.WrapWordChar)
		label.SetMaxWidthChars(80)
		label.SetXAlign(0)
		label.SetSelectable(true)
		popover := gtk.NewPopover()
		popover.SetChild(label)
		popover.SetParent(d.view.Widget)
		popover.SetPosition(gtk.PosBottom)
		popover.SetAutohide(false)
		popover.ConnectClosed(func() {
			label.SetText("")
			d.caretLinks, d.caretLinkCount = nil, 0
		})
		label.ConnectActivateLink(d.activateCaretLink)
		d.caretPopover, d.caretLabel = popover, label
	}
}

// closeCaretPopover reports whether a popover was open.
func (d *editorDocument) closeCaretPopover() bool {
	if d.caretPopover == nil || !d.caretPopover.IsVisible() {
		return false
	}
	d.caretPopover.Popdown()
	return true
}

// destroyLSPPopovers removes the document's popovers from its view before
// the view goes away.
func (d *editorDocument) destroyLSPPopovers() {
	d.closeCodeActionMenu()
	if d.caretPopover != nil {
		d.caretPopover.Popdown()
		d.caretPopover.Unparent()
		d.caretPopover, d.caretLabel = nil, nil
		d.caretLinks, d.caretLinkCount = nil, 0
	}
}

const (
	diagnosticErrorTag = iota
	diagnosticWarningTag
)

// refreshDiagnostics underlines every server's errors and warnings with a
// wavy line and updates the count in the title.
func (d *editorDocument) refreshDiagnostics() {
	if d.closed {
		return
	}
	if d.diagnosticTags[0] == nil {
		for i, spec := range []struct{ name, color string }{
			diagnosticErrorTag:   {"e-diagnostic-error", "#e01b24"},
			diagnosticWarningTag: {"e-diagnostic-warning", "#e5a50a"},
		} {
			tag := gtk.NewTextTag(spec.name)
			tag.SetObjectProperty("underline", pango.UnderlineError)
			color := gdk.NewRGBA(0, 0, 0, 1)
			color.Parse(spec.color)
			source.SetUnderlineColor(tag, &color)
			d.buffer.TagTable().Add(tag)
			d.diagnosticTags[i] = tag
		}
	}
	start, end := d.buffer.Bounds()
	for _, tag := range d.diagnosticTags {
		d.buffer.RemoveTag(tag, start, end)
	}
	if !d.loading {
		for _, link := range d.lsp {
			for _, diagnostic := range link.diagnostics {
				d.underlineDiagnostic(diagnostic)
			}
		}
	}
	if d.window.active() == d {
		d.window.updateTitle(d)
	}
}

func (d *editorDocument) underlineDiagnostic(diagnostic lsp.Diagnostic) {
	var tag *gtk.TextTag
	switch diagnostic.Severity {
	case lsp.SeverityError:
		tag = d.diagnosticTags[diagnosticErrorTag]
	case lsp.SeverityWarning, 0:
		tag = d.diagnosticTags[diagnosticWarningTag]
	default:
		// Information and hints are listed in the hover only.
		return
	}
	start, end := d.lspOffset(diagnostic.Range.Start), d.lspOffset(diagnostic.Range.End)
	if end <= start {
		// An empty range marks the character after it, or before it at a
		// line end.
		end = start + 1
		if iter := d.buffer.IterAtOffset(start); iter.EndsLine() && start > 0 {
			start, end = start-1, start
		}
	}
	d.buffer.ApplyTag(tag, d.buffer.IterAtOffset(start), d.buffer.IterAtOffset(end))
}
