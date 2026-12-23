package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
	"github.com/cristianradulescu/php-diagls/internal/formatting"
	"github.com/cristianradulescu/php-diagls/internal/logging"
	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

const (
	diagnosticsDebounceInterval = 300 * time.Millisecond

	// diagnosticsTimeout bounds a single diagnostics analysis run, mirroring
	// the default formatting timeout, so a wedged tool run can't leak a
	// goroutine/process for the life of the session.
	diagnosticsTimeout = 30 * time.Second

	// diagnosticsDeadlineGrace is how close to (or past) the run's deadline a
	// provider failure counts as the timeout itself. Each command is also
	// wrapped in `timeout` where it runs, in the container or on the host
	// (rounded up to whole seconds), which can win the race against our own
	// deadline timer (scheduler delay, host/VM clock skew) and kill the tool
	// with exit 124; the provider then reports an ordinary failure ("produced
	// no report (exit 124)") while ctx.Err() may still be nil.
	diagnosticsDeadlineGrace = time.Second

	// maxConcurrentAnalyses caps how many files are analyzed at once across
	// the whole server. Each analysis can fan out into several tool runs,
	// and workspace/didChangeWatchedFiles can report hundreds of files after
	// a branch switch, so without a global bound that becomes a process storm.
	maxConcurrentAnalyses = 4
)

// Conn is the subset of jsonrpc2.Conn the server needs to talk back to the
// client. Keeping it narrow lets tests substitute a recording fake.
type Conn interface {
	Notify(ctx context.Context, method string, params interface{}) error
}

// Server represents the Language Server Protocol (LSP) server
type Server struct {
	conn         Conn
	serverConfig *config.Config

	// AllowLocal permits running tools on the host, for providers without a
	// container. It is off by default because the project's own config picks
	// the binary: opening an untrusted project would run its code. Set it
	// before handling requests (see disableLocalProviders).
	AllowLocal bool

	// exit is called when the server must terminate the process (the
	// client's exit notification). Overridable so tests can observe it.
	exit func(code int)

	// inert is set when initialize found no usable config. The server then
	// advertised no capabilities and, until shutdown/exit, does nothing (see
	// handleInert): it never runs a tool or messages the user on its own.
	inert atomic.Bool

	// pendingConfigError is the message telling the user why an existing
	// config file couldn't be loaded, or which of its providers aren't
	// allowed to run. It is shown once, on initialized (taking it), rather
	// than during initialize, since some clients drop notifications that
	// arrive before they've processed the initialize result.
	pendingConfigError atomic.Pointer[string]

	// shutdownReceived records whether a shutdown request arrived, which
	// decides the process exit code on exit (LSP spec: 0 if so, else 1).
	shutdownReceived atomic.Bool

	diagnosticsProviders []diagnostics.DiagnosticsProvider

	// formattingProviders is loaded once (guarded by formattingOnce), in
	// formatting preference order; only its first element is used.
	formattingOnce      sync.Once
	formattingProviders []formatting.FormattingProvider

	// Open documents, and the ones closed within the last reloadWindow (see
	// openDocument). docMu guards both maps and the documents in them.
	docMu     sync.RWMutex
	documents map[protocol.DocumentURI]*document
	closed    map[protocol.DocumentURI]closedDocument

	// publishMu makes storing a run's results and publishing them one step,
	// so that a document's own run, a re-check and didClose can't publish in
	// a different order than they changed the state. Taken before docMu and
	// diagMu, never while holding them.
	publishMu sync.Mutex

	// analysisSeq numbers the analyses (own runs and re-checks) in the order
	// they start, which decides whose results are the newer ones.
	analysisSeq atomic.Uint64

	// recheck re-analyses the open documents another file's change may have
	// affected (see scheduleRecheck).
	recheck recheckState

	// Debounce for diagnostics (per-file) with last-wins strategy.
	// diagGen holds each URI's latest generation, drawn from the server-wide
	// counter diagGenSeq so a generation is never reused within a session,
	// even after a URI's entry is dropped (see nextGeneration). diagCancel
	// holds the in-flight run per URI. Both entries are dropped when the run
	// owning them finishes (see finishDiagnosticsRun) or on close, so files
	// that are only ever analysed via watched-file events don't accumulate.
	diagMu     sync.Mutex
	diagTimers map[protocol.DocumentURI]*time.Timer
	diagGenSeq uint64
	diagGen    map[protocol.DocumentURI]uint64
	diagCancel map[protocol.DocumentURI]diagnosticsRun

	// analysisSem bounds concurrent runDiagnostics calls (see maxConcurrentAnalyses).
	analysisSem chan struct{}

	// diagnosticsTimeout bounds each analysis run; defaults to the
	// diagnosticsTimeout constant, a field only so tests can shorten it.
	diagnosticsTimeout time.Duration

	// timeoutReported holds the names of providers whose timeout the user
	// has already been told about, until they next finish in time (see
	// reportDiagnosticsTimeout). Keyed by provider, so it stays bounded.
	timeoutMu       sync.Mutex
	timeoutReported map[string]bool
}

