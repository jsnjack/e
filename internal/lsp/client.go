// Package lsp implements the dependency-free subset of the Language Server
// Protocol that e uses: document sync, completion, diagnostics, hover, code
// actions and commands, and the server's requests to apply an edit, open a
// document, and show a message.
package lsp

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// Position identifies a UTF-16 line and character offset.
type Position struct {
	Line      int `json:"line"`
	Character int `json:"character"`
}

// Range identifies a document region.
type Range struct {
	Start Position `json:"start"`
	End   Position `json:"end"`
}

// Change is one incremental document update.
type Change struct {
	Range *Range `json:"range,omitempty"`
	Text  string `json:"text"`
}

// Diagnostic severities.
const (
	SeverityError   = 1
	SeverityWarning = 2
)

// Diagnostic is a language-server problem marker. Code and Data are kept as
// the server sent them, so a code-action request can return them unchanged.
type Diagnostic struct {
	Range    Range           `json:"range"`
	Severity int             `json:"severity,omitempty"`
	Code     json.RawMessage `json:"code,omitempty"`
	Source   string          `json:"source,omitempty"`
	Message  string          `json:"message"`
	Data     json.RawMessage `json:"data,omitempty"`
}

// Completion is a language-server completion item.
type Completion struct {
	Label      string
	Detail     string
	InsertText string
	SortText   string
	FilterText string
	Preselect  bool
	TextEdit   *struct {
		Range   Range  `json:"range"`
		NewText string `json:"newText"`
	}
}

type response struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Result  json.RawMessage `json:"result,omitempty"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error,omitempty"`
	Method string          `json:"method,omitempty"`
	Params json.RawMessage `json:"params,omitempty"`
}

const (
	defaultInitializeTimeout = 20 * time.Second
	defaultShutdownTimeout   = 2 * time.Second
	defaultExitTimeout       = 2 * time.Second
)

// timeouts bounds the lifecycle steps; tests shorten them per client.
type timeouts struct {
	initialize time.Duration
	shutdown   time.Duration
	exit       time.Duration
}

// MessageType is the kind of a window/showMessage notification.
type MessageType int

// Message types, from the most to the least severe.
const (
	MessageError   MessageType = 1
	MessageWarning MessageType = 2
	MessageInfo    MessageType = 3
	MessageLog     MessageType = 4
)

// Message is a window/showMessage notification. DuringCommand is set when
// it arrives while a command or code-action resolve that e sent is running,
// so the message is the answer to something the person asked for.
type Message struct {
	Type          MessageType
	Text          string
	DuringCommand bool
}

// Handler receives what a language server sends on its own. The client calls
// each function on its reader goroutine, so a function must return quickly;
// ApplyEdit and ShowDocument answer through reply, once, from any goroutine.
// A nil function declines: the client then does not advertise the feature.
type Handler struct {
	Diagnostics  func(uri string, diagnostics []Diagnostic)
	ShowMessage  func(message Message)
	ApplyEdit    func(edit WorkspaceEdit, reply func(applied bool, reason string))
	ShowDocument func(uri string, takeFocus bool, reply func(success bool))
}

// Config names the server to run and who answers it.
type Config struct {
	Command string
	Args    []string
	// Root is the project folder sent as rootUri.
	Root string
	// ClientVersion is e's version, sent in clientInfo.
	ClientVersion string
	// InitializationOptions are sent as they are when not nil.
	InitializationOptions any
	Handler               Handler
}

// clientName is how e introduces itself in clientInfo.
const clientName = "e"

// Client owns one language-server subprocess.
type Client struct {
	command       string
	args          []string
	rootURI       string
	clientVersion string
	options       any
	handler       Handler

	// stateMu orders Start against Close so a closed client never launches.
	stateMu sync.Mutex
	cmd     *exec.Cmd
	closed  bool

	stdin io.WriteCloser
	// queueMu guards an unbounded FIFO of outgoing messages. Requests,
	// notifications, and replies share it so the server sees them in order.
	queueMu     sync.Mutex
	queue       []outbound
	running     bool
	queueSignal chan struct{}

	nextID    atomic.Int64
	pendMu    sync.Mutex
	pending   map[int64]chan response
	done      chan struct{}
	closeOnce sync.Once
	waitOnce  sync.Once
	exited    chan struct{}
	stopped   chan struct{}
	timeouts  timeouts

	// What the server said it provides in its initialize result.
	hoverProvider      atomic.Bool
	codeActionProvider atomic.Bool
	resolveProvider    atomic.Bool
	commandNames       atomic.Pointer[[]string]
	// commands counts the commands and resolves e is waiting for.
	commands atomic.Int32
}

