package lsp

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// TextEdit replaces a range of a document with new text.
type TextEdit struct {
	Range   Range  `json:"range"`
	NewText string `json:"newText"`
}

// DocumentEdit is a set of edits to one document. Version is the document
// version the edits were computed for, or nil when any version will do.
type DocumentEdit struct {
	URI     string
	Version *int
	Edits   []TextEdit
}

// WorkspaceEdit is a change to one or more documents. Unsupported says why e
// cannot apply it, such as a file it should create, rename or delete.
type WorkspaceEdit struct {
	Documents   []DocumentEdit
	Unsupported string
}

// UnmarshalJSON reads either form of a WorkspaceEdit: documentChanges, which
// carry versions, or the older changes map.
func (e *WorkspaceEdit) UnmarshalJSON(data []byte) error {
	var wire struct {
		Changes         map[string][]TextEdit `json:"changes"`
		DocumentChanges []json.RawMessage     `json:"documentChanges"`
	}
	if err := json.Unmarshal(data, &wire); err != nil {
		return fmt.Errorf("decode workspace edit: %w", err)
	}
	*e = WorkspaceEdit{}
	if wire.DocumentChanges != nil {
		for _, raw := range wire.DocumentChanges {
			var change struct {
				Kind         string `json:"kind"`
				TextDocument struct {
					URI     string `json:"uri"`
					Version *int   `json:"version"`
				} `json:"textDocument"`
				Edits []TextEdit `json:"edits"`
			}
			if err := json.Unmarshal(raw, &change); err != nil {
				return fmt.Errorf("decode document change: %w", err)
			}
			if change.Kind != "" {
				e.Unsupported = "e does not " + change.Kind + " files from a language server"
				continue
			}
			e.Documents = append(e.Documents, DocumentEdit{
				URI: change.TextDocument.URI, Version: change.TextDocument.Version, Edits: change.Edits,
			})
		}
		return nil
	}
	uris := make([]string, 0, len(wire.Changes))
	for uri := range wire.Changes {
		uris = append(uris, uri)
	}
	sort.Strings(uris)
	for _, uri := range uris {
		e.Documents = append(e.Documents, DocumentEdit{URI: uri, Edits: wire.Changes[uri]})
	}
	return nil
}

// Command is a server command, run with ExecuteCommand.
type Command struct {
	Title     string            `json:"title"`
	Command   string            `json:"command"`
	Arguments []json.RawMessage `json:"arguments,omitempty"`
}

// CodeAction is an action a server offers for a range. It carries an edit, a
// command, both, or neither yet: then ResolveCodeAction fills it in.
type CodeAction struct {
	Title       string
	Kind        string
	IsPreferred bool
	// Disabled says why the action cannot run now; e leaves such actions out.
	Disabled string
	Edit     *WorkspaceEdit
	Command  *Command
	// raw is the action as the server sent it, which codeAction/resolve
	// must send back unchanged.
	raw      json.RawMessage
	hasData  bool
	resolver bool
}

// NeedsResolve reports whether the action must be resolved before it runs:
// the server computes its edit only when it is chosen.
func (a CodeAction) NeedsResolve() bool {
	return a.Edit == nil && a.hasData && a.resolver
}

