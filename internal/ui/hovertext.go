package ui

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"

	"github.com/diamondburned/gotk4/pkg/glib/v2"

	"github.com/jsnjack/e/internal/lsp"
)

// hoverLinkPrefix starts the href of a command link in the caret popover;
// the number after it indexes the popover's commands.
const hoverLinkPrefix = "e-link:"

var (
	markdownLink = regexp.MustCompile(`\[([^\]\n]+)\]\(([^)\s]+)\)`)
	markdownCode = regexp.MustCompile("`([^`\n]+)`")
)

// hoverMarkup turns a server's hover into Pango markup. Plain text shows as
// written. Of Markdown, inline code is set in monospace, and a link to a
// command that the server runs, written command:NAME?ARGS with ARGS the
// percent-encoded JSON argument list, becomes a link whose href is
// hoverLinkPrefix and its index in commands; any other link shows its
// title, and the rest of the Markdown shows as written.
func hoverMarkup(hover lsp.HoverText, runs func(string) bool, commands []lsp.Command) (string, []lsp.Command) {
	if !hover.Markdown {
		return glib.MarkupEscapeText(hover.Text), commands
	}
	var markup strings.Builder
	rest := hover.Text
	for _, match := range markdownLink.FindAllStringSubmatchIndex(hover.Text, -1) {
		markup.WriteString(codeMarkup(hover.Text[len(hover.Text)-len(rest) : match[0]]))
		rest = hover.Text[match[1]:]
		title := hover.Text[match[2]:match[3]]
		command, ok := commandLink(hover.Text[match[4]:match[5]], runs)
		if !ok {
			markup.WriteString(glib.MarkupEscapeText(title))
			continue
		}
		command.Title = title
		fmt.Fprintf(&markup, `<a href="%s%d">%s</a>`, hoverLinkPrefix, len(commands), glib.MarkupEscapeText(title))
		commands = append(commands, command)
	}
	markup.WriteString(codeMarkup(rest))
	return markup.String(), commands
}

func codeMarkup(text string) string {
	var markup strings.Builder
	last := 0
	for _, match := range markdownCode.FindAllStringSubmatchIndex(text, -1) {
		markup.WriteString(glib.MarkupEscapeText(text[last:match[0]]))
		markup.WriteString("<tt>" + glib.MarkupEscapeText(text[match[2]:match[3]]) + "</tt>")
		last = match[1]
	}
	markup.WriteString(glib.MarkupEscapeText(text[last:]))
	return markup.String()
}

// commandLink reads a command: link target.
func commandLink(target string, runs func(string) bool) (lsp.Command, bool) {
	rest, ok := strings.CutPrefix(target, "command:")
	if !ok {
		return lsp.Command{}, false
	}
	name, query, _ := strings.Cut(rest, "?")
	if name == "" || !runs(name) {
		return lsp.Command{}, false
	}
	command := lsp.Command{Command: name}
	if query == "" {
		return command, true
	}
	data, err := url.PathUnescape(query)
	if err != nil || json.Unmarshal([]byte(data), &command.Arguments) != nil {
		return lsp.Command{}, false
	}
	return command, true
}
