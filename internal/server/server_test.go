package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
	"github.com/cristianradulescu/php-diagls/internal/formatting"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

// ---- test doubles -----------------------------------------------------------

type notification struct {
	method string
	params interface{}
}

// fakeConn records every notification the server sends to the client.
type fakeConn struct {
	mu   sync.Mutex
	sent []notification
	wake chan struct{}
}

func newFakeConn() *fakeConn {
	return &fakeConn{wake: make(chan struct{}, 64)}
}

func (c *fakeConn) Notify(_ context.Context, method string, params interface{}) error {
	c.mu.Lock()
	c.sent = append(c.sent, notification{method: method, params: params})
	c.mu.Unlock()
	select {
	case c.wake <- struct{}{}:
	default:
	}
	return nil
}

func (c *fakeConn) notifications(method string) []notification {
	c.mu.Lock()
	defer c.mu.Unlock()
	var out []notification
	for _, n := range c.sent {
		if n.method == method {
			out = append(out, n)
		}
	}
	return out
}

// waitFor polls until cond holds or the deadline passes.
func (c *fakeConn) waitFor(t *testing.T, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.After(timeout)
	for {
		if cond() {
			return
		}
		select {
		case <-c.wake:
		case <-time.After(10 * time.Millisecond):
		case <-deadline:
			t.Fatalf("condition not met within %v", timeout)
		}
	}
}

func (c *fakeConn) published(uri protocol.DocumentURI) []protocol.PublishDiagnosticsParams {
	var out []protocol.PublishDiagnosticsParams
	for _, n := range c.notifications(protocol.MethodTextDocumentPublishDiagnostics) {
		p := n.params.(protocol.PublishDiagnosticsParams)
		if p.URI == uri {
			out = append(out, p)
		}
	}
	return out
}

func (c *fakeConn) messages() []string {
	var out []string
	for _, n := range c.notifications(protocol.MethodWindowShowMessage) {
		out = append(out, n.params.(*protocol.ShowMessageParams).Message)
	}
	return out
}

// fakeProvider is a scriptable DiagnosticsProvider.
type fakeProvider struct {
	id      string
	analyze func(ctx context.Context, file diagnostics.File) ([]protocol.Diagnostic, error)
}

func (p *fakeProvider) Id() string   { return p.id }
func (p *fakeProvider) Name() string { return p.id }
func (p *fakeProvider) Analyze(ctx context.Context, file diagnostics.File) ([]protocol.Diagnostic, error) {
	return p.analyze(ctx, file)
}

// fakeFormatter is a scriptable FormattingProvider.
type fakeFormatter struct {
	format func(ctx context.Context, file diagnostics.File, content string) (string, error)
}

func (f *fakeFormatter) Id() string   { return "fake" }
func (f *fakeFormatter) Name() string { return "fake" }
func (f *fakeFormatter) Format(ctx context.Context, file diagnostics.File, content string) (string, error) {
	return f.format(ctx, file, content)
}

// reply captures a single jsonrpc2 reply.
type reply struct {
	mu     sync.Mutex
	calls  int
	result interface{}
	err    error
	done   chan struct{}
}

func newReply() *reply { return &reply{done: make(chan struct{}, 1)} }

func (r *reply) fn(_ context.Context, result interface{}, err error) error {
	r.mu.Lock()
	r.calls++
	r.result, r.err = result, err
	r.mu.Unlock()
	select {
	case r.done <- struct{}{}:
	default:
	}
	return nil
}

func (r *reply) wait(t *testing.T) {
	t.Helper()
	select {
	case <-r.done:
	case <-time.After(5 * time.Second):
		t.Fatal("no reply within 5s")
	}
}

func diag(line uint32, msg string) protocol.Diagnostic {
	return protocol.Diagnostic{
		Range:   protocol.Range{Start: protocol.Position{Line: line}, End: protocol.Position{Line: line}},
		Message: msg,
	}
}

// newTestServer returns a server with providers already "loaded" (so no
// docker validation happens) and the given diagnostics providers installed.
// Its project root is the filesystem root, so every absolute test path is
// inside the project; tests about the root set serverConfig.ProjectRoot.
func newTestServer(t *testing.T, providers ...diagnostics.DiagnosticsProvider) (*Server, *fakeConn) {
	t.Helper()
	conn := newFakeConn()
	s := New(conn)
	s.serverConfig.ProjectRoot = string(filepath.Separator)
	s.exit = func(code int) { t.Fatalf("unexpected exit(%d)", code) }
	if providers == nil {
		providers = []diagnostics.DiagnosticsProvider{}
	}
	s.diagnosticsProviders = providers
	s.formattingProviders = []formatting.FormattingProvider{}
	return s, conn
}

func call(t *testing.T, s *Server, method string, params interface{}, r *reply) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	req, err := jsonrpc2.NewCall(jsonrpc2.NewNumberID(1), method, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	var replier jsonrpc2.Replier
	if r != nil {
		replier = r.fn
	} else {
		replier = func(context.Context, interface{}, error) error { return nil }
	}
	if err := s.Handle(context.Background(), replier, req); err != nil {
		t.Fatalf("Handle(%s) returned error: %v", method, err)
	}
}

func notify(t *testing.T, s *Server, method string, params interface{}) {
	t.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		t.Fatal(err)
	}
	req, err := jsonrpc2.NewNotification(method, json.RawMessage(raw))
	if err != nil {
		t.Fatal(err)
	}
	if err := s.Handle(context.Background(), func(context.Context, interface{}, error) error { return nil }, req); err != nil {
		t.Fatalf("Handle(%s) returned error: %v", method, err)
	}
}

func fileURI(dir, name string) protocol.DocumentURI {
	return protocol.DocumentURI("file://" + filepath.Join(dir, name))
}

// ---- capabilities ------------------------------------------------------------

func TestServerCapabilities(t *testing.T) {
	caps := serverCapabilities()
	if !caps.DocumentFormattingProvider.(bool) {
		t.Error("formatting should be advertised")
	}
	sync := caps.TextDocumentSync.(*protocol.TextDocumentSyncOptions)
	if sync.Change != protocol.TextDocumentSyncKindFull || !sync.OpenClose || sync.Save == nil {
		t.Errorf("unexpected sync options: %+v", sync)
	}
	cmds := caps.ExecuteCommandProvider.Commands
	if len(cmds) != 2 || cmds[0] != "php-diagls/showConfig" || cmds[1] != "php-diagls/refresh" {
		t.Errorf("unexpected commands: %v", cmds)
	}
	if info := serverInfo(); info.Name != config.Name || info.Version != config.Version {
		t.Errorf("unexpected server info: %+v", info)
	}
}

// ---- initialize -----------------------------------------------------------------

func writeConfig(t *testing.T, dir string) {
	t.Helper()
	cfg := `{"diagnosticsProviders":{"phplint":{"enabled":false,"container":"c","path":"/usr/bin/php"}}}`
	if err := os.WriteFile(filepath.Join(dir, config.ConfigFileName), []byte(cfg), 0o644); err != nil {
		t.Fatal(err)
	}
}

func TestInitialize_LoadsConfigFromWorkspaceFolder(t *testing.T) {
	dir := t.TempDir()
	writeConfig(t, dir)
	conn := newFakeConn()
	s := New(conn)
	s.exit = func(code int) { t.Fatalf("unexpected exit(%d)", code) }

	r := newReply()
	call(t, s, protocol.MethodInitialize, protocol.InitializeParams{
		WorkspaceFolders: []protocol.WorkspaceFolder{{URI: "file://" + dir}},
	}, r)

	if r.calls != 1 || r.err != nil {
		t.Fatalf("expected one successful reply, got calls=%d err=%v", r.calls, r.err)
	}
	if _, ok := r.result.(protocol.InitializeResult); !ok {
		t.Fatalf("unexpected result type %T", r.result)
	}
	if !s.serverConfig.IsInitialized() {
		t.Error("config should be initialized")
	}
	if s.serverConfig.ProjectRoot != dir {
		t.Errorf("project root = %q, want the workspace folder %q", s.serverConfig.ProjectRoot, dir)
	}
	if len(s.diagnosticsProviders) != 0 {
		t.Errorf("disabled provider should not be loaded, got %d", len(s.diagnosticsProviders))
	}
}

func TestInitialize_DecodesPercentEncodedRoot(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "my project")
	if err := os.Mkdir(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	writeConfig(t, dir)
	s := New(newFakeConn())
	s.exit = func(code int) { t.Fatalf("unexpected exit(%d): root with a space was not decoded", code) }

	call(t, s, protocol.MethodInitialize, protocol.InitializeParams{
		RootURI: protocol.DocumentURI("file://" + strings.ReplaceAll(dir, " ", "%20")),
	}, newReply())

	if !s.serverConfig.IsInitialized() {
		t.Error("config should be initialized")
	}
}

