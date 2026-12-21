package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestInitializeParams(t *testing.T) {
	tests := []struct {
		name         string
		handler      Handler
		options      any
		applyEdit    bool
		showDocument bool
		wantOptions  string
	}{
		{name: "without handler"},
		{
			name: "with handler",
			handler: Handler{
				ApplyEdit:    func(WorkspaceEdit, func(bool, string)) {},
				ShowDocument: func(string, bool, func(bool)) {},
			},
			options:   map[string]bool{"commandLinks": true},
			applyEdit: true, showDocument: true, wantOptions: `{"commandLinks":true}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			client := New(Config{
				Command: "fake", Root: ".", ClientVersion: "1.2.3", Handler: test.handler, InitializationOptions: test.options,
			})
			body, err := json.Marshal(client.initializeParams())
			if err != nil {
				t.Fatal(err)
			}
			var params struct {
				ClientInfo            struct{ Name, Version string } `json:"clientInfo"`
				InitializationOptions json.RawMessage                `json:"initializationOptions"`
				Capabilities          struct {
					TextDocument struct {
						Hover      struct{ ContentFormat []string } `json:"hover"`
						CodeAction struct {
							ResolveSupport struct{ Properties []string } `json:"resolveSupport"`
						} `json:"codeAction"`
					} `json:"textDocument"`
					Workspace struct {
						ApplyEdit     bool `json:"applyEdit"`
						WorkspaceEdit struct {
							DocumentChanges bool `json:"documentChanges"`
						} `json:"workspaceEdit"`
					} `json:"workspace"`
					Window struct {
						ShowDocument struct{ Support bool } `json:"showDocument"`
					} `json:"window"`
				} `json:"capabilities"`
			}
			if err := json.Unmarshal(body, &params); err != nil {
				t.Fatal(err)
			}
			if params.ClientInfo.Name != "e" || params.ClientInfo.Version != "1.2.3" {
				t.Errorf("clientInfo = %+v", params.ClientInfo)
			}
			if options := string(params.InitializationOptions); options != test.wantOptions {
				t.Errorf("initializationOptions = %s, want %s", options, test.wantOptions)
			}
			caps := params.Capabilities
			if !reflect.DeepEqual(caps.TextDocument.Hover.ContentFormat, []string{"plaintext"}) {
				t.Errorf("hover content format = %v", caps.TextDocument.Hover.ContentFormat)
			}
			if !reflect.DeepEqual(caps.TextDocument.CodeAction.ResolveSupport.Properties, []string{"edit"}) {
				t.Errorf("resolve support = %v", caps.TextDocument.CodeAction.ResolveSupport.Properties)
			}
			if caps.Workspace.ApplyEdit != test.applyEdit || caps.Workspace.WorkspaceEdit.DocumentChanges != test.applyEdit {
				t.Errorf("workspace capabilities = %+v", caps.Workspace)
			}
			if caps.Window.ShowDocument.Support != test.showDocument {
				t.Errorf("showDocument support = %v", caps.Window.ShowDocument.Support)
			}
		})
	}
}

func TestDecodeHover(t *testing.T) {
	tests := []struct {
		name string
		raw  string
		want HoverText
	}{
		{"null", `null`, HoverText{}},
		{"plain text", `{"contents":{"kind":"plaintext","value":"key version 2"}}`, HoverText{Text: "key version 2"}},
		{
			"markdown", `{"contents":{"kind":"markdown","value":"key version 2\n\n[Reveal value](command:tuck.reveal?%5B1%5D)"}}`,
			HoverText{Text: "key version 2\n\n[Reveal value](command:tuck.reveal?%5B1%5D)", Markdown: true},
		},
		{"marked string", `{"contents":"plain"}`, HoverText{Text: "plain"}},
		{"language string", `{"contents":{"language":"go","value":"func F()"}}`, HoverText{Text: "func F()"}},
		{"list", `{"contents":["one",{"language":"go","value":"two"},""]}`, HoverText{Text: "one\n\ntwo"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			got, err := decodeHover(json.RawMessage(test.raw))
			if err != nil {
				t.Fatal(err)
			}
			if got != test.want {
				t.Fatalf("hover = %+v, want %+v", got, test.want)
			}
		})
	}
}

func TestDecodeCodeActions(t *testing.T) {
	raw := `[
		{"title":"Seal value","kind":"quickfix","isPreferred":true,"data":{"line":2}},
		{"title":"Reveal value","command":{"title":"Reveal value","command":"tuck.reveal","arguments":["file:///a.yml",2]}},
		{"title":"Organize","command":"organize","arguments":[1]},
		{"title":"Later","disabled":{"reason":"not now"}},
		{"title":"Fix","edit":{"changes":{"file:///a.go":[{"range":{"start":{"line":0,"character":0},"end":{"line":0,"character":1}},"newText":"x"}]}}}
	]`
	tests := []struct {
		name     string
		resolver bool
		resolve  []bool
	}{
		{name: "server resolves", resolver: true, resolve: []bool{true, false, false, false}},
		{name: "server does not resolve", resolve: []bool{false, false, false, false}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			actions, err := decodeCodeActions(json.RawMessage(raw), test.resolver)
			if err != nil {
				t.Fatal(err)
			}
			titles := make([]string, len(actions))
			for i, action := range actions {
				titles[i] = action.Title
				if action.NeedsResolve() != test.resolve[i] {
					t.Errorf("%s: NeedsResolve = %v", action.Title, action.NeedsResolve())
				}
			}
			if want := []string{"Seal value", "Reveal value", "Organize", "Fix"}; !reflect.DeepEqual(titles, want) {
				t.Fatalf("titles = %v, want %v", titles, want)
			}
			if !actions[0].IsPreferred || actions[0].Kind != "quickfix" {
				t.Errorf("seal action = %+v", actions[0])
			}
			if command := actions[1].Command; command == nil || command.Command != "tuck.reveal" || len(command.Arguments) != 2 {
				t.Errorf("reveal command = %+v", command)
			}
			if command := actions[2].Command; command == nil || command.Command != "organize" || command.Title != "Organize" {
				t.Errorf("bare command = %+v", command)
			}
			if edit := actions[3].Edit; edit == nil || len(edit.Documents) != 1 || edit.Documents[0].Edits[0].NewText != "x" {
				t.Errorf("edit = %+v", edit)
			}
		})
	}
}

func TestWorkspaceEditJSON(t *testing.T) {
	three := 3
	tests := []struct {
		name string
		raw  string
		want WorkspaceEdit
	}{
		{
			name: "document changes",
			raw:  `{"documentChanges":[{"textDocument":{"uri":"file:///a","version":3},"edits":[{"range":{"start":{"line":1,"character":2},"end":{"line":1,"character":4}},"newText":"t"}]}]}`,
			want: WorkspaceEdit{Documents: []DocumentEdit{{URI: "file:///a", Version: &three, Edits: []TextEdit{
				{Range: Range{Start: Position{1, 2}, End: Position{1, 4}}, NewText: "t"},
			}}}},
		},
		{
			name: "unversioned document change",
			raw:  `{"documentChanges":[{"textDocument":{"uri":"file:///a","version":null},"edits":[]}]}`,
			want: WorkspaceEdit{Documents: []DocumentEdit{{URI: "file:///a", Edits: []TextEdit{}}}},
		},
		{
			name: "changes",
			raw:  `{"changes":{"file:///b":[],"file:///a":[]}}`,
			want: WorkspaceEdit{Documents: []DocumentEdit{{URI: "file:///a", Edits: []TextEdit{}}, {URI: "file:///b", Edits: []TextEdit{}}}},
		},
		{
			name: "file operation",
			raw:  `{"documentChanges":[{"kind":"create","uri":"file:///c"}]}`,
			want: WorkspaceEdit{Unsupported: "e does not create files from a language server"},
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var got WorkspaceEdit
			if err := json.Unmarshal([]byte(test.raw), &got); err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got, test.want) {
				t.Fatalf("edit = %+v, want %+v", got, test.want)
			}
		})
	}
}

// runActionsServer is a scripted server for TestActionsRoundTrip. Its
// command asks the client to apply an edit and open a document, then shows a
// message that reports both answers.
func runActionsServer() {
	reader := bufio.NewReader(os.Stdin)
	answers := map[string]json.RawMessage{}
	for {
		body, err := readFrame(reader)
		if err != nil {
			return
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(body, &message); err != nil {
			return
		}
		switch message.Method {
		case "":
			answers[string(message.ID)] = message.Result
		case "initialize":
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": map[string]any{"capabilities": map[string]any{
				"hoverProvider": true, "codeActionProvider": map[string]any{"resolveProvider": true},
				"executeCommandProvider": map[string]any{"commands": []string{"tuck.reveal", "tuck.edit"}},
			}}})
		case "textDocument/hover":
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": map[string]any{
				"contents": map[string]any{"kind": "plaintext", "value": "key version 1"},
			}})
		case "textDocument/codeAction":
			var params struct {
				Context struct{ Diagnostics []Diagnostic } `json:"context"`
			}
			if err := json.Unmarshal(message.Params, &params); err != nil {
				return
			}
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": []any{
				map[string]any{"title": "Seal value", "data": map[string]any{"diagnostics": len(params.Context.Diagnostics)}},
				map[string]any{"title": "Reveal value", "command": map[string]any{"title": "Reveal value", "command": "test.run"}},
			}})
		case "codeAction/resolve":
			var action map[string]any
			if err := json.Unmarshal(message.Params, &action); err != nil {
				return
			}
			action["edit"] = map[string]any{"changes": map[string]any{"file:///a.yml": []any{}}}
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": action})
		case "workspace/executeCommand":
			sendFake(map[string]any{"jsonrpc": "2.0", "id": 100, "method": "workspace/applyEdit", "params": map[string]any{
				"edit": map[string]any{"documentChanges": []any{map[string]any{
					"textDocument": map[string]any{"uri": "file:///a.yml", "version": 4}, "edits": []any{},
				}}},
			}})
			applied := waitAnswer(reader, answers, "100")
			sendFake(map[string]any{"jsonrpc": "2.0", "id": 101, "method": "window/showDocument", "params": map[string]any{
				"uri": "file:///copy.yml", "takeFocus": true,
			}})
			shown := waitAnswer(reader, answers, "101")
			sendFake(map[string]any{"jsonrpc": "2.0", "method": "window/showMessage", "params": map[string]any{
				"type": 3, "message": fmt.Sprintf("%s %s", applied, shown),
			}})
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": nil})
		case "shutdown":
			sendFake(map[string]any{"jsonrpc": "2.0", "id": message.ID, "result": nil})
		case "exit":
			return
		}
	}
}

// waitAnswer reads messages until the client answers the request with id.
func waitAnswer(reader *bufio.Reader, answers map[string]json.RawMessage, id string) json.RawMessage {
	for answers[id] == nil {
		body, err := readFrame(reader)
		if err != nil {
			os.Exit(1)
		}
		var message struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Result json.RawMessage `json:"result"`
		}
		if err := json.Unmarshal(body, &message); err != nil {
			os.Exit(1)
		}
		if message.Method == "" {
			answers[string(message.ID)] = message.Result
		}
	}
	return answers[id]
}

func sendFake(message any) {
	body, err := json.Marshal(message)
	if err != nil {
		os.Exit(1)
	}
	if _, err := fmt.Fprintf(os.Stdout, "Content-Length: %d\r\n\r\n%s", len(body), body); err != nil {
		os.Exit(1)
	}
}

func TestActionsRoundTrip(t *testing.T) {
	executable, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv(fakeServerEnv, "actions")
	var mu sync.Mutex
	var edits []WorkspaceEdit
	var shown []string
	messages := make(chan Message, 1)
	client := New(Config{Command: executable, Root: t.TempDir(), Handler: Handler{
		ApplyEdit: func(edit WorkspaceEdit, reply func(bool, string)) {
			mu.Lock()
			edits = append(edits, edit)
			mu.Unlock()
			go reply(true, "")
		},
		ShowDocument: func(uri string, takeFocus bool, reply func(bool)) {
			mu.Lock()
			shown = append(shown, fmt.Sprintf("%s %v", uri, takeFocus))
			mu.Unlock()
			reply(true)
		},
		ShowMessage: func(message Message) { messages <- message },
	}})
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if err := client.Start(ctx); err != nil {
		t.Fatal(err)
	}
	defer func() {
		client.Close()
		<-client.Stopped()
	}()
	if !client.HasHover() || !client.HasCodeActions() {
		t.Fatal("the server's hover and code-action providers were not recorded")
	}
	if !client.RunsCommand("tuck.edit") || client.RunsCommand("tuck.seal") {
		t.Fatal("the server's commands were not recorded")
	}

	t.Run("hover", func(t *testing.T) {
		hover, err := client.Hover(ctx, "file:///a.yml", Position{Line: 1})
		if err != nil || hover != (HoverText{Text: "key version 1"}) {
			t.Fatalf("hover = %+v, %v", hover, err)
		}
	})

	t.Run("code actions and resolve", func(t *testing.T) {
		actions, err := client.CodeActions(ctx, "file:///a.yml", Range{}, []Diagnostic{{Message: "secret"}})
		if err != nil || len(actions) != 2 {
			t.Fatalf("actions = %+v, %v", actions, err)
		}
		if !actions[0].NeedsResolve() || actions[1].NeedsResolve() {
			t.Fatalf("NeedsResolve = %v, %v", actions[0].NeedsResolve(), actions[1].NeedsResolve())
		}
		resolved, err := client.ResolveCodeAction(ctx, actions[0])
		if err != nil || resolved.Edit == nil || resolved.Title != "Seal value" || resolved.NeedsResolve() {
			t.Fatalf("resolved = %+v, %v", resolved, err)
		}
		if !strings.Contains(string(resolved.raw), `"diagnostics":1`) {
			t.Fatalf("the action's data did not reach the server and back: %s", resolved.raw)
		}
	})

	t.Run("command with server requests", func(t *testing.T) {
		if err := client.ExecuteCommand(ctx, Command{Command: "test.run"}); err != nil {
			t.Fatal(err)
		}
		select {
		case message := <-messages:
			if message.Type != MessageInfo || !message.DuringCommand ||
				message.Text != `{"applied":true} {"success":true}` {
				t.Fatalf("message = %+v", message)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("no message from the command")
		}
		mu.Lock()
		defer mu.Unlock()
		if len(edits) != 1 || len(edits[0].Documents) != 1 || *edits[0].Documents[0].Version != 4 {
			t.Fatalf("edits = %+v", edits)
		}
		if !reflect.DeepEqual(shown, []string{"file:///copy.yml true"}) {
			t.Fatalf("shown = %v", shown)
		}
	})
}

func TestServerRequestsWithHandler(t *testing.T) {
	tests := []struct {
		name    string
		request string
		want    string
	}{
		{
			name:    "apply edit refused",
			request: `{"jsonrpc":"2.0","id":8,"method":"workspace/applyEdit","params":{"edit":{"changes":{}}}}`,
			want:    `{"id":8,"jsonrpc":"2.0","result":{"applied":false,"failureReason":"the document changed"}}`,
		},
		{
			name:    "external document declined",
			request: `{"jsonrpc":"2.0","id":9,"method":"window/showDocument","params":{"uri":"https://example.com","external":true}}`,
			want:    `{"id":9,"jsonrpc":"2.0","result":{"success":false}}`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			writer := &gatedWriter{release: make(chan struct{})}
			close(writer.release)
			client := runningClient(writer)
			client.handler = Handler{
				ApplyEdit:    func(_ WorkspaceEdit, reply func(bool, string)) { reply(false, "the document changed") },
				ShowDocument: func(string, bool, func(bool)) { t.Error("an external document reached the handler") },
			}
			go client.writeLoop()
			defer close(client.done)
			client.handle([]byte(test.request))
			deadline := time.Now().Add(2 * time.Second)
			for time.Now().Before(deadline) {
				if frames := writer.frames(t); len(frames) == 1 {
					got, err := json.Marshal(frames[0])
					if err != nil {
						t.Fatal(err)
					}
					if string(got) != test.want {
						t.Fatalf("reply = %s, want %s", got, test.want)
					}
					return
				}
				time.Sleep(5 * time.Millisecond)
			}
			t.Fatal("no reply written")
		})
	}
}