type outbound struct {
	message any
	result  chan error
}

// New constructs a client. Start must be called before document operations.
func New(config Config) *Client {
	return &Client{
		command: config.Command, args: append([]string(nil), config.Args...), rootURI: FileURI(config.Root),
		clientVersion: config.ClientVersion, options: config.InitializationOptions, handler: config.Handler,
		pending: make(map[int64]chan response),
		done:    make(chan struct{}), queueSignal: make(chan struct{}, 1),
		exited: make(chan struct{}), stopped: make(chan struct{}),
		timeouts: timeouts{defaultInitializeTimeout, defaultShutdownTimeout, defaultExitTimeout},
	}
}

// Start launches and initializes the language server. The process lives until
// ctx is cancelled or Close is called; initialize alone is bounded by a 20 s
// timeout. A failed initialize closes the client and reaps the process.
func (c *Client) Start(ctx context.Context) error {
	if strings.TrimSpace(c.command) == "" {
		return fmt.Errorf("language-server command is empty")
	}
	stdout, stderr, err := c.launch(ctx)
	if err != nil {
		return err
	}
	go c.writeLoop()
	go c.readLoop(stdout)
	go c.logStderr(stderr)
	initCtx, cancel := context.WithTimeout(ctx, c.timeouts.initialize)
	defer cancel()
	var initialized json.RawMessage
	if err := c.call(initCtx, "initialize", c.initializeParams(), &initialized); err != nil {
		c.Close()
		return fmt.Errorf("initialize language server: %w", err)
	}
	c.readServerCapabilities(initialized)
	if err := c.notify("initialized", map[string]any{}); err != nil {
		c.Close()
		return fmt.Errorf("notify initialized: %w", err)
	}
	return nil
}

func (c *Client) initializeParams() map[string]any {
	info := map[string]any{"name": clientName}
	if c.clientVersion != "" {
		info["version"] = c.clientVersion
	}
	workspace := map[string]any{}
	if c.handler.ApplyEdit != nil {
		workspace["applyEdit"] = true
		workspace["workspaceEdit"] = map[string]any{"documentChanges": true}
	}
	window := map[string]any{}
	if c.handler.ShowDocument != nil {
		window["showDocument"] = map[string]any{"support": true}
	}
	params := map[string]any{
		"processId": osProcessID(), "rootUri": c.rootURI, "clientInfo": info,
		"capabilities": map[string]any{
			"general": map[string]any{"positionEncodings": []string{"utf-16"}},
			"textDocument": map[string]any{
				"synchronization":    map[string]any{"didSave": true},
				"completion":         map[string]any{"completionItem": map[string]any{"snippetSupport": false}},
				"hover":              map[string]any{"contentFormat": []string{"plaintext"}},
				"publishDiagnostics": map[string]any{},
				"codeAction": map[string]any{
					"codeActionLiteralSupport": map[string]any{"codeActionKind": map[string]any{"valueSet": codeActionKinds}},
					"isPreferredSupport":       true,
					"disabledSupport":          true,
					"dataSupport":              true,
					"resolveSupport":           map[string]any{"properties": []string{"edit"}},
				},
			},
			"workspace": workspace,
			"window":    window,
		},
	}
	if c.options != nil {
		params["initializationOptions"] = c.options
	}
	return params
}

// codeActionKinds are the kinds e lists in its menu; servers leave out
// actions of other kinds.
var codeActionKinds = []string{"", "quickfix", "refactor", "refactor.extract", "refactor.inline",
	"refactor.rewrite", "source", "source.organizeImports", "source.fixAll"}