// initializeWithoutConfig runs initialize for dir, which holds no usable
// config, and checks the server answered it successfully with no
// capabilities and without exiting.
func initializeWithoutConfig(t *testing.T, dir string) (*Server, *fakeConn) {
	t.Helper()
	conn := newFakeConn()
	s := New(conn)
	s.exit = func(code int) { t.Fatalf("unexpected exit(%d) during initialize", code) }

	r := newReply()
	call(t, s, protocol.MethodInitialize, protocol.InitializeParams{RootURI: protocol.DocumentURI("file://" + dir)}, r)

	if r.calls != 1 || r.err != nil {
		t.Fatalf("initialize must still be answered successfully, got calls=%d err=%v", r.calls, r.err)
	}
	result, ok := r.result.(protocol.InitializeResult)
	if !ok {
		t.Fatalf("unexpected result type %T", r.result)
	}
	caps, err := json.Marshal(result.Capabilities)
	if err != nil {
		t.Fatal(err)
	}
	if string(caps) != "{}" {
		t.Errorf("an inert server must advertise no capabilities, got %s", caps)
	}
	if result.ServerInfo == nil || result.ServerInfo.Name != config.Name {
		t.Errorf("unexpected server info: %+v", result.ServerInfo)
	}
	if s.serverConfig.IsInitialized() {
		t.Error("config must stay uninitialized")
	}
	return s, conn
}

// Without a usable config the server stays alive with no capabilities. A
// missing file is silent; a broken one is reported once, on initialized
// (not during initialize, where some clients drop notifications).
func TestInitialize_WithoutUsableConfigStaysInert(t *testing.T) {
	tests := []struct {
		name string
		// config is written to .php-diagls.json; nil writes nothing.
		config *string
		// wantMessage are substrings of the one expected window message;
		// nil means no message at all.
		wantMessage []string
	}{
		{name: "missing config file"},
		{
			name:        "invalid JSON",
			config:      ptr(`{"diagnosticsProviders": {},}`),
			wantMessage: []string{"failed to parse config file", "invalid character", "restart the language server"},
		},
		{
			name:        "missing diagnosticsProviders key",
			config:      ptr(`{"otherConfig": "value"}`),
			wantMessage: []string{"missing key diagnosticsProviders", "restart the language server"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			dir := t.TempDir()
			configPath := filepath.Join(dir, config.ConfigFileName)
			if tt.config != nil {
				if err := os.WriteFile(configPath, []byte(*tt.config), 0o644); err != nil {
					t.Fatal(err)
				}
			}

			s, conn := initializeWithoutConfig(t, dir)
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("nothing may be sent before the initialize result is processed, got %v", msgs)
			}
			notify(t, s, protocol.MethodInitialized, protocol.InitializedParams{})
			// A repeated initialized must not repeat the message.
			notify(t, s, protocol.MethodInitialized, protocol.InitializedParams{})

			msgs := conn.notifications(protocol.MethodWindowShowMessage)
			if tt.wantMessage == nil {
				if len(msgs) != 0 {
					t.Errorf("a missing config must not message the user, got %v", conn.messages())
				}
				return
			}
			if len(msgs) != 1 {
				t.Fatalf("expected exactly one window message, got %v", conn.messages())
			}
			params := msgs[0].params.(*protocol.ShowMessageParams)
			if params.Type != protocol.MessageTypeError {
				t.Errorf("message type = %v, want error", params.Type)
			}
			for _, want := range append([]string{configPath}, tt.wantMessage...) {
				if !strings.Contains(params.Message, want) {
					t.Errorf("message %q should contain %q", params.Message, want)
				}
			}
		})
	}
}

func ptr[T any](v T) *T { return &v }

// Providers without a container run on the host only with AllowLocal; without
// it none of their commands may run, not even the binary check.
func TestInitialize_LocalProvidersNeedAllowLocal(t *testing.T) {
	const localLint = `"phplint": {"enabled": true, "path": "tool"}`
	const localFixer = `"phpcsfixer": {"enabled": true, "path": "vendor/bin/fixer", "format": {"enabled": true}}`

	tests := []struct {
		name           string
		allowLocal     bool
		providers      string
		wantProviders  int
		wantFormatters int
		// wantMessage are substrings of the one expected window message;
		// nil means no message at all.
		wantMessage []string
	}{
		{name: "allowed", allowLocal: true, providers: localLint + "," + localFixer, wantProviders: 2, wantFormatters: 1},
		{
			name:        "not allowed",
			providers:   localLint + "," + localFixer,
			wantMessage: []string{"phpcsfixer, phplint", "--allow-local", config.ConfigFileName},
		},
		{name: "not allowed but disabled", providers: `"phplint": {"enabled": false, "path": "tool"}`},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Resolved, since the scripts report their working directory.
			dir, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			if err := os.MkdirAll(filepath.Join(dir, "vendor/bin"), 0o755); err != nil {
				t.Fatal(err)
			}
			for _, tool := range []string{"tool", "vendor/bin/fixer"} {
				if err := os.WriteFile(filepath.Join(dir, tool), []byte("#!/bin/sh\npwd > ran\n"), 0o755); err != nil {
					t.Fatal(err)
				}
			}
			if err := os.WriteFile(filepath.Join(dir, config.ConfigFileName), []byte(`{"diagnosticsProviders": {`+tt.providers+`}}`), 0o644); err != nil {
				t.Fatal(err)
			}

			conn := newFakeConn()
			s := New(conn)
			s.exit = func(code int) { t.Fatalf("unexpected exit(%d)", code) }
			s.AllowLocal = tt.allowLocal
			call(t, s, protocol.MethodInitialize, protocol.InitializeParams{RootURI: fileURI(dir, "")}, newReply())
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("nothing may be sent before the initialize result is processed, got %v", msgs)
			}
			notify(t, s, protocol.MethodInitialized, protocol.InitializedParams{})

			if len(s.diagnosticsProviders) != tt.wantProviders {
				t.Errorf("got %d diagnostics providers, want %d", len(s.diagnosticsProviders), tt.wantProviders)
			}
			if len(s.formattingProviders) != tt.wantFormatters {
				t.Errorf("got %d formatting providers, want %d", len(s.formattingProviders), tt.wantFormatters)
			}

			file := filepath.Join(dir, "a.php")
			if err := os.WriteFile(file, []byte("<?php\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			s.collectDiagnostics(t.Context(), file)
			call(t, s, protocol.MethodTextDocumentFormatting, protocol.DocumentFormattingParams{
				TextDocument: protocol.TextDocumentIdentifier{URI: fileURI(dir, "a.php")},
			}, newReply())
			ran, _ := os.ReadFile(filepath.Join(dir, "ran"))
			if want := map[bool]string{true: dir}[tt.allowLocal]; strings.TrimSpace(string(ran)) != want {
				t.Errorf("tools ran in %q, want %q", ran, want)
			}

			if tt.allowLocal {
				return
			}
			msgs := conn.notifications(protocol.MethodWindowShowMessage)
			if tt.wantMessage == nil {
				if len(msgs) != 0 {
					t.Errorf("expected no message, got %v", conn.messages())
				}
				return
			}
			if len(msgs) != 1 {
				t.Fatalf("expected exactly one window message, got %v", conn.messages())
			}
			for _, want := range tt.wantMessage {
				if message := msgs[0].params.(*protocol.ShowMessageParams).Message; !strings.Contains(message, want) {
					t.Errorf("message %q should contain %q", message, want)
				}
			}
		})
	}
}

// An inert server must do nothing for whatever a client still sends it: no
// analysis or formatting (providers installed after initialize are never
// called), no publish, no message, and shutdown/exit still work.
func TestInert_HandlersDoNothing(t *testing.T) {
	dir := t.TempDir()
	s, conn := initializeWithoutConfig(t, dir)
	notify(t, s, protocol.MethodInitialized, protocol.InitializedParams{})

	var calls atomic.Int32
	s.diagnosticsProviders = []diagnostics.DiagnosticsProvider{&fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		calls.Add(1)
		return []protocol.Diagnostic{diag(0, "x")}, nil
	}}}
	s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
		calls.Add(1)
		return content + "changed", nil
	}}}

	uri := fileURI(dir, "a.php")
	notify(t, s, protocol.MethodTextDocumentDidOpen, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"},
	})
	notify(t, s, protocol.MethodTextDocumentDidChange, protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{{Text: "<?php\n$a = 1;\n"}},
	})
	notify(t, s, protocol.MethodTextDocumentDidSave, protocol.DidSaveTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})
	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{Changes: []*protocol.FileEvent{
		{URI: uri, Type: protocol.FileChangeTypeChanged},
		{URI: fileURI(dir, "b.php"), Type: protocol.FileChangeTypeDeleted},
	}})
	notify(t, s, protocol.MethodTextDocumentDidClose, protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}})

	tests := []struct {
		name    string
		method  string
		params  interface{}
		wantErr bool
		check   func(t *testing.T, result interface{})
	}{
		{name: "formatting", method: protocol.MethodTextDocumentFormatting, params: formatParams(uri), check: func(t *testing.T, result interface{}) {
			if edits, ok := result.([]protocol.TextEdit); !ok || len(edits) != 0 {
				t.Errorf("expected no edits, got %#v", result)
			}
		}},
		{name: "showConfig", method: protocol.MethodWorkspaceExecuteCommand, params: protocol.ExecuteCommandParams{Command: "php-diagls/showConfig"}, wantErr: true},
		{name: "repeated initialize", method: protocol.MethodInitialize, params: protocol.InitializeParams{RootURI: protocol.DocumentURI("file://" + dir)}, check: func(t *testing.T, result interface{}) {
			if r, ok := result.(protocol.InitializeResult); !ok || r.Capabilities.TextDocumentSync != nil {
				t.Errorf("expected the inert result again, got %#v", result)
			}
		}},
		{name: "hover", method: protocol.MethodTextDocumentHover, params: protocol.HoverParams{}, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := newReply()
			call(t, s, tt.method, tt.params, r)
			r.wait(t)
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.calls != 1 || (r.err != nil) != tt.wantErr {
				t.Fatalf("calls=%d err=%v, wantErr=%v", r.calls, r.err, tt.wantErr)
			}
			if tt.check != nil {
				tt.check(t, r.result)
			}
		})
	}

	// Scheduling is synchronous, so no timer or generation means nothing will run.
	s.diagMu.Lock()
	pending := len(s.diagTimers) + len(s.diagGen) + len(s.diagCancel)
	s.diagMu.Unlock()
	if pending != 0 {
		t.Errorf("no diagnostics may be scheduled, got %d bookkeeping entries", pending)
	}
	time.Sleep(diagnosticsDebounceInterval + 100*time.Millisecond)
	if n := calls.Load(); n != 0 {
		t.Errorf("no provider may run, got %d calls", n)
	}
	conn.mu.Lock()
	sent := conn.sent
	conn.mu.Unlock()
	if len(sent) != 0 {
		t.Errorf("an inert server must send nothing, got %+v", sent)
	}

	exited := -1
	s.exit = func(code int) { exited = code }
	call(t, s, protocol.MethodShutdown, nil, newReply())
	notify(t, s, protocol.MethodExit, nil)
	if exited != 0 {
		t.Errorf("expected exit(0) after shutdown, got %d", exited)
	}
}