// New creates a new LSP server instance
func New(conn Conn) *Server {
	s := &Server{
		conn:         conn,
		serverConfig: &config.Config{},
		exit:         os.Exit,
		documents:    make(map[protocol.DocumentURI]*document),
		closed:       make(map[protocol.DocumentURI]closedDocument),
		diagTimers:   make(map[protocol.DocumentURI]*time.Timer),
		diagGen:      make(map[protocol.DocumentURI]uint64),
		diagCancel:   make(map[protocol.DocumentURI]diagnosticsRun),
		analysisSem:  make(chan struct{}, maxConcurrentAnalyses),

		diagnosticsTimeout: diagnosticsTimeout,
		timeoutReported:    make(map[string]bool),
		recheck:            recheckState{delay: recheckDelay, failureReported: make(map[string]bool)},
	}

	return s
}

func (s *Server) Handle(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	log.Printf("%s%s Received request: %s", logging.LogTagLSP, logging.LogTagServer, req.Method())

	if s.inert.Load() {
		return s.handleInert(ctx, reply, req)
	}

	switch req.Method() {
	case protocol.MethodInitialize:
		return s.handleInitialize(ctx, reply, req)
	case protocol.MethodInitialized:
		return s.handleInitialized(ctx, reply, req)
	case protocol.MethodWorkspaceExecuteCommand:
		return s.handleExecuteCommand(ctx, reply, req)
	case protocol.MethodTextDocumentDidOpen:
		return s.handleDidOpen(ctx, reply, req)
	case protocol.MethodTextDocumentDidChange:
		return s.handleDidChange(ctx, reply, req)
	case protocol.MethodTextDocumentDidClose:
		return s.handleDidClose(ctx, reply, req)
	case protocol.MethodTextDocumentDidSave:
		return s.handleDidSave(ctx, reply, req)
	case protocol.MethodTextDocumentFormatting:
		return s.handleDocumentFormatting(ctx, reply, req)
	case protocol.MethodWorkspaceDidChangeWatchedFiles:
		return s.handleDidChangeWatchedFiles(ctx, reply, req)
	case protocol.MethodShutdown:
		return s.handleShutdown(ctx, reply, req)
	case protocol.MethodExit:
		return s.handleExit(ctx, reply, req)
	default:
		// Only a request (a *jsonrpc2.Call, which has an id) can be answered;
		// JSON-RPC requires MethodNotFound for one we don't implement, even
		// if its name starts with "$/". A notification can't be answered at
		// all (jsonrpc2's replier drops the reply), and the LSP spec lets
		// unknown ones, "$/" ones included, be ignored.
		if _, isRequest := req.(*jsonrpc2.Call); isRequest {
			log.Printf("%s%s Unhandled request: %s", logging.LogTagLSP, logging.LogTagServer, req.Method())
			return reply(ctx, nil, methodNotFoundError(req.Method()))
		}
		log.Printf("%s%s Unhandled notification: %s", logging.LogTagLSP, logging.LogTagServer, req.Method())
		return nil
	}
}

// handleInert handles every message once initialize found no usable config.
// The client was told the server has no capabilities, so a conforming client
// sends nothing but initialized, shutdown and exit; anything else is answered
// without doing work: no analysis, no tool run, no publish and no message.
func (s *Server) handleInert(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	switch req.Method() {
	case protocol.MethodInitialize:
		// A repeated initialize: the config isn't reloaded, so the answer
		// stays the same.
		return reply(ctx, inertInitializeResult(), nil)
	case protocol.MethodInitialized:
		return s.handleInitialized(ctx, reply, req)
	case protocol.MethodShutdown:
		return s.handleShutdown(ctx, reply, req)
	case protocol.MethodExit:
		return s.handleExit(ctx, reply, req)
	case protocol.MethodTextDocumentFormatting:
		// Not advertised; no edits is the reply that can't disturb a client
		// that formats on save regardless.
		return reply(ctx, []protocol.TextEdit{}, nil)
	}

	if _, isRequest := req.(*jsonrpc2.Call); isRequest {
		log.Printf("%s%s Inactive (no usable config), rejecting request: %s", logging.LogTagLSP, logging.LogTagServer, req.Method())
		return reply(ctx, nil, methodNotFoundError(req.Method()))
	}
	log.Printf("%s%s Inactive (no usable config), ignoring notification: %s", logging.LogTagLSP, logging.LogTagServer, req.Method())
	return nil
}

// inertInitializeResult is the initialize result of a server without a usable
// config: no capabilities at all (no text sync, formatting or commands), so
// the client has no reason to send it anything until shutdown.
func inertInitializeResult() protocol.InitializeResult {
	return protocol.InitializeResult{
		Capabilities: protocol.ServerCapabilities{},
		ServerInfo:   serverInfo(),
	}
}

// methodNotFoundError builds the JSON-RPC MethodNotFound error to reply with
// to a request the server doesn't implement. It's built with Errorf rather
// than by wrapping jsonrpc2.ErrMethodNotFound (as jsonrpc2.MethodNotFoundHandler
// does), because jsonrpc2 sends a wrapped *jsonrpc2.Error as is, dropping the
// outer message and with it the method name.
func methodNotFoundError(method string) error {
	return jsonrpc2.Errorf(jsonrpc2.MethodNotFound, "method not found: %s", method)
}