// readServerCapabilities records which of e's requests the server answers.
// A provider is either true or an options object.
func (c *Client) readServerCapabilities(raw json.RawMessage) {
	var result struct {
		Capabilities struct {
			HoverProvider          json.RawMessage `json:"hoverProvider"`
			CodeActionProvider     json.RawMessage `json:"codeActionProvider"`
			ExecuteCommandProvider struct {
				Commands []string `json:"commands"`
			} `json:"executeCommandProvider"`
		} `json:"capabilities"`
	}
	if err := json.Unmarshal(raw, &result); err != nil {
		slog.Debug("decode language-server capabilities", "command", c.command, "err", err)
		return
	}
	provided := func(raw json.RawMessage) bool {
		return len(raw) > 0 && string(raw) != "false" && string(raw) != "null"
	}
	commands := result.Capabilities.ExecuteCommandProvider.Commands
	c.commandNames.Store(&commands)
	c.hoverProvider.Store(provided(result.Capabilities.HoverProvider))
	c.codeActionProvider.Store(provided(result.Capabilities.CodeActionProvider))
	var options struct {
		ResolveProvider bool `json:"resolveProvider"`
	}
	if raw := result.Capabilities.CodeActionProvider; len(raw) > 0 && raw[0] == '{' && json.Unmarshal(raw, &options) == nil {
		c.resolveProvider.Store(options.ResolveProvider)
	}
}

// HasHover reports whether the server answers hover requests.
func (c *Client) HasHover() bool { return c.hoverProvider.Load() }

// HasCodeActions reports whether the server answers code-action requests.
func (c *Client) HasCodeActions() bool { return c.codeActionProvider.Load() }

// RunsCommand reports whether the server listed name among the commands it
// executes.
func (c *Client) RunsCommand(name string) bool {
	commands := c.commandNames.Load()
	return commands != nil && slices.Contains(*commands, name)
}

func (c *Client) launch(ctx context.Context) (io.Reader, io.Reader, error) {
	c.stateMu.Lock()
	defer c.stateMu.Unlock()
	if c.closed {
		return nil, nil, fmt.Errorf("language-server client is closed")
	}
	if c.cmd != nil {
		return nil, nil, fmt.Errorf("language server already started")
	}
	cmd := exec.CommandContext(ctx, c.command, c.args...)
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open language-server stdout: %w", err)
	}
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open language-server stdin: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, nil, fmt.Errorf("open language-server stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return nil, nil, fmt.Errorf("start language server %s: %w", c.command, err)
	}
	c.cmd = cmd
	c.stdin = stdin
	c.queueMu.Lock()
	c.running = true
	c.queueMu.Unlock()
	return stdout, stderr, nil
}

// Close stops the language server in the background and returns immediately.
// It is safe to call any number of times, concurrently, and before or during
// Start. The first call marks the client closed so a later Start fails. If the
// process is running, a goroutine sends shutdown (2 s timeout) and exit, waits
// up to 2 s for the process to exit, kills it otherwise, and reaps it.
// Stopped is closed when that is done.
func (c *Client) Close() {
	c.closeOnce.Do(func() {
		c.stateMu.Lock()
		c.closed = true
		cmd := c.cmd
		c.stateMu.Unlock()
		if cmd == nil {
			close(c.stopped)
			return
		}
		go func() {
			c.stop(cmd)
			close(c.stopped)
		}()
	})
}

// Stopped is closed once Close has stopped and reaped the server.
func (c *Client) Stopped() <-chan struct{} { return c.stopped }

func (c *Client) stop(cmd *exec.Cmd) {
	select {
	case <-c.done:
	default:
		ctx, cancel := context.WithTimeout(context.Background(), c.timeouts.shutdown)
		var ignored json.RawMessage
		if err := c.call(ctx, "shutdown", nil, &ignored); err != nil {
			slog.Debug("shut down language server", "command", c.command, "err", err)
		}
		cancel()
		if err := c.notify("exit", nil); err != nil {
			slog.Debug("notify language-server exit", "command", c.command, "err", err)
		}
	}
	select {
	case <-c.done:
	case <-time.After(c.timeouts.exit):
		if err := cmd.Process.Kill(); err != nil {
			slog.Debug("kill language server", "command", c.command, "err", err)
		}
	}
	c.reap(cmd)
}

// reap waits for the subprocess exactly once, whichever of readLoop and stop
// gets there first.
func (c *Client) reap(cmd *exec.Cmd) {
	c.waitOnce.Do(func() {
		if err := cmd.Wait(); err != nil {
			slog.Debug("language server exited", "command", c.command, "err", err)
		}
		close(c.exited)
	})
}