// ---- document lifecycle -------------------------------------------------------

func TestDidOpen_CachesContentAndPublishesDiagnostics(t *testing.T) {
	dir := t.TempDir()
	uri := fileURI(dir, "a.php")
	var mu sync.Mutex
	var seenPath string
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(_ context.Context, file diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		seenPath = file.Path
		mu.Unlock()
		return []protocol.Diagnostic{diag(3, "boom")}, nil
	}})

	notify(t, s, protocol.MethodTextDocumentDidOpen, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"},
	})

	if content, ok := s.getDocumentContent(uri); !ok || content != "<?php\n" {
		t.Errorf("content not cached: %q %v", content, ok)
	}
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 1 })
	got := conn.published(uri)[0]
	if len(got.Diagnostics) != 1 || got.Diagnostics[0].Message != "boom" {
		t.Errorf("unexpected diagnostics: %+v", got.Diagnostics)
	}
	mu.Lock()
	defer mu.Unlock()
	if seenPath != filepath.Join(dir, "a.php") {
		t.Errorf("provider got path %q", seenPath)
	}
}

func TestScheduleDiagnostics_DebouncesToSingleRun(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	var mu sync.Mutex
	runs := 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		runs++
		mu.Unlock()
		return nil, nil
	}})

	for i := 0; i < 5; i++ {
		s.scheduleDiagnostics(uri)
	}

	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 1 })
	time.Sleep(2 * diagnosticsDebounceInterval)
	mu.Lock()
	defer mu.Unlock()
	if runs != 1 {
		t.Errorf("expected exactly one analysis, got %d", runs)
	}
	if len(conn.published(uri)) != 1 {
		t.Errorf("expected exactly one publish, got %d", len(conn.published(uri)))
	}
}

func TestDidSave_RunsImmediatelyAndSupersedesDebounced(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		return []protocol.Diagnostic{diag(0, "x")}, nil
	}})

	s.scheduleDiagnostics(uri)
	start := time.Now()
	notify(t, s, protocol.MethodTextDocumentDidSave, protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})

	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) >= 1 })
	if time.Since(start) >= diagnosticsDebounceInterval {
		t.Error("save path should not wait for the debounce interval")
	}
	// The pending debounced timer was stopped, so no second publish follows.
	time.Sleep(2 * diagnosticsDebounceInterval)
	if n := len(conn.published(uri)); n != 1 {
		t.Errorf("expected 1 publish, got %d", n)
	}
}

func TestStaleGenerationIsDiscarded(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	release := make(chan struct{})
	var mu sync.Mutex
	calls := 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// First run blocks until the second one has been scheduled.
			select {
			case <-release:
			case <-ctx.Done():
			}
			return []protocol.Diagnostic{diag(0, "stale")}, nil
		}
		return []protocol.Diagnostic{diag(0, "fresh")}, nil
	}})

	s.scheduleDiagnosticsPriority(uri)
	conn.waitFor(t, 3*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return calls == 1 })
	s.scheduleDiagnosticsPriority(uri) // cancels run 1's context, bumps generation
	close(release)

	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) >= 1 })
	time.Sleep(100 * time.Millisecond)
	pubs := conn.published(uri)
	if len(pubs) != 1 || pubs[0].Diagnostics[0].Message != "fresh" {
		t.Errorf("expected only the fresh result, got %+v", pubs)
	}
}

func TestDidClose_ClearsStateAndDiagnostics(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
		<-ctx.Done()
		return []protocol.Diagnostic{diag(0, "late")}, nil
	}})

	s.setDocumentContent(uri, "<?php")
	s.scheduleDiagnosticsPriority(uri)
	s.scheduleDiagnostics(uri)
	notify(t, s, protocol.MethodTextDocumentDidClose, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})

	if _, ok := s.getDocumentContent(uri); ok {
		t.Error("document content should be dropped on close")
	}
	pubs := conn.published(uri)
	if len(pubs) != 1 || len(pubs[0].Diagnostics) != 0 {
		t.Fatalf("expected one empty publish on close, got %+v", pubs)
	}
	time.Sleep(2 * diagnosticsDebounceInterval)
	if n := len(conn.published(uri)); n != 1 {
		t.Errorf("in-flight/pending analyses must not publish after close, got %d publishes", n)
	}
	s.diagMu.Lock()
	_, hasTimer := s.diagTimers[uri]
	_, hasGen := s.diagGen[uri]
	_, hasCancel := s.diagCancel[uri]
	s.diagMu.Unlock()
	if hasTimer || hasGen || hasCancel {
		t.Errorf("per-URI state should be cleaned up: timer=%v gen=%v cancel=%v", hasTimer, hasGen, hasCancel)
	}
}

// A run cancelled by didClose may only return after the document has been
// reopened; it must not publish its (empty or partial) result for the new
// document, even though close dropped the URI's generation entry.
func TestDidClose_ReopenedDocumentIgnoresRunFromBeforeClose(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	started := make(chan struct{})
	release := make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	var mu sync.Mutex
	calls := 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// A docker exec still in flight: it ignores the cancellation
			// until after the reopen, then returns a partial result.
			close(started)
			<-release
			return []protocol.Diagnostic{diag(0, "stale")}, nil
		}
		return []protocol.Diagnostic{diag(0, "fresh")}, nil
	}})
	// One analysis slot: the reopened document's run can only start once the
	// first run has returned (published or discarded), which orders the two
	// without sleeping.
	s.analysisSem = make(chan struct{}, 1)

	open := protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"}}
	notify(t, s, protocol.MethodTextDocumentDidOpen, open)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("first run did not start")
	}
	notify(t, s, protocol.MethodTextDocumentDidClose, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	notify(t, s, protocol.MethodTextDocumentDidOpen, open)
	close(release)

	conn.waitFor(t, 3*time.Second, func() bool {
		pubs := conn.published(uri)
		return len(pubs) > 0 && len(pubs[len(pubs)-1].Diagnostics) > 0 && pubs[len(pubs)-1].Diagnostics[0].Message == "fresh"
	})

	pubs := conn.published(uri)
	var got []string
	for _, p := range pubs {
		msg := ""
		if len(p.Diagnostics) > 0 {
			msg = p.Diagnostics[0].Message
		}
		got = append(got, msg)
	}
	// The empty publish from didClose, then only the reopened document's run.
	if len(got) != 2 || got[0] != "" || got[1] != "fresh" {
		t.Errorf("publishes = %q, want [\"\" \"fresh\"]", got)
	}
}

func TestGenerationsKeepIncreasingAcrossCloseAndReopen(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, _ := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		return nil, nil
	}})
	open := protocol.DidOpenTextDocumentParams{TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"}}
	closeDoc := protocol.DidCloseTextDocumentParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}
	currentGen := func() uint64 {
		s.diagMu.Lock()
		defer s.diagMu.Unlock()
		gen, ok := s.diagGen[uri]
		if !ok {
			t.Fatal("expected a current generation after didOpen")
		}
		return gen
	}

	var gens []uint64
	for i := 0; i < 3; i++ {
		notify(t, s, protocol.MethodTextDocumentDidOpen, open)
		gens = append(gens, currentGen())
		notify(t, s, protocol.MethodTextDocumentDidClose, closeDoc)
		if s.isCurrentGeneration(uri, gens[i]) {
			t.Errorf("generation %d still current after close", gens[i])
		}
	}

	for i := 1; i < len(gens); i++ {
		if gens[i] <= gens[i-1] {
			t.Fatalf("generations must keep increasing across close/reopen, got %v", gens)
		}
	}
	notify(t, s, protocol.MethodTextDocumentDidOpen, open)
	defer notify(t, s, protocol.MethodTextDocumentDidClose, closeDoc)
	for _, old := range gens {
		if s.isCurrentGeneration(uri, old) {
			t.Errorf("generation %d from before a close is current again after reopening (gens %v)", old, gens)
		}
	}
}

func TestDidChange_UpdatesCacheWithoutAnalysis(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		t.Error("didChange must not trigger analysis")
		return nil, nil
	}})

	notify(t, s, protocol.MethodTextDocumentDidChange, protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{{Text: "v1"}, {Text: "v2"}},
	})

	if content, _ := s.getDocumentContent(uri); content != "v2" {
		t.Errorf("expected last change to win, got %q", content)
	}
	time.Sleep(2 * diagnosticsDebounceInterval)
	if len(conn.published(uri)) != 0 {
		t.Error("no diagnostics expected on didChange")
	}
}