// invalidParamsError builds the JSON-RPC InvalidParams error to reply with
// when a request's params can't be decoded. Handlers must reply with it rather
// than return it: jsonrpc2 treats any error returned from the handler as fatal
// and closes the connection.
func invalidParamsError(method string, err error) error {
	return jsonrpc2.Errorf(jsonrpc2.InvalidParams, "invalid %s params: %v", method, err)
}

func (s *Server) handleInitialize(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	log.Printf("%s%s Handling initialize request", logging.LogTagLSP, logging.LogTagServer)

	var params protocol.InitializeParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling initialize params: %v", logging.LogTagLSP, logging.LogTagServer, err)

		return reply(ctx, nil, invalidParamsError(req.Method(), err))
	}

	// clientInfo is optional in the LSP spec; don't dereference it blindly.
	if params.ClientInfo != nil {
		log.Printf("%s%s Client info: name=%s, version=%s", logging.LogTagLSP, logging.LogTagServer, params.ClientInfo.Name, params.ClientInfo.Version)
	}

	// Load the configuration. Without a usable one the server stays alive but
	// inert rather than exiting: clients report a server that exits or fails
	// initialize (VS Code restarts it and then gives up with an error, Neovim
	// prints an error), while an initialized server with no capabilities is
	// simply left alone until shutdown. A missing file is the normal case for
	// a PHP project that doesn't use php-diagls, so it stays silent; a file
	// that exists but can't be loaded is a mistake the user is told about.
	if !s.serverConfig.IsInitialized() {
		// Determine project root from workspace folder URI or RootURI
		projectRoot := ""
		if len(params.WorkspaceFolders) > 0 && params.WorkspaceFolders[0].URI != "" {
			projectRoot = utils.URIToPath(protocol.DocumentURI(params.WorkspaceFolders[0].URI))
		} else if params.RootURI != "" {
			projectRoot = utils.URIToPath(protocol.DocumentURI(params.RootURI))
		} else {
			if cwd, cwdErr := os.Getwd(); cwdErr == nil {
				projectRoot = cwd
			}
		}
		serverConfig, err := s.serverConfig.LoadConfig(projectRoot)
		if err != nil {
			s.inert.Store(true)
			if errors.Is(err, fs.ErrNotExist) {
				log.Printf("%s%s No config, staying inactive for this session: %v", logging.LogTagLSP, logging.LogTagServer, err)
			} else {
				message := fmt.Sprintf("%s is inactive for this workspace: %v. Fix it and restart the language server.", config.Name, err)
				log.Printf("%s%s %s", logging.LogTagLSP, logging.LogTagServer, message)
				s.pendingConfigError.Store(&message)
			}
			return reply(ctx, inertInitializeResult(), nil)
		}
		s.serverConfig = serverConfig

		if !s.AllowLocal {
			s.disableLocalProviders()
		}

		// Preload diagnostics and formatting providers once
		_ = s.loadDiagnosticsProviders()
		_ = s.loadFormattingProviders()
	}

	resp := protocol.InitializeResult{
		Capabilities: serverCapabilities(),
		ServerInfo:   serverInfo(),
	}

	return reply(ctx, resp, nil)
}

// disableLocalProviders disables the enabled providers without a container, for
// diagnostics and formatting alike, and leaves a message for the user saying
// how to allow them. It must run before any provider is loaded: loading one
// already runs a command.
func (s *Server) disableLocalProviders() {
	var disabled []string
	for id, provider := range s.serverConfig.DiagnosticsProviders {
		if provider.Enabled && provider.IsLocal() {
			provider.Enabled = false
			s.serverConfig.DiagnosticsProviders[id] = provider
			disabled = append(disabled, id)
		}
	}
	if len(disabled) == 0 {
		return
	}
	sort.Strings(disabled)

	message := fmt.Sprintf(
		"%s: not running %s: no container is configured, and running tools directly on this machine is off. Set \"container\" in %s, or, if you trust the projects you open, start the server with --allow-local.",
		config.Name, strings.Join(disabled, ", "), config.ConfigFileName,
	)
	log.Printf("%s%s %s", logging.LogTagLSP, logging.LogTagServer, message)
	s.pendingConfigError.Store(&message)
}

func (s *Server) handleInitialized(ctx context.Context, reply jsonrpc2.Replier, _ jsonrpc2.Request) error {
	log.Printf("%s%s Client initialized successfully", logging.LogTagLSP, logging.LogTagServer)

	if message := s.pendingConfigError.Swap(nil); message != nil {
		s.showWindowMessage(ctx, protocol.MessageTypeError, *message)
	}

	return reply(ctx, nil, nil)
}

func (s *Server) handleExecuteCommand(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.ExecuteCommandParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling executeCommand params: %v", logging.LogTagLSP, logging.LogTagServer, err)
		return reply(ctx, nil, invalidParamsError(req.Method(), err))
	}

	log.Printf("%s%s Executing command: %s", logging.LogTagLSP, logging.LogTagServer, params.Command)

	switch params.Command {
	case getFullLspCommandName(LspCommandNameShowConfig):
		return s.handleShowConfigCommand(ctx, reply)

	case getFullLspCommandName(LspCommandNameRefresh):
		return s.handleRefreshCommand(ctx, reply)

	default:
		return reply(ctx, nil, fmt.Errorf("unknown command: %s", params.Command))
	}
}