// Open notifies the server of an opened document.
func (c *Client) Open(uri, language string, version int, text string) error {
	return c.notify("textDocument/didOpen", map[string]any{"textDocument": map[string]any{
		"uri": uri, "languageId": language, "version": version, "text": text,
	}})
}

// Change notifies the server of incremental document changes.
func (c *Client) Change(uri string, version int, changes []Change) error {
	return c.notify("textDocument/didChange", map[string]any{
		"textDocument":   map[string]any{"uri": uri, "version": version},
		"contentChanges": changes,
	})
}

// Save notifies the server that a document was saved.
func (c *Client) Save(uri string) error {
	return c.notify("textDocument/didSave", map[string]any{"textDocument": map[string]any{"uri": uri}})
}

// CloseDocument notifies the server that a document closed.
func (c *Client) CloseDocument(uri string) error {
	return c.notify("textDocument/didClose", map[string]any{"textDocument": map[string]any{"uri": uri}})
}

// Completions requests semantic completion at position. Items come back with
// preselected items first, then ordered by sortText (label when absent).
func (c *Client) Completions(ctx context.Context, uri string, position Position) ([]Completion, error) {
	var raw json.RawMessage
	if err := c.call(ctx, "textDocument/completion", map[string]any{
		"textDocument": map[string]any{"uri": uri}, "position": position,
	}, &raw); err != nil {
		return nil, err
	}
	return decodeCompletions(raw)
}