func TestDidChangeWatchedFiles(t *testing.T) {
	dir := t.TempDir()
	changed, deleted, other := fileURI(dir, "c.php"), fileURI(dir, "d.php"), fileURI(dir, "x.txt")
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(_ context.Context, file diagnostics.File) ([]protocol.Diagnostic, error) {
		return []protocol.Diagnostic{diag(0, filepath.Base(file.Path))}, nil
	}})

	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{
			{URI: changed, Type: protocol.FileChangeTypeChanged},
			{URI: deleted, Type: protocol.FileChangeTypeDeleted},
			{URI: other, Type: protocol.FileChangeTypeChanged},
		},
	})

	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(changed)) == 1 })
	if len(conn.published(deleted)) != 1 || len(conn.published(deleted)[0].Diagnostics) != 0 {
		t.Error("deleted file should get an empty publish")
	}
	time.Sleep(2 * diagnosticsDebounceInterval)
	if len(conn.published(other)) != 0 {
		t.Error("non-PHP files should be ignored")
	}
}

// pubMessages returns the first diagnostic message of each publish for uri,
// in order ("" for an empty publish).
func pubMessages(conn *fakeConn, uri protocol.DocumentURI) []string {
	var got []string
	for _, p := range conn.published(uri) {
		msg := ""
		if len(p.Diagnostics) > 0 {
			msg = p.Diagnostics[0].Message
		}
		got = append(got, msg)
	}
	return got
}

// A Deleted event cancels a run still waiting out its debounce, and events
// are applied in order, so the last one for a URI wins, within one
// notification as well as across several.
func TestDidChangeWatchedFiles_DeleteCancelsPendingRun(t *testing.T) {
	for _, tc := range []struct {
		name      string
		batches   [][]protocol.FileChangeType
		wantCalls int
		wantPubs  []string
	}{
		{
			name:     "delete after a pending change",
			batches:  [][]protocol.FileChangeType{{protocol.FileChangeTypeChanged}, {protocol.FileChangeTypeDeleted}},
			wantPubs: []string{""},
		},
		{
			name:     "create then delete in one batch",
			batches:  [][]protocol.FileChangeType{{protocol.FileChangeTypeCreated, protocol.FileChangeTypeDeleted}},
			wantPubs: []string{""},
		},
		{
			name:      "delete then create in one batch",
			batches:   [][]protocol.FileChangeType{{protocol.FileChangeTypeDeleted, protocol.FileChangeTypeCreated}},
			wantCalls: 1,
			wantPubs:  []string{"", "x"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := fileURI(t.TempDir(), "w.php")
			var mu sync.Mutex
			calls := 0
			s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
				mu.Lock()
				calls++
				mu.Unlock()
				return []protocol.Diagnostic{diag(0, "x")}, nil
			}})

			for _, batch := range tc.batches {
				var changes []*protocol.FileEvent
				for _, typ := range batch {
					changes = append(changes, &protocol.FileEvent{URI: uri, Type: typ})
				}
				notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{Changes: changes})
			}

			if tc.wantCalls > 0 {
				conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == len(tc.wantPubs) })
			} else {
				// Outlast the debounce a cancelled timer would have fired after.
				time.Sleep(2 * diagnosticsDebounceInterval)
			}
			waitForDiagStateReleased(t, s, conn)

			mu.Lock()
			gotCalls := calls
			mu.Unlock()
			if gotCalls != tc.wantCalls {
				t.Errorf("provider called %d times, want %d", gotCalls, tc.wantCalls)
			}
			if got := pubMessages(conn, uri); fmt.Sprint(got) != fmt.Sprint(tc.wantPubs) {
				t.Errorf("publishes = %q, want %q", got, tc.wantPubs)
			}
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("unexpected window messages: %v", msgs)
			}
		})
	}
}

// A run already in flight when its file is deleted must neither publish
// after the empty list nor report the tools failing on the missing file.
func TestDidChangeWatchedFiles_DeleteDiscardsInFlightRun(t *testing.T) {
	uri := fileURI(t.TempDir(), "w.php")
	started, release := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-release:
		default:
			close(release)
		}
	})
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		// A docker exec that ignores its cancellation until released, then
		// fails because the file is gone.
		close(started)
		<-release
		return []protocol.Diagnostic{diag(0, "late")}, errors.New("Could not open input file")
	}})

	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{{URI: uri, Type: protocol.FileChangeTypeChanged}},
	})
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("run did not start")
	}
	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{{URI: uri, Type: protocol.FileChangeTypeDeleted}},
	})
	close(release)

	// The run releases its analysis slot only after its cleanup, so once no
	// slot is held it has finished entirely.
	conn.waitFor(t, 3*time.Second, func() bool { return len(s.analysisSem) == 0 })
	waitForDiagStateReleased(t, s, conn)

	if got := pubMessages(conn, uri); len(got) != 1 || got[0] != "" {
		t.Errorf("publishes = %q, want only the empty one from the delete", got)
	}
	if msgs := conn.messages(); len(msgs) != 0 {
		t.Errorf("a run cancelled by a delete must not message the user, got %v", msgs)
	}
}

// An open document whose file is deleted keeps its buffer (the editor still
// owns it), and saving it recreates the file and analyses it again, although
// the delete dropped its generation entry.
func TestDidChangeWatchedFiles_DeletedOpenDocumentIsAnalysedAfterSave(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	var mu sync.Mutex
	calls := 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		calls++
		mu.Unlock()
		return []protocol.Diagnostic{diag(0, "x")}, nil
	}})

	notify(t, s, protocol.MethodTextDocumentDidOpen, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"},
	})
	// Deleted while didOpen's run is still pending: that run is cancelled.
	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
		Changes: []*protocol.FileEvent{{URI: uri, Type: protocol.FileChangeTypeDeleted}},
	})
	if content, ok := s.getDocumentContent(uri); !ok || content != "<?php\n" {
		t.Errorf("open document's buffer must survive the delete, got %q (cached %v)", content, ok)
	}
	if _, hasGen, _, _ := diagState(s, uri); hasGen {
		t.Error("delete should drop the URI's generation entry")
	}

	notify(t, s, protocol.MethodTextDocumentDidSave, protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 2 })
	waitForDiagStateReleased(t, s, conn)

	if got := pubMessages(conn, uri); fmt.Sprint(got) != fmt.Sprint([]string{"", "x"}) {
		t.Errorf("publishes = %q, want [\"\" \"x\"]", got)
	}
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Errorf("provider called %d times, want 1 (only the save's run)", calls)
	}
}

// diagState returns uri's diagnostics bookkeeping entries.
func diagState(s *Server, uri protocol.DocumentURI) (gen uint64, hasGen bool, run diagnosticsRun, hasRun bool) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	gen, hasGen = s.diagGen[uri]
	run, hasRun = s.diagCancel[uri]
	return gen, hasGen, run, hasRun
}

// waitForDiagStateReleased waits until no diagnostics bookkeeping is left for
// any URI. A run releases its entries after publishing, so this polls.
func waitForDiagStateReleased(t *testing.T, s *Server, conn *fakeConn) {
	t.Helper()
	conn.waitFor(t, 3*time.Second, func() bool {
		s.diagMu.Lock()
		defer s.diagMu.Unlock()
		return len(s.diagTimers) == 0 && len(s.diagGen) == 0 && len(s.diagCancel) == 0
	})
}

// Files analysed only because of watched-file events are never opened or
// closed, so their finished run must release its own bookkeeping, whether it
// published or timed out.
func TestWatchedFileRun_ReleasesBookkeeping(t *testing.T) {
	for _, tc := range []struct {
		name    string
		analyze func(ctx context.Context, file diagnostics.File) ([]protocol.Diagnostic, error)
		done    func(conn *fakeConn, uri protocol.DocumentURI) bool
	}{
		{
			name: "published",
			analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
				return []protocol.Diagnostic{diag(0, "x")}, nil
			},
			done: func(conn *fakeConn, uri protocol.DocumentURI) bool { return len(conn.published(uri)) == 1 },
		},
		{
			name: "timed out",
			analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
				return blockUntilDone(ctx)
			},
			done: func(conn *fakeConn, _ protocol.DocumentURI) bool { return len(conn.messages()) == 1 },
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := fileURI(t.TempDir(), "w.php")
			s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: tc.analyze})
			s.diagnosticsTimeout = 50 * time.Millisecond

			notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
				Changes: []*protocol.FileEvent{{URI: uri, Type: protocol.FileChangeTypeChanged}},
			})

			conn.waitFor(t, 3*time.Second, func() bool { return tc.done(conn, uri) })
			waitForDiagStateReleased(t, s, conn)
		})
	}
}