func (s *Server) handleShowConfigCommand(ctx context.Context, reply jsonrpc2.Replier) error {
	s.showWindowMessage(ctx, protocol.MessageTypeInfo, fmt.Sprintf("Current configuration: %s", s.serverConfig.RawData))

	return reply(ctx, nil, nil)
}

func (s *Server) handleDidOpen(ctx context.Context, _ jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidOpenTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling %s params: %v", logging.LogTagLSP, logging.LogTagServer, req.Method(), err)

		// Notifications get no reply; returning err would make jsonrpc2 tear down the connection.
		return nil
	}

	reloaded := s.openDocument(params.TextDocument.URI, params.TextDocument.Text)
	s.scheduleDiagnostics(params.TextDocument.URI)
	if reloaded {
		// Changed on disk, maybe as one of many files (a branch switch), so
		// its own run may be too early as well: re-check it with the others.
		s.scheduleRecheck("", s.recheck.delay)
	}

	return nil
}

func (s *Server) handleDidChange(ctx context.Context, _ jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidChangeTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling %s params: %v", logging.LogTagLSP, logging.LogTagServer, req.Method(), err)

		// Notifications get no reply; returning err would make jsonrpc2 tear down the connection.
		return nil
	}

	if len(params.ContentChanges) > 0 {
		lastChange := params.ContentChanges[len(params.ContentChanges)-1]
		s.setDocumentContent(params.TextDocument.URI, lastChange.Text)
	}

	// Diagnostics providers read the file from disk, so unsaved edits can't
	// change their output; re-run on didSave/didChangeWatchedFiles instead.

	return nil
}

func (s *Server) handleDidSave(ctx context.Context, _ jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidSaveTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling %s params: %v", logging.LogTagLSP, logging.LogTagServer, req.Method(), err)

		// Notifications get no reply; returning err would make jsonrpc2 tear down the connection.
		return nil
	}

	if params.Text != "" {
		s.setDocumentContent(params.TextDocument.URI, params.Text)
	}

	changed := s.markDocumentSaved(params.TextDocument.URI)
	s.scheduleDiagnosticsPriority(params.TextDocument.URI)
	if changed {
		s.scheduleRecheck(params.TextDocument.URI, s.recheck.delay)
	}

	return nil
}

func (s *Server) handleDidChangeWatchedFiles(ctx context.Context, _ jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidChangeWatchedFilesParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling %s params: %v", logging.LogTagLSP, logging.LogTagServer, req.Method(), err)

		// Notifications get no reply; returning err would make jsonrpc2 tear down the connection.
		return nil
	}

	// Events are applied in order, so within one batch the last event for a
	// URI wins: [Deleted, Created] ends with a scheduled run, [Created,
	// Deleted] with nothing scheduled and an empty publish.
	for _, change := range params.Changes {
		if strings.HasSuffix(string(change.URI), ".php") {
			switch change.Type {
			case protocol.FileChangeTypeChanged, protocol.FileChangeTypeCreated:
				s.scheduleDiagnostics(change.URI)
			case protocol.FileChangeTypeDeleted:
				// As on didClose, a pending or in-flight run must not publish
				// diagnostics for the missing file after the empty list (or
				// report the tools failing on it). An open document's buffer
				// stays cached: the editor still owns it and will close it.
				s.publishMu.Lock()
				s.cancelScheduledDiagnostics(change.URI)
				s.forgetResults(change.URI)
				s.publishDiagnostics(ctx, change.URI, []protocol.Diagnostic{})
				s.publishMu.Unlock()
			}
		}
	}

	return nil
}

func (s *Server) handleDidClose(ctx context.Context, _ jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DidCloseTextDocumentParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling %s params: %v", logging.LogTagLSP, logging.LogTagServer, req.Method(), err)

		// Notifications get no reply; returning err would make jsonrpc2 tear down the connection.
		return nil
	}

	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	s.closeDocument(params.TextDocument.URI)
	s.cancelScheduledDiagnostics(params.TextDocument.URI)
	s.publishDiagnostics(ctx, params.TextDocument.URI, []protocol.Diagnostic{})

	return nil
}

// cancelScheduledDiagnostics stops any pending debounced analysis for uri,
// cancels one already in flight, and drops uri's debounce/generation state
// entirely so it doesn't linger in these maps for the rest of the session
// (e.g. on close). An in-flight analysis discards its result instead of
// overwriting diagnostics published after it: a URI with no entry has no
// current generation, and since generations come from a server-wide counter,
// one scheduled after a reopen is always newer than the in-flight run's.
func (s *Server) cancelScheduledDiagnostics(uri protocol.DocumentURI) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	if timer, exists := s.diagTimers[uri]; exists {
		timer.Stop()
		delete(s.diagTimers, uri)
	}

	if run, exists := s.diagCancel[uri]; exists {
		run.cancel()
		delete(s.diagCancel, uri)
	}

	delete(s.diagGen, uri)
}

// diagnosticsRun is uri's in-flight analysis in diagCancel: the generation it
// runs for, which identifies the entry's owner (cancel funcs aren't
// comparable), and the cancel func of its context.
type diagnosticsRun struct {
	gen    uint64
	cancel context.CancelFunc
}