func decodeCodeAction(raw json.RawMessage, resolver bool) (CodeAction, error) {
	var wire struct {
		Title       string                   `json:"title"`
		Kind        string                   `json:"kind"`
		IsPreferred bool                     `json:"isPreferred"`
		Disabled    *struct{ Reason string } `json:"disabled"`
		Edit        *WorkspaceEdit           `json:"edit"`
		Command     json.RawMessage          `json:"command"`
		Arguments   []json.RawMessage        `json:"arguments"`
		Data        json.RawMessage          `json:"data"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return CodeAction{}, fmt.Errorf("decode code action: %w", err)
	}
	action := CodeAction{
		Title: wire.Title, Kind: wire.Kind, IsPreferred: wire.IsPreferred, Edit: wire.Edit,
		raw: append(json.RawMessage(nil), raw...), hasData: len(wire.Data) > 0 && string(wire.Data) != "null",
		resolver: resolver,
	}
	if wire.Disabled != nil {
		action.Disabled = wire.Disabled.Reason
		if action.Disabled == "" {
			action.Disabled = "unavailable"
		}
	}
	switch {
	case len(wire.Command) > 0 && wire.Command[0] == '"':
		// A bare Command: its command field is the command's name.
		var name string
		if err := json.Unmarshal(wire.Command, &name); err != nil {
			return CodeAction{}, fmt.Errorf("decode command name: %w", err)
		}
		action.Command = &Command{Title: wire.Title, Command: name, Arguments: wire.Arguments}
	case len(wire.Command) > 0 && wire.Command[0] == '{':
		var command Command
		if err := json.Unmarshal(wire.Command, &command); err != nil {
			return CodeAction{}, fmt.Errorf("decode code-action command: %w", err)
		}
		action.Command = &command
	}
	return action, nil
}

// HoverText is what a server shows on hover. Markdown is set when the server
// sent Markdown, which can hold links to its commands; otherwise the text is
// plain.
type HoverText struct {
	Text     string
	Markdown bool
}

// Hover asks for the hover text at position. Its Text is "" when the server
// has nothing to show there.
func (c *Client) Hover(ctx context.Context, uri string, position Position) (HoverText, error) {
	var raw json.RawMessage
	if err := c.call(ctx, "textDocument/hover", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": position,
	}, &raw); err != nil {
		return HoverText{}, err
	}
	return decodeHover(raw)
}

func decodeHover(raw json.RawMessage) (HoverText, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return HoverText{}, nil
	}
	var wire struct {
		Contents json.RawMessage `json:"contents"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return HoverText{}, fmt.Errorf("decode hover: %w", err)
	}
	text, err := markedText(wire.Contents)
	if err != nil {
		return HoverText{}, fmt.Errorf("decode hover contents: %w", err)
	}
	var markup struct {
		Kind string `json:"kind"`
	}
	markdown := len(wire.Contents) > 0 && wire.Contents[0] == '{' &&
		json.Unmarshal(wire.Contents, &markup) == nil && markup.Kind == "markdown"
	return HoverText{Text: strings.TrimSpace(text), Markdown: markdown}, nil
}

// markedText reads hover contents: MarkupContent, a MarkedString (a string
// or a language and value), or a list of MarkedStrings.
func markedText(raw json.RawMessage) (string, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return "", nil
	}
	switch raw[0] {
	case '"':
		var text string
		err := json.Unmarshal(raw, &text)
		return text, err
	case '[':
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			return "", err
		}
		parts := make([]string, 0, len(items))
		for _, item := range items {
			text, err := markedText(item)
			if err != nil {
				return "", err
			}
			if strings.TrimSpace(text) != "" {
				parts = append(parts, strings.TrimSpace(text))
			}
		}
		return strings.Join(parts, "\n\n"), nil
	default:
		var content struct {
			Value string `json:"value"`
		}
		err := json.Unmarshal(raw, &content)
		return content.Value, err
	}
}

// CodeActions asks for the actions on span, passing the server's own
// diagnostics there. Disabled actions are left out.
func (c *Client) CodeActions(ctx context.Context, uri string, span Range, diagnostics []Diagnostic) ([]CodeAction, error) {
	if diagnostics == nil {
		diagnostics = []Diagnostic{}
	}
	var raw json.RawMessage
	if err := c.call(ctx, "textDocument/codeAction", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "range": span,
		"context": map[string]any{"diagnostics": diagnostics, "triggerKind": 1},
	}, &raw); err != nil {
		return nil, err
	}
	return decodeCodeActions(raw, c.resolveProvider.Load())
}

func decodeCodeActions(raw json.RawMessage, resolver bool) ([]CodeAction, error) {
	if len(raw) == 0 || string(raw) == "null" {
		return nil, nil
	}
	var items []json.RawMessage
	if err := json.Unmarshal(raw, &items); err != nil {
		return nil, fmt.Errorf("decode code actions: %w", err)
	}
	out := make([]CodeAction, 0, len(items))
	for _, item := range items {
		action, err := decodeCodeAction(item, resolver)
		if err != nil {
			return nil, err
		}
		if action.Disabled == "" && action.Title != "" {
			out = append(out, action)
		}
	}
	return out, nil
}

// ResolveCodeAction asks the server to fill in an action's edit.
func (c *Client) ResolveCodeAction(ctx context.Context, action CodeAction) (CodeAction, error) {
	c.commands.Add(1)
	defer c.commands.Add(-1)
	var raw json.RawMessage
	if err := c.call(ctx, "codeAction/resolve", action.raw, &raw); err != nil {
		return action, err
	}
	resolved, err := decodeCodeAction(raw, false)
	if err != nil {
		return action, err
	}
	return resolved, nil
}

// ExecuteCommand runs a server command and waits for it to finish. While it
// runs, the server may ask e to apply an edit, open a document or show a
// message.
func (c *Client) ExecuteCommand(ctx context.Context, command Command) error {
	c.commands.Add(1)
	defer c.commands.Add(-1)
	arguments := command.Arguments
	if arguments == nil {
		arguments = []json.RawMessage{}
	}
	return c.call(ctx, "workspace/executeCommand", map[string]any{
		"command": command.Command, "arguments": arguments,
	}, nil)
}