// A superseded run that finishes while its successor is still running must
// only release its own entries, not the newer run's (or cancel it).
func TestFinishedSupersededRunKeepsNewerRunsEntries(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	started1, release1 := make(chan struct{}), make(chan struct{})
	started2, release2 := make(chan context.Context, 1), make(chan struct{})
	var mu sync.Mutex
	calls := 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		calls++
		n := calls
		mu.Unlock()
		if n == 1 {
			// A docker exec that ignores its cancellation until released.
			close(started1)
			<-release1
			return []protocol.Diagnostic{diag(0, "stale")}, nil
		}
		started2 <- ctx
		<-release2
		return []protocol.Diagnostic{diag(0, "fresh")}, nil
	}})

	s.scheduleDiagnosticsPriority(uri)
	<-started1
	s.scheduleDiagnosticsPriority(uri)
	var ctx2 context.Context
	select {
	case ctx2 = <-started2:
	case <-time.After(3 * time.Second):
		t.Fatal("second run did not start")
	}
	gen2, _, _, _ := diagState(s, uri)

	close(release1)
	// Run 1 releases its analysis slot only after its cleanup, so once only
	// run 2 holds one, run 1 has finished entirely.
	conn.waitFor(t, 3*time.Second, func() bool { return len(s.analysisSem) == 1 })

	gen, hasGen, run, hasRun := diagState(s, uri)
	if !hasGen || gen != gen2 {
		t.Errorf("diagGen after run 1 finished = %d (present %v), want run 2's generation %d", gen, hasGen, gen2)
	}
	if !hasRun || run.gen != gen2 {
		t.Errorf("diagCancel after run 1 finished = gen %d (present %v), want run 2's entry (gen %d)", run.gen, hasRun, gen2)
	}
	if err := ctx2.Err(); err != nil {
		t.Errorf("run 1 finishing must not cancel run 2, got %v", err)
	}

	close(release2)
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 1 })
	waitForDiagStateReleased(t, s, conn)
	if pubs := conn.published(uri); pubs[0].Diagnostics[0].Message != "fresh" {
		t.Errorf("expected only the fresh result, got %+v", pubs)
	}
}

// A burst of watched-file events (e.g. a branch switch) leaves no per-URI
// bookkeeping behind once every file has been analysed.
func TestWatchedFiles_ManyFilesLeaveNoBookkeeping(t *testing.T) {
	dir := t.TempDir()
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		return nil, nil
	}})

	const files = 3 * maxConcurrentAnalyses
	var changes []*protocol.FileEvent
	for i := 0; i < files; i++ {
		changes = append(changes, &protocol.FileEvent{URI: fileURI(dir, fmt.Sprintf("f%d.php", i)), Type: protocol.FileChangeTypeCreated})
	}
	notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{Changes: changes})

	conn.waitFor(t, 5*time.Second, func() bool {
		return len(conn.notifications(protocol.MethodTextDocumentPublishDiagnostics)) == files
	})
	waitForDiagStateReleased(t, s, conn)
}

// ---- project root ---------------------------------------------------------------

// initializedServer runs initialize for a workspace rooted at root (which
// must hold a config) and then installs providers in place of the configured
// ones, so the project root comes from initialize like in a real session.
func initializedServer(t *testing.T, root string, providers ...diagnostics.DiagnosticsProvider) (*Server, *fakeConn) {
	t.Helper()
	conn := newFakeConn()
	s := New(conn)
	s.exit = func(code int) { t.Fatalf("unexpected exit(%d)", code) }
	r := newReply()
	call(t, s, protocol.MethodInitialize, protocol.InitializeParams{
		WorkspaceFolders: []protocol.WorkspaceFolder{{URI: "file://" + root}},
	}, r)
	if r.err != nil {
		t.Fatalf("initialize failed: %v", r.err)
	}
	s.diagnosticsProviders = providers
	s.formattingProviders = []formatting.FormattingProvider{}
	return s, conn
}

// projectLayout creates <base>/project (holding the workspace config, plus a
// nested config in project/sub) and a sibling <base>/project2, and returns
// base and the project root.
func projectLayout(t *testing.T) (base, root string) {
	t.Helper()
	base = t.TempDir()
	root = filepath.Join(base, "project")
	for _, dir := range []string{filepath.Join(root, "sub", "src"), filepath.Join(base, "project2")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	writeConfig(t, root)
	writeConfig(t, filepath.Join(root, "sub"))
	return base, root
}

func TestRunDiagnostics_ProjectRoot(t *testing.T) {
	base, root := projectLayout(t)
	tests := []struct {
		name     string
		filePath string
		// wantRel is the path the provider must get; empty means the
		// provider must not run at all.
		wantRel string
	}{
		{name: "file at root", filePath: filepath.Join(root, "a.php"), wantRel: "a.php"},
		{name: "nested config is not a root", filePath: filepath.Join(root, "sub", "src", "A.php"), wantRel: filepath.Join("sub", "src", "A.php")},
		{name: "unrelated directory", filePath: filepath.Join(base, "Foo.php")},
		{name: "sibling with common prefix", filePath: filepath.Join(base, "project2", "x.php")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []diagnostics.File
			s, conn := initializedServer(t, root, &fakeProvider{id: "p", analyze: func(_ context.Context, file diagnostics.File) ([]protocol.Diagnostic, error) {
				mu.Lock()
				seen = append(seen, file)
				mu.Unlock()
				return []protocol.Diagnostic{diag(0, "found")}, errors.New("tool failed")
			}})
			uri := protocol.DocumentURI("file://" + tt.filePath)

			notify(t, s, protocol.MethodTextDocumentDidOpen, protocol.DidOpenTextDocumentParams{
				TextDocument: protocol.TextDocumentItem{URI: uri, Text: "<?php\n"},
			})
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 1 })

			pub := conn.published(uri)[0]
			msgs := conn.messages()
			mu.Lock()
			defer mu.Unlock()
			if tt.wantRel == "" {
				if len(seen) != 0 {
					t.Errorf("provider must not run for a file outside the root, got %+v", seen)
				}
				// An empty list, not nothing: no stale diagnostics survive.
				if pub.Diagnostics == nil || len(pub.Diagnostics) != 0 {
					t.Errorf("expected an empty publish, got %#v", pub.Diagnostics)
				}
				if len(msgs) != 0 {
					t.Errorf("a file outside the root must not message the user, got %v", msgs)
				}
				return
			}
			want := diagnostics.File{Path: tt.filePath, RelativePath: tt.wantRel}
			if len(seen) != 1 || seen[0] != want {
				t.Errorf("provider got %+v, want [%+v]", seen, want)
			}
			if len(pub.Diagnostics) != 1 || pub.Diagnostics[0].Message != "found" {
				t.Errorf("unexpected diagnostics: %+v", pub.Diagnostics)
			}
			if len(msgs) != 1 || !strings.Contains(msgs[0], "tool failed") {
				t.Errorf("provider errors inside the root are still reported, got %v", msgs)
			}
		})
	}
}

func TestFormatting_ProjectRoot(t *testing.T) {
	base, root := projectLayout(t)
	tests := []struct {
		name     string
		filePath string
		wantRel  string // empty: the formatter must not run
	}{
		{name: "file inside root", filePath: filepath.Join(root, "sub", "src", "A.php"), wantRel: filepath.Join("sub", "src", "A.php")},
		{name: "unrelated directory", filePath: filepath.Join(base, "Foo.php")},
		{name: "sibling with common prefix", filePath: filepath.Join(base, "project2", "x.php")},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var mu sync.Mutex
			var seen []diagnostics.File
			s, conn := initializedServer(t, root)
			s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, file diagnostics.File, content string) (string, error) {
				mu.Lock()
				seen = append(seen, file)
				mu.Unlock()
				return strings.ReplaceAll(content, "array()", "[]"), nil
			}}}
			uri := protocol.DocumentURI("file://" + tt.filePath)
			s.setDocumentContent(uri, "<?php\n$a = array();\n")

			r := newReply()
			call(t, s, protocol.MethodTextDocumentFormatting, formatParams(uri), r)
			r.wait(t)

			r.mu.Lock()
			edits, isEdits := r.result.([]protocol.TextEdit)
			replyErr := r.err
			r.mu.Unlock()
			mu.Lock()
			defer mu.Unlock()
			if !isEdits || replyErr != nil {
				t.Fatalf("expected edits and no error, got %#v err=%v", r.result, replyErr)
			}
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("formatting must not message the user, got %v", msgs)
			}
			if tt.wantRel == "" {
				if len(edits) != 0 || len(seen) != 0 {
					t.Errorf("expected no edits and no formatter call outside the root, got edits=%+v calls=%+v", edits, seen)
				}
				return
			}
			want := diagnostics.File{Path: tt.filePath, RelativePath: tt.wantRel}
			if len(seen) != 1 || seen[0] != want {
				t.Errorf("formatter got %+v, want [%+v]", seen, want)
			}
			if len(edits) != 1 || edits[0].NewText != "<?php\n$a = [];\n" {
				t.Errorf("unexpected edits: %+v", edits)
			}
		})
	}
}

// ---- collectDiagnostics ---------------------------------------------------------

func TestCollectDiagnostics_MergesProvidersAndReportsErrors(t *testing.T) {
	s, conn := newTestServer(t,
		&fakeProvider{id: "ok", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
			return []protocol.Diagnostic{diag(1, "one")}, nil
		}},
		&fakeProvider{id: "partial", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
			return []protocol.Diagnostic{diag(2, "two")}, errors.New("config broken")
		}},
	)

	diags, timedOut := s.collectDiagnostics(context.Background(), "/p/src/a.php")

	if len(diags) != 2 {
		t.Errorf("partial results should be kept, got %d diagnostics", len(diags))
	}
	if len(timedOut) != 0 {
		t.Errorf("no provider should count as timed out without a deadline, got %v", timedOut)
	}
	msgs := conn.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "partial") || !strings.Contains(msgs[0], "config broken") {
		t.Errorf("expected one error message naming the provider, got %v", msgs)
	}
}