// beginDiagnosticsRun starts the run for generation gen of uri, unless gen is
// no longer current, in which case it returns ok == false and changes
// nothing. Otherwise it cancels any diagnostics analysis already in flight
// for uri (a superseded generation) and returns a context bounded by
// s.diagnosticsTimeout for the new run, so a wedged tool run can't outlive
// the analysis it belongs to. The generation check and the diagCancel update
// happen under one lock, so a superseded run can never cancel or replace the
// entry of a newer one.
func (s *Server) beginDiagnosticsRun(uri protocol.DocumentURI, gen uint64) (ctx context.Context, cancel context.CancelFunc, ok bool) {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	if !s.isCurrentGenerationLocked(uri, gen) {
		return nil, nil, false
	}

	if previous, exists := s.diagCancel[uri]; exists {
		previous.cancel()
	}

	ctx, cancel = context.WithTimeout(context.Background(), s.diagnosticsTimeout)
	s.diagCancel[uri] = diagnosticsRun{gen: gen, cancel: cancel}

	return ctx, cancel, true
}

// finishDiagnosticsRun releases the bookkeeping of the finished run for
// generation gen of uri, whether it published, timed out or was superseded,
// so URIs that are analysed but never opened or closed (watched-file events)
// don't keep an entry for the rest of the session. It only removes entries
// gen still owns: a newer run's diagCancel entry, or a newer generation in
// diagGen, is left alone. Dropping uri's diagGen entry once its current
// generation has finished is safe because nothing reads it afterwards: a
// newer schedule always stores a fresh, larger generation, and any older run
// still in flight already failed the generation check before the deletion
// and fails it after (a URI without an entry has no current generation).
func (s *Server) finishDiagnosticsRun(uri protocol.DocumentURI, gen uint64, cancel context.CancelFunc) {
	cancel()

	s.diagMu.Lock()
	defer s.diagMu.Unlock()

	if run, exists := s.diagCancel[uri]; exists && run.gen == gen {
		delete(s.diagCancel, uri)
	}

	if s.isCurrentGenerationLocked(uri, gen) {
		delete(s.diagGen, uri)
	}
}

func (s *Server) handleShutdown(ctx context.Context, reply jsonrpc2.Replier, _ jsonrpc2.Request) error {
	log.Printf("%s%s Performing cleanup before shutdown", logging.LogTagLSP, logging.LogTagServer)
	s.shutdownReceived.Store(true)

	return reply(ctx, nil, nil)
}

// handleExit terminates the process directly, with code 0 if shutdown was
// requested first and 1 otherwise, as the LSP spec requires. It doesn't close
// the connection first: the read loop would then fail on the closed stdin and
// main would report that as an error, racing this exit.
func (s *Server) handleExit(_ context.Context, _ jsonrpc2.Replier, _ jsonrpc2.Request) error {
	code := 1
	if s.shutdownReceived.Load() {
		code = 0
	}
	log.Printf("%s%s Exiting server with code %d", logging.LogTagLSP, logging.LogTagServer, code)
	s.exit(code)

	return nil
}

func (s *Server) showWindowMessage(ctx context.Context, messageType protocol.MessageType, message string) {
	params := &protocol.ShowMessageParams{Type: messageType, Message: message}
	if err := s.conn.Notify(ctx, protocol.MethodWindowShowMessage, params); err != nil {
		log.Printf("%s%s Failed to send window message: %v", logging.LogTagLSP, logging.LogTagServer, err)
	}
}

func (s *Server) publishDiagnostics(ctx context.Context, uri protocol.DocumentURI, diagnostics []protocol.Diagnostic) {
	params := protocol.PublishDiagnosticsParams{
		URI:         uri,
		Diagnostics: utils.EnsureDiagnosticsArray(diagnostics),
	}

	if err := s.conn.Notify(ctx, protocol.MethodTextDocumentPublishDiagnostics, params); err != nil {
		log.Printf("%s%s Failed to publish diagnostics: %v", logging.LogTagLSP, logging.LogTagServer, err)
	}
}

func (s *Server) scheduleDiagnostics(uri protocol.DocumentURI) {
	s.diagMu.Lock()

	if timer, exists := s.diagTimers[uri]; exists {
		timer.Stop()
	}

	gen := s.nextGenerationLocked(uri)

	s.diagTimers[uri] = time.AfterFunc(diagnosticsDebounceInterval, func() {
		s.diagMu.Lock()
		delete(s.diagTimers, uri)
		s.diagMu.Unlock()

		s.runDiagnostics(uri, gen)
	})
	s.diagMu.Unlock()
}