func decodeCompletions(raw json.RawMessage) ([]Completion, error) {
	var wire []struct {
		Label      string `json:"label"`
		Detail     string `json:"detail"`
		InsertText string `json:"insertText"`
		SortText   string `json:"sortText"`
		FilterText string `json:"filterText"`
		Preselect  bool   `json:"preselect"`
		TextEdit   *struct {
			Range   Range  `json:"range"`
			NewText string `json:"newText"`
		} `json:"textEdit"`
	}
	if len(raw) > 0 && raw[0] == '{' {
		var list struct {
			Items json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(raw, &list); err != nil {
			return nil, fmt.Errorf("decode completion list: %w", err)
		}
		raw = list.Items
	}
	if string(raw) == "null" || len(raw) == 0 {
		return nil, nil
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("decode completions: %w", err)
	}
	out := make([]Completion, 0, len(wire))
	for _, item := range wire {
		insert := item.InsertText
		if insert == "" {
			insert = item.Label
		}
		out = append(out, Completion{
			Label: item.Label, Detail: item.Detail, InsertText: insert,
			SortText: item.SortText, FilterText: item.FilterText, Preselect: item.Preselect,
			TextEdit: item.TextEdit,
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Preselect != out[j].Preselect {
			return out[i].Preselect
		}
		return sortKey(out[i]) < sortKey(out[j])
	})
	return out, nil
}

func sortKey(item Completion) string {
	if item.SortText != "" {
		return item.SortText
	}
	return item.Label
}

func (c *Client) call(ctx context.Context, method string, params any, out any) error {
	id := c.nextID.Add(1)
	ch := make(chan response, 1)
	c.pendMu.Lock()
	c.pending[id] = ch
	c.pendMu.Unlock()
	defer func() {
		c.pendMu.Lock()
		delete(c.pending, id)
		c.pendMu.Unlock()
	}()
	if err := c.write(ctx, message(id, method, params)); err != nil {
		return err
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("language server exited")
	case resp := <-ch:
		if resp.Error != nil {
			return fmt.Errorf("language server error %d: %s", resp.Error.Code, resp.Error.Message)
		}
		if out != nil {
			if raw, ok := out.(*json.RawMessage); ok {
				*raw = append((*raw)[:0], resp.Result...)
				return nil
			}
			if err := json.Unmarshal(resp.Result, out); err != nil {
				return fmt.Errorf("decode %s response: %w", method, err)
			}
		}
		return nil
	}
}

// message builds a JSON-RPC request (id > 0) or notification, leaving out
// params when there are none.
func message(id int64, method string, params any) map[string]any {
	msg := map[string]any{"jsonrpc": "2.0", "method": method}
	if id > 0 {
		msg["id"] = id
	}
	if params != nil {
		msg["params"] = params
	}
	return msg
}

// notify queues a notification. It never blocks on the server pipe and never
// drops a message while the server is running.
func (c *Client) notify(method string, params any) error {
	select {
	case <-c.done:
		return fmt.Errorf("language server exited")
	default:
	}
	return c.enqueue(outbound{message: message(0, method, params)})
}

func (c *Client) enqueue(item outbound) error {
	c.queueMu.Lock()
	if !c.running {
		c.queueMu.Unlock()
		return fmt.Errorf("language server is not running")
	}
	c.queue = append(c.queue, item)
	c.queueMu.Unlock()
	select {
	case c.queueSignal <- struct{}{}:
	default:
	}
	return nil
}

func (c *Client) write(ctx context.Context, message any) error {
	select {
	case <-c.done:
		return fmt.Errorf("language server exited")
	default:
	}
	result := make(chan error, 1)
	if err := c.enqueue(outbound{message: message, result: result}); err != nil {
		return err
	}
	select {
	case err := <-result:
		return err
	case <-ctx.Done():
		return ctx.Err()
	case <-c.done:
		return fmt.Errorf("language server exited")
	}
}

func (c *Client) writeLoop() {
	for {
		c.queueMu.Lock()
		batch := c.queue
		c.queue = nil
		c.queueMu.Unlock()
		if len(batch) == 0 {
			select {
			case <-c.done:
				return
			case <-c.queueSignal:
				continue
			}
		}
		for _, request := range batch {
			err := c.writeDirect(request.message)
			if request.result != nil {
				request.result <- err
			} else if err != nil {
				slog.Debug("write language-server notification", "command", c.command, "err", err)
			}
		}
	}
}

func (c *Client) writeDirect(message any) error {
	body, err := json.Marshal(message)
	if err != nil {
		return fmt.Errorf("encode language-server message: %w", err)
	}
	if c.stdin == nil {
		return fmt.Errorf("language server is not running")
	}
	if _, err := fmt.Fprintf(c.stdin, "Content-Length: %d\r\n\r\n", len(body)); err != nil {
		return fmt.Errorf("write language-server header: %w", err)
	}
	if _, err := c.stdin.Write(body); err != nil {
		return fmt.Errorf("write language-server body: %w", err)
	}
	return nil
}

func (c *Client) readLoop(reader io.Reader) {
	defer func() {
		close(c.done)
		c.stateMu.Lock()
		cmd := c.cmd
		c.stateMu.Unlock()
		if cmd != nil {
			c.reap(cmd)
		}
	}()
	buffered := bufio.NewReader(reader)
	for {
		body, err := readFrame(buffered)
		if err != nil {
			if err != io.EOF {
				slog.Debug("language server read stopped", "command", c.command, "err", err)
			}
			return
		}
		c.handle(body)
	}
}

func (c *Client) handle(body []byte) {
	var message response
	if err := json.Unmarshal(body, &message); err != nil {
		slog.Debug("decode language-server message", "err", err)
		return
	}
	hasID := len(message.ID) > 0 && string(message.ID) != "null"
	switch {
	case message.Method != "" && hasID:
		c.answerServerRequest(message)
	case hasID:
		id, err := strconv.ParseInt(strings.Trim(string(message.ID), "\""), 10, 64)
		if err != nil {
			return
		}
		c.pendMu.Lock()
		ch := c.pending[id]
		c.pendMu.Unlock()
		if ch != nil {
			select {
			case ch <- message:
			default:
			}
		}
	case message.Method == "textDocument/publishDiagnostics" && c.handler.Diagnostics != nil:
		var params struct {
			URI         string       `json:"uri"`
			Diagnostics []Diagnostic `json:"diagnostics"`
		}
		if err := json.Unmarshal(message.Params, &params); err == nil {
			c.handler.Diagnostics(params.URI, params.Diagnostics)
		}
	case message.Method == "window/showMessage" && c.handler.ShowMessage != nil:
		// The text can be a value the person asked to reveal: never log it.
		var params struct {
			Type    MessageType `json:"type"`
			Message string      `json:"message"`
		}
		if err := json.Unmarshal(message.Params, &params); err == nil {
			c.handler.ShowMessage(Message{Type: params.Type, Text: params.Message, DuringCommand: c.commands.Load() > 0})
		}
	}
}

// answerServerRequest replies to a server-to-client request. Servers such as
// gopls block until these requests are answered.
func (c *Client) answerServerRequest(request response) {
	switch {
	case request.Method == "workspace/applyEdit" && c.handler.ApplyEdit != nil:
		c.applyEdit(request)
		return
	case request.Method == "window/showDocument" && c.handler.ShowDocument != nil:
		c.showDocument(request)
		return
	}
	reply := map[string]any{"jsonrpc": "2.0", "id": request.ID}
	switch request.Method {
	case "workspace/configuration":
		var params struct {
			Items []json.RawMessage `json:"items"`
		}
		if err := json.Unmarshal(request.Params, &params); err != nil {
			slog.Debug("decode workspace/configuration", "err", err)
		}
		reply["result"] = make([]any, len(params.Items))
	case "client/registerCapability", "client/unregisterCapability",
		"window/workDoneProgress/create", "window/showMessageRequest":
		reply["result"] = nil
	default:
		reply["error"] = map[string]any{"code": -32601, "message": "method not found"}
	}
	if err := c.enqueue(outbound{message: reply}); err != nil {
		slog.Debug("answer language-server request", "method", request.Method, "err", err)
	}
}

// applyEdit hands a workspace/applyEdit request to the handler and replies
// with its answer.
func (c *Client) applyEdit(request response) {
	var params struct {
		Edit WorkspaceEdit `json:"edit"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil {
		c.reply(request.ID, map[string]any{"applied": false, "failureReason": "e could not read the edit"})
		return
	}
	var once sync.Once
	c.handler.ApplyEdit(params.Edit, func(applied bool, reason string) {
		once.Do(func() {
			result := map[string]any{"applied": applied}
			if !applied && reason != "" {
				result["failureReason"] = reason
			}
			c.reply(request.ID, result)
		})
	})
}

// showDocument hands a window/showDocument request for a file to the
// handler. e opens no external programs, so it declines other documents.
func (c *Client) showDocument(request response) {
	var params struct {
		URI       string `json:"uri"`
		External  bool   `json:"external"`
		TakeFocus bool   `json:"takeFocus"`
	}
	if err := json.Unmarshal(request.Params, &params); err != nil || params.External || !strings.HasPrefix(params.URI, "file:") {
		c.reply(request.ID, map[string]any{"success": false})
		return
	}
	var once sync.Once
	c.handler.ShowDocument(params.URI, params.TakeFocus, func(success bool) {
		once.Do(func() { c.reply(request.ID, map[string]any{"success": success}) })
	})
}

func (c *Client) reply(id json.RawMessage, result any) {
	if err := c.enqueue(outbound{message: map[string]any{"jsonrpc": "2.0", "id": id, "result": result}}); err != nil {
		slog.Debug("reply to language-server request", "command", c.command, "err", err)
	}
}

func (c *Client) logStderr(reader io.Reader) {
	scanner := bufio.NewScanner(reader)
	for scanner.Scan() {
		slog.Debug("language server", "command", c.command, "message", scanner.Text())
	}
	if err := scanner.Err(); err != nil {
		slog.Debug("read language-server stderr", "command", c.command, "err", err)
	}
}

func readFrame(reader *bufio.Reader) ([]byte, error) {
	length := -1
	for {
		line, err := reader.ReadString('\n')
		if err != nil {
			return nil, err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			break
		}
		name, value, ok := strings.Cut(line, ":")
		if ok && strings.EqualFold(strings.TrimSpace(name), "Content-Length") {
			length, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil || length < 0 {
				return nil, fmt.Errorf("invalid Content-Length %q", value)
			}
		}
	}
	if length < 0 {
		return nil, fmt.Errorf("language-server frame has no Content-Length")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(reader, body); err != nil {
		return nil, fmt.Errorf("read language-server frame: %w", err)
	}
	return body, nil
}

// FileURI converts a local path to the URI form required by LSP.
func FileURI(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	return (&url.URL{Scheme: "file", Path: filepath.ToSlash(abs)}).String()
}

func osProcessID() int { return os.Getpid() }