func TestCollectDiagnostics_SilentOnCancellation(t *testing.T) {
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
		return nil, ctx.Err()
	}})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	_, timedOut := s.collectDiagnostics(ctx, "/p/src/a.php")

	if msgs := conn.messages(); len(msgs) != 0 {
		t.Errorf("cancelled runs must not nag the user, got %v", msgs)
	}
	if len(timedOut) != 0 {
		t.Errorf("a cancelled run is not a timeout, got %v", timedOut)
	}
}

func TestProviderTimedOut(t *testing.T) {
	expired, cancelExpired := context.WithDeadline(context.Background(), time.Now().Add(-time.Second))
	defer cancelExpired()
	nearDeadline, cancelNear := context.WithTimeout(context.Background(), diagnosticsDeadlineGrace/2)
	defer cancelNear()
	farDeadline, cancelFar := context.WithTimeout(context.Background(), time.Hour)
	defer cancelFar()
	cancelled, cancel := context.WithTimeout(context.Background(), time.Hour)
	cancel()

	exit124 := errors.New("phpstan produced no report (exit 124): ")
	for _, tc := range []struct {
		name string
		ctx  context.Context
		err  error
		want bool
	}{
		{name: "deadline passed, wrapped ctx error", ctx: expired, err: fmt.Errorf("running phpstan: command cancelled: %w", context.DeadlineExceeded), want: true},
		{name: "deadline passed, partial results without error", ctx: expired, err: nil, want: true},
		{name: "deadline passed, joined errors", ctx: expired, err: errors.Join(nil, fmt.Errorf("running mago lint: %w", context.DeadlineExceeded)), want: true},
		{name: "container timeout just before our deadline", ctx: nearDeadline, err: exit124, want: true},
		{name: "real failure well before the deadline", ctx: farDeadline, err: exit124, want: false},
		{name: "success well before the deadline", ctx: farDeadline, err: nil, want: false},
		{name: "no deadline", ctx: context.Background(), err: exit124, want: false},
		{name: "cancelled by us", ctx: cancelled, err: fmt.Errorf("command cancelled: %w", context.Canceled), want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := providerTimedOut(tc.ctx, tc.err); got != tc.want {
				t.Errorf("providerTimedOut = %v, want %v", got, tc.want)
			}
		})
	}
}

// blockUntilDone simulates a tool that is still running when the run's
// context ends, returning the way RunCommandInContainer-based providers do.
func blockUntilDone(ctx context.Context) ([]protocol.Diagnostic, error) {
	<-ctx.Done()
	return []protocol.Diagnostic{}, fmt.Errorf("running tool: command cancelled: %w", ctx.Err())
}

func TestRunDiagnostics_TimeoutKeepsPreviousDiagnosticsAndWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		// slow is how the timed-out provider behaves once it starts timing out.
		slow func(ctx context.Context) ([]protocol.Diagnostic, error)
	}{
		{name: "wrapped deadline error", slow: blockUntilDone},
		{name: "partial results without error", slow: func(ctx context.Context) ([]protocol.Diagnostic, error) {
			<-ctx.Done()
			return []protocol.Diagnostic{diag(9, "partial")}, nil
		}},
		{name: "container timeout exit 124 before our deadline", slow: func(context.Context) ([]protocol.Diagnostic, error) {
			// The test timeout is far below diagnosticsDeadlineGrace, so an
			// immediate failure lands inside the grace window.
			return []protocol.Diagnostic{}, errors.New("phpstan produced no report (exit 124): ")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := fileURI(t.TempDir(), "a.php")
			var mu sync.Mutex
			slow := false
			setSlow := func(v bool) { mu.Lock(); slow = v; mu.Unlock() }
			isSlow := func() bool { mu.Lock(); defer mu.Unlock(); return slow }

			s, conn := newTestServer(t,
				&fakeProvider{id: "fast", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
					return []protocol.Diagnostic{diag(1, "fast")}, nil
				}},
				&fakeProvider{id: "phpstan", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
					if isSlow() {
						return tc.slow(ctx)
					}
					return []protocol.Diagnostic{diag(2, "stan")}, nil
				}},
			)
			s.diagnosticsTimeout = 50 * time.Millisecond

			// A good run publishes both providers' diagnostics.
			s.scheduleDiagnosticsPriority(uri)
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 1 })
			if n := len(conn.published(uri)[0].Diagnostics); n != 2 {
				t.Fatalf("expected 2 diagnostics from the good run, got %d", n)
			}

			// phpstan times out: one warning, and no publish that would replace
			// the previous diagnostics with only the fast provider's.
			setSlow(true)
			s.scheduleDiagnosticsPriority(uri)
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.messages()) == 1 })
			msg := conn.messages()[0]
			if !strings.Contains(msg, "phpstan") || !strings.Contains(msg, "timed out") || strings.Contains(msg, "fast") {
				t.Errorf("expected a timeout warning naming only phpstan, got %q", msg)
			}
			if typ := conn.notifications(protocol.MethodWindowShowMessage)[0].params.(*protocol.ShowMessageParams).Type; typ != protocol.MessageTypeWarning {
				t.Errorf("expected a warning, got message type %v", typ)
			}

			// Repeating the same timeout (e.g. on every save) stays quiet.
			s.scheduleDiagnosticsPriority(uri)
			time.Sleep(4 * s.diagnosticsTimeout)
			if msgs := conn.messages(); len(msgs) != 1 {
				t.Errorf("a repeated timeout should not be re-reported, got %v", msgs)
			}
			if n := len(conn.published(uri)); n != 1 {
				t.Errorf("timed-out runs must not publish, got %d publishes", n)
			}

			// Once phpstan finishes in time again, results publish as usual and
			// a later timeout is reported afresh.
			setSlow(false)
			s.scheduleDiagnosticsPriority(uri)
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 2 })
			setSlow(true)
			s.scheduleDiagnosticsPriority(uri)
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.messages()) == 2 })
			if n := len(conn.published(uri)); n != 2 {
				t.Errorf("expected no publish from the second timeout, got %d publishes", n)
			}
		})
	}
}

func TestRunDiagnostics_SeveralProvidersTimingOutGiveOneMessage(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	slow := func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
		return blockUntilDone(ctx)
	}
	s, conn := newTestServer(t,
		&fakeProvider{id: "phpstan", analyze: slow},
		&fakeProvider{id: "php-cs-fixer", analyze: slow},
	)
	s.diagnosticsTimeout = 50 * time.Millisecond

	s.scheduleDiagnosticsPriority(uri)
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.messages()) >= 1 })
	time.Sleep(100 * time.Millisecond)

	msgs := conn.messages()
	if len(msgs) != 1 || !strings.Contains(msgs[0], "php-cs-fixer, phpstan") {
		t.Errorf("expected one message naming both providers, got %v", msgs)
	}
	if n := len(conn.published(uri)); n != 0 {
		t.Errorf("expected no publish, got %d", n)
	}
}

func TestRunDiagnostics_CancelledRunIsSilent(t *testing.T) {
	for _, tc := range []struct {
		name      string
		interrupt func(s *Server, uri protocol.DocumentURI)
		// wantPubs are the expected published messages, in order (empty
		// string for an empty publish).
		wantPubs []string
	}{
		{
			name:      "superseded by a newer run",
			interrupt: func(s *Server, uri protocol.DocumentURI) { s.scheduleDiagnosticsPriority(uri) },
			wantPubs:  []string{"fresh"},
		},
		{
			name: "document closed",
			interrupt: func(s *Server, uri protocol.DocumentURI) {
				notify(t, s, protocol.MethodTextDocumentDidClose, protocol.DidCloseTextDocumentParams{
					TextDocument: protocol.TextDocumentIdentifier{URI: uri},
				})
			},
			wantPubs: []string{""},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			uri := fileURI(t.TempDir(), "a.php")
			var mu sync.Mutex
			calls := 0
			s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(ctx context.Context, _ diagnostics.File) ([]protocol.Diagnostic, error) {
				mu.Lock()
				calls++
				n := calls
				mu.Unlock()
				if n == 1 {
					return blockUntilDone(ctx)
				}
				return []protocol.Diagnostic{diag(0, "fresh")}, nil
			}})
			// Even with a short timeout, the cancellation lands first.
			s.diagnosticsTimeout = 2 * time.Second

			s.scheduleDiagnosticsPriority(uri)
			conn.waitFor(t, 3*time.Second, func() bool { mu.Lock(); defer mu.Unlock(); return calls == 1 })
			tc.interrupt(s, uri)

			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) >= len(tc.wantPubs) })
			time.Sleep(100 * time.Millisecond)

			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("a run we cancelled must not message the user, got %v", msgs)
			}
			pubs := conn.published(uri)
			if len(pubs) != len(tc.wantPubs) {
				t.Fatalf("expected %d publishes, got %+v", len(tc.wantPubs), pubs)
			}
			for i, want := range tc.wantPubs {
				got := ""
				if len(pubs[i].Diagnostics) > 0 {
					got = pubs[i].Diagnostics[0].Message
				}
				if got != want {
					t.Errorf("publish %d: got %q, want %q", i, got, want)
				}
			}
		})
	}
}

func TestCollectDiagnostics_SkipsIgnoredDirs(t *testing.T) {
	s, _ := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		t.Error("provider should not run for ignored paths")
		return nil, nil
	}})
	for _, p := range []string{"/p/vendor/x.php", "/p/var/cache/y.php"} {
		if got, _ := s.collectDiagnostics(context.Background(), p); len(got) != 0 {
			t.Errorf("%s: expected no diagnostics", p)
		}
	}
}