// runDiagnostics analyzes uri and publishes the result unless a newer
// generation than gen has been scheduled for it in the meantime. It waits
// for a slot in analysisSem first, so a burst of scheduled files is worked
// through at most maxConcurrentAnalyses at a time.
//
// If any provider timed out, nothing is published for uri: providers'
// results are merged into one publish per file, so publishing what did
// finish would also erase the timed-out providers' previous diagnostics and
// make the file look cleaner than it is. The client keeps showing the last
// complete result and the user is warned instead.
func (s *Server) runDiagnostics(uri protocol.DocumentURI, gen uint64) {
	// Wait for a slot before starting the timed run, so time spent queued
	// behind other files doesn't eat into this file's diagnosticsTimeout.
	s.analysisSem <- struct{}{}
	defer func() { <-s.analysisSem }()

	// A newer request may have arrived (or the document closed) while we
	// waited for a slot; don't spend a tool run on a result that would be
	// discarded anyway.
	ctx, cancel, ok := s.beginDiagnosticsRun(uri, gen)
	if !ok {
		return
	}
	defer s.finishDiagnosticsRun(uri, gen, cancel)

	filePath := utils.URIToPath(uri)
	seq := s.analysisSeq.Add(1)
	results, timedOut := s.collectDiagnostics(ctx, filePath)

	if !s.isCurrentGeneration(uri, gen) {
		return
	}

	if len(timedOut) > 0 {
		s.reportDiagnosticsTimeout(filePath, timedOut)
		return
	}

	s.publishMu.Lock()
	defer s.publishMu.Unlock()
	// Check again: the document may have been closed or its run superseded
	// while waiting for the lock.
	if !s.isCurrentGeneration(uri, gen) {
		return
	}
	s.publishDiagnostics(context.Background(), uri, s.storeRunResults(uri, seq, results))
}

func (s *Server) isCurrentGeneration(uri protocol.DocumentURI, gen uint64) bool {
	s.diagMu.Lock()
	defer s.diagMu.Unlock()
	return s.isCurrentGenerationLocked(uri, gen)
}

// isCurrentGenerationLocked reports whether gen is uri's latest scheduled
// generation. A URI without an entry (never scheduled, closed since, or whose
// latest run has finished) has no current generation. The caller must hold
// diagMu.
func (s *Server) isCurrentGenerationLocked(uri protocol.DocumentURI, gen uint64) bool {
	current, exists := s.diagGen[uri]
	return exists && current == gen
}

// nextGenerationLocked makes a fresh generation uri's current one and returns
// it. Generations come from the server-wide diagGenSeq rather than a per-URI
// count, so dropping uri's entry on close and scheduling it again on reopen
// can't hand out a generation an older, still in-flight run captured. The
// caller must hold diagMu.
func (s *Server) nextGenerationLocked(uri protocol.DocumentURI) uint64 {
	s.diagGenSeq++
	s.diagGen[uri] = s.diagGenSeq
	return s.diagGenSeq
}

func (s *Server) scheduleDiagnosticsPriority(uri protocol.DocumentURI) {
	s.diagMu.Lock()

	if timer, exists := s.diagTimers[uri]; exists {
		timer.Stop()
		delete(s.diagTimers, uri)
	}

	gen := s.nextGenerationLocked(uri)
	s.diagMu.Unlock()

	go s.runDiagnostics(uri, gen)
}

// formatDocument runs the document formatting request for params in its own
// goroutine and replies exactly once. Formatting is a request/response
// exchange, so it is deliberately not debounced: dropping a request would
// leave the client waiting on a reply that never comes. Concurrent requests
// for the same document each get their own reply; the client applies
// whichever it receives.
//
// A provider failure (tool error, timeout, stopped container, diff that does
// not apply) still gets an empty edit list, not an error reply, and is
// reported with window/showMessage like diagnostics failures are: format on
// save sends this request on every save, and clients differ on error replies
// to it (some block or nag the save flow), while showMessage behaves the same
// everywhere. Every failure is reported, without the dampening diagnostics
// timeouts get, because each request is a user action (a format command or a
// save) whose silent no-op is exactly what the user would otherwise see. A
// request the client cancelled is not a failure and is not reported. An
// unreadable file is different: there is no document to format, so that
// request is answered with an error.
func (s *Server) formatDocument(ctx context.Context, reply jsonrpc2.Replier, params protocol.DocumentFormattingParams) {
	uri := params.TextDocument.URI

	go func() {
		filePath := utils.URIToPath(uri)

		file, ok := s.projectFile(filePath, "formatting")
		if !ok {
			_ = reply(ctx, []protocol.TextEdit{}, nil)
			return
		}

		content, exists := s.getDocumentContent(uri)
		if !exists {
			fileContent, err := os.ReadFile(filePath)
			if err != nil {
				_ = reply(ctx, nil, fmt.Errorf("failed to read file: %w", err))
				return
			}
			content = string(fileContent)
		}

		formattingProviders := s.loadFormattingProviders()
		if len(formattingProviders) == 0 {
			_ = reply(ctx, []protocol.TextEdit{}, nil)
			return
		}

		// The list is in preference order; the others were reported as
		// ignored when it was loaded.
		provider := formattingProviders[0]
		formattedContent, err := provider.Format(ctx, file, content)
		if err != nil {
			if errors.Is(ctx.Err(), context.Canceled) {
				// The client cancelled the request ($/cancelRequest): it no
				// longer wants the result, so there is nothing to tell it.
				log.Printf("%s%s Formatting %s cancelled by the client: %v", logging.LogTagLSP, logging.LogTagServer, file.RelativePath, err)
			} else {
				message := fmt.Sprintf("Formatting %s with %s failed: %v", file.RelativePath, provider.Name(), err)
				log.Printf("%s%s %s", logging.LogTagLSP, logging.LogTagServer, message)
				s.showWindowMessage(context.Background(), protocol.MessageTypeError, message)
			}
			_ = reply(ctx, []protocol.TextEdit{}, nil)
			return
		}

		_ = reply(ctx, fullDocumentEdit(content, formattedContent), nil)
	}()
}

// fullDocumentEdit returns a single TextEdit replacing all of content with
// formatted, or no edits when the two are identical. The end position is
// counted in UTF-16 code units, the LSP default (no positionEncoding is
// negotiated).
func fullDocumentEdit(content, formatted string) []protocol.TextEdit {
	if formatted == content {
		return []protocol.TextEdit{}
	}

	lines := strings.Split(content, "\n")
	endLine := uint32(len(lines) - 1)
	endCharacter := utils.UTF16Length(lines[len(lines)-1])

	return []protocol.TextEdit{
		{
			Range: protocol.Range{
				Start: protocol.Position{Line: 0, Character: 0},
				End:   protocol.Position{Line: endLine, Character: endCharacter},
			},
			NewText: formatted,
		},
	}
}

func (s *Server) loadDiagnosticsProviders() []diagnostics.DiagnosticsProvider {
	// Return cached providers if already initialized
	if s.diagnosticsProviders != nil {
		return s.diagnosticsProviders
	}

	// Collect enabled provider ids in a stable order so the resulting slice
	// (and thus diagnostics ordering) doesn't depend on map iteration.
	ids := make([]string, 0, len(s.serverConfig.DiagnosticsProviders))
	for id, providerConfig := range s.serverConfig.DiagnosticsProviders {
		if providerConfig.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Strings(ids)

	// Each provider's construction validates its container and binary with
	// docker calls (or a local command) that can take seconds or time out.
	// This runs from the initialize handler, which blocks the whole JSON-RPC
	// loop, so validate all providers concurrently instead of one after
	// another.
	type result struct {
		provider diagnostics.DiagnosticsProvider
		err      error
	}
	results := make([]result, len(ids))
	var wg sync.WaitGroup
	for i, id := range ids {
		wg.Add(1)
		go func(i int, id string) {
			defer wg.Done()
			provider, err := diagnostics.NewDiagnosticsProvider(id, s.serverConfig.DiagnosticsProviders[id])
			results[i] = result{provider: provider, err: err}
		}(i, id)
	}
	wg.Wait()

	providers := []diagnostics.DiagnosticsProvider{}
	for i, r := range results {
		if r.err != nil {
			s.showWindowMessage(context.Background(), protocol.MessageTypeError, fmt.Sprintf("%v", r.err))
			continue
		}
		where := "locally in " + s.serverConfig.ProjectRoot
		if providerConfig := s.serverConfig.DiagnosticsProviders[ids[i]]; !providerConfig.IsLocal() {
			where = "in container " + providerConfig.Container
		}
		log.Printf("%s%s Provider %s runs %s", logging.LogTagLSP, logging.LogTagServer, ids[i], where)
		providers = append(providers, r.provider)
	}

	// Cache and return
	s.diagnosticsProviders = providers
	return s.diagnosticsProviders
}

// isIgnoredPath reports whether filePath is in a directory whose files are
// never analyzed.
func isIgnoredPath(filePath string) bool {
	return strings.Contains(filePath, "/vendor/") || strings.Contains(filePath, "/var/cache/")
}

// collectDiagnostics runs every provider on filePath concurrently under ctx
// and returns their diagnostics by provider id. It also returns the names of providers that
// were cut short by ctx's deadline (sorted); their partial results are
// dropped and they are not reported as failures here, since the caller
// decides what a timeout means for the file. A file outside the project root
// gets no diagnostics, without running any provider.
func (s *Server) collectDiagnostics(ctx context.Context, filePath string) (map[string][]protocol.Diagnostic, []string) {
	diags := make(map[string][]protocol.Diagnostic)
	var timedOut []string

	if isIgnoredPath(filePath) {
		return diags, nil
	}

	file, ok := s.projectFile(filePath, "diagnostics")
	if !ok {
		return diags, nil
	}

	providers := s.loadDiagnosticsProviders()
	if len(providers) == 0 {
		return diags, nil
	}

	var wg sync.WaitGroup
	var mu sync.Mutex

	wg.Add(len(providers))
	for _, provider := range providers {
		p := provider
		go func() {
			defer wg.Done()

			providerDiagnostics, err := p.Analyze(ctx, file)

			switch {
			case providerTimedOut(ctx, err):
				log.Printf("%s%s Diagnostics provider %s timed out on %s: %v", logging.LogTagLSP, logging.LogTagServer, p.Name(), filePath, err)
				mu.Lock()
				timedOut = append(timedOut, p.Name())
				mu.Unlock()
				return
			case ctx.Err() != nil:
				// Cancelled by us (superseded run, closed document): stay
				// silent; the caller discards the result.
			default:
				s.clearTimeoutReported(p.Name())
				if err != nil {
					s.showWindowMessage(ctx, protocol.MessageTypeError, fmt.Sprintf("Diagnostics provider %s failed: %v", p.Name(), err))
				}
				// Fall through: a provider may return partial results with its error.
			}

			mu.Lock()
			diags[p.Id()] = providerDiagnostics
			mu.Unlock()
		}()
	}
	wg.Wait()

	sort.Strings(timedOut)
	return diags, timedOut
}

// projectFile resolves filePath against the project root the config was
// loaded from. Tools run with that root as their working directory, so a file
// outside it can't be handed to them: ok is false and the skip is only logged
// (purpose names what is skipped), since such files are routinely opened
// (other checkouts, stubs, go-to-definition targets) and are not an error the
// user needs to see.
func (s *Server) projectFile(filePath, purpose string) (diagnostics.File, bool) {
	rel, ok := utils.RelativeToRoot(s.serverConfig.ProjectRoot, filePath)
	if !ok {
		log.Printf("%s%s Skipping %s for %s: not inside the project root %q", logging.LogTagLSP, logging.LogTagServer, purpose, filePath, s.serverConfig.ProjectRoot)
		return diagnostics.File{}, false
	}
	return diagnostics.File{Path: filePath, RelativePath: rel}, true
}

// providerTimedOut reports whether a provider's Analyze, which returned err
// under ctx, was cut short by ctx's deadline rather than finishing or being
// cancelled by us. Providers surface a timeout in different ways: a wrapped
// context.DeadlineExceeded ("command cancelled: ..."), partial results with no
// error (php-cs-fixer's per-rule passes only log their failures), or - when the
// `timeout` around the tool wins the race against our deadline - an ordinary
// tool failure such as exit 124 just before the deadline.
func providerTimedOut(ctx context.Context, err error) bool {
	ctxErr := ctx.Err()
	switch {
	case errors.Is(ctxErr, context.Canceled):
		return false
	case errors.Is(ctxErr, context.DeadlineExceeded), errors.Is(err, context.DeadlineExceeded):
		return true
	case err != nil:
		deadline, ok := ctx.Deadline()
		return ok && time.Until(deadline) < diagnosticsDeadlineGrace
	default:
		return false
	}
}

// reportDiagnosticsTimeout warns the user that providers timed out on
// filePath and that its diagnostics were left as they were. Each provider is
// reported once until it next finishes within the timeout, so a consistently
// slow tool doesn't raise a message on every save, or for every file of a
// bulk re-analysis such as after a branch switch.
func (s *Server) reportDiagnosticsTimeout(filePath string, providers []string) {
	s.timeoutMu.Lock()
	var unreported []string
	for _, name := range providers {
		if !s.timeoutReported[name] {
			s.timeoutReported[name] = true
			unreported = append(unreported, name)
		}
	}
	s.timeoutMu.Unlock()

	if len(unreported) == 0 {
		return
	}

	displayPath := filePath
	if rel, ok := utils.RelativeToRoot(s.serverConfig.ProjectRoot, filePath); ok {
		displayPath = rel
	}

	subject, pronoun := "provider "+unreported[0], "it finishes"
	if len(unreported) > 1 {
		subject, pronoun = "providers "+strings.Join(unreported, ", "), "they finish"
	}
	s.showWindowMessage(context.Background(), protocol.MessageTypeWarning, fmt.Sprintf(
		"Diagnostics %s timed out after %v on %s; the file's previous diagnostics were left unchanged. Further timeouts are not reported until %s in time again.",
		subject, s.diagnosticsTimeout, displayPath, pronoun,
	))
}

func (s *Server) clearTimeoutReported(provider string) {
	s.timeoutMu.Lock()
	defer s.timeoutMu.Unlock()
	delete(s.timeoutReported, provider)
}

// loadFormattingProviders loads the formatting providers once and returns
// them, most preferred first (see formatting.LoadFormattingProviders). When
// several providers have formatting enabled, the user is told once which one
// formats and which are ignored. Safe for concurrent use.
func (s *Server) loadFormattingProviders() []formatting.FormattingProvider {
	s.formattingOnce.Do(func() {
		// Already set (e.g. installed by tests): keep it.
		if s.formattingProviders != nil {
			return
		}

		providers := formatting.LoadFormattingProviders(s.serverConfig.DiagnosticsProviders)
		s.formattingProviders = providers

		if len(providers) > 1 {
			ignored := make([]string, 0, len(providers)-1)
			for _, p := range providers[1:] {
				ignored = append(ignored, p.Id())
			}
			message := fmt.Sprintf(
				"Formatting is enabled for several providers; formatting with %s and ignoring %s. Set format.enabled on only one provider to silence this.",
				providers[0].Id(), strings.Join(ignored, ", "),
			)
			log.Printf("%s%s %s", logging.LogTagLSP, logging.LogTagServer, message)
			s.showWindowMessage(context.Background(), protocol.MessageTypeWarning, message)
		}
	})

	return s.formattingProviders
}

func (s *Server) handleDocumentFormatting(ctx context.Context, reply jsonrpc2.Replier, req jsonrpc2.Request) error {
	var params protocol.DocumentFormattingParams
	if err := json.Unmarshal(req.Params(), &params); err != nil {
		log.Printf("%s%s Error unmarshaling document formatting params: %v", logging.LogTagLSP, logging.LogTagServer, err)
		return reply(ctx, nil, invalidParamsError(req.Method(), err))
	}

	s.formatDocument(ctx, reply, params)
	return nil
}