func TestRunDiagnostics_BoundedConcurrency(t *testing.T) {
	dir := t.TempDir()
	var mu sync.Mutex
	running, peak := 0, 0
	s, conn := newTestServer(t, &fakeProvider{id: "p", analyze: func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		mu.Lock()
		running++
		if running > peak {
			peak = running
		}
		mu.Unlock()
		time.Sleep(30 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return nil, nil
	}})

	const files = 12
	for i := 0; i < files; i++ {
		s.scheduleDiagnosticsPriority(fileURI(dir, "f"+string(rune('a'+i))+".php"))
	}

	conn.waitFor(t, 5*time.Second, func() bool {
		return len(conn.notifications(protocol.MethodTextDocumentPublishDiagnostics)) == files
	})
	mu.Lock()
	defer mu.Unlock()
	if peak > maxConcurrentAnalyses {
		t.Errorf("peak concurrency %d exceeds cap %d", peak, maxConcurrentAnalyses)
	}
	if peak < 2 {
		t.Errorf("expected some parallelism, peak was %d", peak)
	}
}

// ---- formatting -------------------------------------------------------------------

func formatParams(uri protocol.DocumentURI) protocol.DocumentFormattingParams {
	return protocol.DocumentFormattingParams{TextDocument: protocol.TextDocumentIdentifier{URI: uri}}
}

func TestFormatting_NoProvidersRepliesEmpty(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, _ := newTestServer(t)
	s.setDocumentContent(uri, "<?php")

	r := newReply()
	call(t, s, protocol.MethodTextDocumentFormatting, formatParams(uri), r)
	r.wait(t)

	if edits, ok := r.result.([]protocol.TextEdit); !ok || len(edits) != 0 || r.err != nil {
		t.Errorf("expected empty edits, got %+v err=%v", r.result, r.err)
	}
}

func TestFormatting_UsesCachedContentAndRepliesWithEdit(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, _ := newTestServer(t)
	s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
		return strings.ReplaceAll(content, "array()", "[]"), nil
	}}}
	s.setDocumentContent(uri, "<?php\n$a = array();\n")

	r := newReply()
	call(t, s, protocol.MethodTextDocumentFormatting, formatParams(uri), r)
	r.wait(t)

	edits := r.result.([]protocol.TextEdit)
	if len(edits) != 1 || edits[0].NewText != "<?php\n$a = [];\n" {
		t.Errorf("unexpected edits: %+v", edits)
	}
}

func TestFormatting_ReadsFromDiskWhenNotOpen(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "a.php"), []byte("on disk"), 0o644); err != nil {
		t.Fatal(err)
	}
	var mu sync.Mutex
	var seen string
	s, _ := newTestServer(t)
	s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
		mu.Lock()
		seen = content
		mu.Unlock()
		return content, nil
	}}}

	r := newReply()
	call(t, s, protocol.MethodTextDocumentFormatting, formatParams(fileURI(dir, "a.php")), r)
	r.wait(t)

	mu.Lock()
	defer mu.Unlock()
	if seen != "on disk" {
		t.Errorf("expected disk content, provider saw %q", seen)
	}
}

func TestFormatting_MissingFileRepliesError(t *testing.T) {
	s, _ := newTestServer(t)
	s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, _ diagnostics.File, c string) (string, error) { return c, nil }}}

	r := newReply()
	call(t, s, protocol.MethodTextDocumentFormatting, formatParams(fileURI(t.TempDir(), "missing.php")), r)
	r.wait(t)

	if r.err == nil {
		t.Error("expected an error reply for an unreadable file")
	}
}

// A formatting failure is answered with no edits (never an error reply) and
// reported with one window/showMessage naming the file, the provider and the
// reason; non-failures stay silent.
func TestFormatting_ReportsFailuresOnly(t *testing.T) {
	type formatFunc = func(ctx context.Context, file diagnostics.File, content string) (string, error)
	tests := []struct {
		name         string
		format       formatFunc // nil: no formatting provider configured
		clientCancel bool       // the client cancels the request while it runs
		wantEdits    int
		wantMessage  []string // substrings of the one expected message; nil: no message
	}{
		{
			name: "provider error is reported with provider name and reason",
			format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
				return content, errors.New("php-cs-fixer failed (exit 4): PHP Parse error: syntax error, unexpected end of file")
			},
			wantMessage: []string{"Formatting ", "a.php", "with fake failed", "PHP Parse error: syntax error"},
		},
		{
			name: "timeout is reported with the timeout",
			format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
				return content, diagnostics.FormatTimeoutError{Timeout: 30 * time.Second}
			},
			wantMessage: []string{"with fake failed", "timed out after 30s"},
		},
		{
			name: "client cancellation is silent",
			format: func(ctx context.Context, _ diagnostics.File, content string) (string, error) {
				<-ctx.Done()
				return content, fmt.Errorf("formatting cancelled: command cancelled: %w", ctx.Err())
			},
			clientCancel: true,
		},
		{
			name: "success replies with edits",
			format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
				return content + "\n", nil
			},
			wantEdits: 1,
		},
		{
			name: "nothing to change (or excluded path) is silent",
			format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
				return content, nil
			},
		},
		{name: "no formatting provider is silent"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			uri := fileURI(t.TempDir(), "a.php")
			s, conn := newTestServer(t)
			s.setDocumentContent(uri, "<?php")

			started := make(chan struct{})
			if tt.format != nil {
				var once sync.Once
				s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(ctx context.Context, file diagnostics.File, content string) (string, error) {
					once.Do(func() { close(started) })
					return tt.format(ctx, file, content)
				}}}
			}

			// Called directly rather than through Handle so the test owns the
			// request context, which $/cancelRequest cancels in production.
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			r := newReply()
			s.formatDocument(ctx, r.fn, formatParams(uri))
			if tt.clientCancel {
				<-started
				cancel()
			}
			r.wait(t)

			r.mu.Lock()
			edits, isEdits := r.result.([]protocol.TextEdit)
			replyErr := r.err
			r.mu.Unlock()
			if !isEdits || replyErr != nil {
				t.Fatalf("expected an edit list and no error reply, got %#v err=%v", r.result, replyErr)
			}
			if len(edits) != tt.wantEdits {
				t.Errorf("got %d edits, want %d", len(edits), tt.wantEdits)
			}

			sent := conn.notifications(protocol.MethodWindowShowMessage)
			if tt.wantMessage == nil {
				if len(sent) != 0 {
					t.Errorf("expected no message, got %v", conn.messages())
				}
				return
			}
			if len(sent) != 1 {
				t.Fatalf("expected exactly one message, got %v", conn.messages())
			}
			params := sent[0].params.(*protocol.ShowMessageParams)
			if params.Type != protocol.MessageTypeError {
				t.Errorf("message type = %v, want error", params.Type)
			}
			for _, want := range tt.wantMessage {
				if !strings.Contains(params.Message, want) {
					t.Errorf("message %q does not contain %q", params.Message, want)
				}
			}
		})
	}
}

func TestFormatting_ConcurrentRequestsEachGetOneReply(t *testing.T) {
	uri := fileURI(t.TempDir(), "a.php")
	s, _ := newTestServer(t)
	s.formattingProviders = []formatting.FormattingProvider{&fakeFormatter{format: func(_ context.Context, _ diagnostics.File, content string) (string, error) {
		time.Sleep(20 * time.Millisecond)
		return content + "\n", nil
	}}}
	s.setDocumentContent(uri, "<?php")

	replies := []*reply{newReply(), newReply(), newReply()}
	for _, r := range replies {
		call(t, s, protocol.MethodTextDocumentFormatting, formatParams(uri), r)
	}
	for i, r := range replies {
		r.wait(t)
		r.mu.Lock()
		if r.calls != 1 {
			t.Errorf("request %d replied %d times, want exactly 1", i, r.calls)
		}
		r.mu.Unlock()
	}
}

func formatterConfig(enabled, formatEnabled bool) config.DiagnosticsProvider {
	return config.DiagnosticsProvider{
		Enabled:   enabled,
		Container: "test-container-that-does-not-exist",
		Path:      "/usr/local/bin/tool",
		Format:    config.FormatConfig{Enabled: formatEnabled},
	}
}

func TestLoadFormattingProviders_SelectionAndConflictWarning(t *testing.T) {
	tests := []struct {
		name         string
		providers    map[string]config.DiagnosticsProvider
		wantIds      []string
		wantWarnings []string
	}{
		{
			name: "both enabled: php-cs-fixer is used and the conflict is reported",
			providers: map[string]config.DiagnosticsProvider{
				diagnostics.MagoProviderId:       formatterConfig(true, true),
				diagnostics.PhpCsFixerProviderId: formatterConfig(true, true),
			},
			wantIds: []string{diagnostics.PhpCsFixerProviderId, diagnostics.MagoProviderId},
			wantWarnings: []string{
				"Formatting is enabled for several providers; formatting with phpcsfixer and ignoring mago. Set format.enabled on only one provider to silence this.",
			},
		},
		{
			name: "only mago enabled: mago is used, no warning",
			providers: map[string]config.DiagnosticsProvider{
				diagnostics.MagoProviderId:       formatterConfig(true, true),
				diagnostics.PhpCsFixerProviderId: formatterConfig(true, false),
			},
			wantIds: []string{diagnostics.MagoProviderId},
		},
		{
			name: "disabled provider with formatting enabled is ignored, no warning",
			providers: map[string]config.DiagnosticsProvider{
				diagnostics.MagoProviderId:       formatterConfig(false, true),
				diagnostics.PhpCsFixerProviderId: formatterConfig(true, true),
			},
			wantIds: []string{diagnostics.PhpCsFixerProviderId},
		},
		{
			name: "none enabled: empty, no warning",
			providers: map[string]config.DiagnosticsProvider{
				diagnostics.PhpCsFixerProviderId: formatterConfig(true, false),
			},
			wantIds: []string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Fresh servers, many times over, so a dependency on map
			// iteration order would show up as a different choice.
			for i := 0; i < 50; i++ {
				conn := newFakeConn()
				s := New(conn)
				s.serverConfig.DiagnosticsProviders = tt.providers

				// Concurrent first loads, as from parallel format requests.
				var wg sync.WaitGroup
				for g := 0; g < 8; g++ {
					wg.Add(1)
					go func() {
						defer wg.Done()
						_ = s.loadFormattingProviders()
					}()
				}
				wg.Wait()

				providers := s.loadFormattingProviders()
				if providers == nil {
					t.Fatal("loadFormattingProviders returned nil, want a non-nil slice")
				}
				gotIds := make([]string, len(providers))
				for j, p := range providers {
					gotIds[j] = p.Id()
				}
				if strings.Join(gotIds, ",") != strings.Join(tt.wantIds, ",") {
					t.Fatalf("run %d: got providers %v, want %v", i, gotIds, tt.wantIds)
				}

				// Loaded once: a config change afterwards is not picked up
				// and does not re-run the load (or its warning).
				s.serverConfig.DiagnosticsProviders = map[string]config.DiagnosticsProvider{
					diagnostics.MagoProviderId:       formatterConfig(true, true),
					diagnostics.PhpCsFixerProviderId: formatterConfig(true, true),
				}
				again := s.loadFormattingProviders()
				if len(again) != len(providers) || (len(again) > 0 && again[0] != providers[0]) {
					t.Fatalf("run %d: providers were reloaded: got %d, want the cached %d", i, len(again), len(providers))
				}

				if got := conn.messages(); strings.Join(got, "\n") != strings.Join(tt.wantWarnings, "\n") {
					t.Fatalf("run %d: got window messages %q, want %q", i, got, tt.wantWarnings)
				}
			}
		})
	}
}

// ---- misc handlers ----------------------------------------------------------------

func TestExecuteCommand(t *testing.T) {
	s, conn := newTestServer(t)
	s.serverConfig.RawData = json.RawMessage(`{"diagnosticsProviders":{}}`)

	r := newReply()
	call(t, s, protocol.MethodWorkspaceExecuteCommand, protocol.ExecuteCommandParams{Command: "php-diagls/showConfig"}, r)
	if r.calls != 1 || r.err != nil {
		t.Errorf("showConfig should reply cleanly, got calls=%d err=%v", r.calls, r.err)
	}
	if msgs := conn.messages(); len(msgs) != 1 || !strings.Contains(msgs[0], `"diagnosticsProviders"`) {
		t.Errorf("expected the raw config in a window message, got %v", msgs)
	}

	r = newReply()
	call(t, s, protocol.MethodWorkspaceExecuteCommand, protocol.ExecuteCommandParams{Command: "php-diagls/nope"}, r)
	if r.err == nil {
		t.Error("unknown command should reply with an error")
	}
}

// JSON-RPC requires MethodNotFound for a request the server doesn't
// implement, "$/" ones included; replying with a null result would claim
// support it doesn't have.
func TestHandle_UnknownRequestRepliesMethodNotFound(t *testing.T) {
	for _, method := range []string{
		protocol.MethodTextDocumentHover,
		protocol.MethodTextDocumentCodeAction,
		protocol.MethodWorkspaceSymbol,
		"some/unknownMethod",
		"$/unknownRequest",
	} {
		t.Run(method, func(t *testing.T) {
			s, conn := newTestServer(t)
			req, err := jsonrpc2.NewCall(jsonrpc2.NewNumberID(1), method, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			r := newReply()
			if err := s.Handle(context.Background(), r.fn, req); err != nil {
				t.Errorf("Handle returned %v, want nil", err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.calls != 1 {
				t.Fatalf("expected exactly one reply, got %d", r.calls)
			}
			if r.result != nil {
				t.Errorf("expected no result alongside the error, got %v", r.result)
			}
			var rpcErr *jsonrpc2.Error
			if !errors.As(r.err, &rpcErr) || rpcErr.Code != jsonrpc2.MethodNotFound {
				t.Fatalf("expected a MethodNotFound error reply, got %v", r.err)
			}
			if !strings.Contains(rpcErr.Message, method) {
				t.Errorf("error message %q should name the method %q", rpcErr.Message, method)
			}
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("expected no window messages, got %v", msgs)
			}
		})
	}
}

// A notification can't be answered, and the LSP spec lets unknown ones
// ("$/" ones included) be ignored: no reply, no error, no user-visible noise.
func TestHandle_UnknownNotificationIsIgnored(t *testing.T) {
	for _, method := range []string{
		protocol.MethodWorkspaceDidChangeConfiguration,
		protocol.MethodTextDocumentWillSave,
		"some/unknownNotification",
		protocol.MethodSetTrace,
		protocol.MethodProgress,
		"$/unknownNotification",
	} {
		t.Run(method, func(t *testing.T) {
			s, conn := newTestServer(t)
			req, err := jsonrpc2.NewNotification(method, json.RawMessage(`{}`))
			if err != nil {
				t.Fatal(err)
			}
			r := newReply()
			if err := s.Handle(context.Background(), r.fn, req); err != nil {
				t.Errorf("Handle returned %v, want nil", err)
			}
			if r.calls != 0 {
				t.Errorf("notifications must not be replied to, got %d replies", r.calls)
			}
			if n := len(conn.notifications(protocol.MethodTextDocumentPublishDiagnostics)); n != 0 {
				t.Errorf("expected no publishes, got %d", n)
			}
			if msgs := conn.messages(); len(msgs) != 0 {
				t.Errorf("expected no window messages, got %v", msgs)
			}
		})
	}
}

// The LSP spec requires exit code 0 after a shutdown request and 1 otherwise.
func TestExit(t *testing.T) {
	for _, tc := range []struct {
		name     string
		shutdown bool
		wantCode int
	}{
		{name: "after shutdown", shutdown: true, wantCode: 0},
		{name: "without shutdown", shutdown: false, wantCode: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := newTestServer(t)
			exited := -1
			s.exit = func(code int) { exited = code }

			if tc.shutdown {
				r := newReply()
				call(t, s, protocol.MethodShutdown, struct{}{}, r)
				if r.calls != 1 || r.err != nil {
					t.Errorf("shutdown should reply, got calls=%d err=%v", r.calls, r.err)
				}
				if exited != -1 {
					t.Fatalf("shutdown must not exit, got exit(%d)", exited)
				}
			}

			notify(t, s, protocol.MethodExit, struct{}{})
			if exited != tc.wantCode {
				t.Errorf("expected exit(%d), got %d", tc.wantCode, exited)
			}
		})
	}
}

// Returning an error from Handle makes jsonrpc2 close the connection, so a
// malformed message must never surface as one.
func TestHandle_MalformedNotificationParamsAreIgnored(t *testing.T) {
	for _, method := range []string{
		protocol.MethodTextDocumentDidOpen,
		protocol.MethodTextDocumentDidChange,
		protocol.MethodTextDocumentDidSave,
		protocol.MethodTextDocumentDidClose,
		protocol.MethodWorkspaceDidChangeWatchedFiles,
	} {
		t.Run(method, func(t *testing.T) {
			s, conn := newTestServer(t)
			req, err := jsonrpc2.NewNotification(method, json.RawMessage(`{"textDocument":"oops","changes":"oops"}`))
			if err != nil {
				t.Fatal(err)
			}
			r := newReply()
			if err := s.Handle(context.Background(), r.fn, req); err != nil {
				t.Errorf("Handle returned %v, want nil", err)
			}
			if r.calls != 0 {
				t.Errorf("notifications must not be replied to, got %d replies", r.calls)
			}
			if n := len(conn.notifications(protocol.MethodTextDocumentPublishDiagnostics)); n != 0 {
				t.Errorf("expected no publishes, got %d", n)
			}
		})
	}
}

func TestHandle_MalformedRequestParamsReplyInvalidParams(t *testing.T) {
	for _, method := range []string{
		protocol.MethodInitialize,
		protocol.MethodWorkspaceExecuteCommand,
		protocol.MethodTextDocumentFormatting,
	} {
		t.Run(method, func(t *testing.T) {
			s, _ := newTestServer(t)
			req, err := jsonrpc2.NewCall(jsonrpc2.NewNumberID(1), method, json.RawMessage(`"oops"`))
			if err != nil {
				t.Fatal(err)
			}
			r := newReply()
			if err := s.Handle(context.Background(), r.fn, req); err != nil {
				t.Errorf("Handle returned %v, want nil", err)
			}
			r.mu.Lock()
			defer r.mu.Unlock()
			if r.calls != 1 {
				t.Fatalf("expected exactly one reply, got %d", r.calls)
			}
			var rpcErr *jsonrpc2.Error
			if !errors.As(r.err, &rpcErr) || rpcErr.Code != jsonrpc2.InvalidParams {
				t.Errorf("expected an InvalidParams error reply, got %v", r.err)
			}
		})
	}
}
