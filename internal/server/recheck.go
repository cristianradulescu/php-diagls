package server

import (
	"context"
	"fmt"
	"log"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
	"github.com/cristianradulescu/php-diagls/internal/logging"
	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

// recheckDelay is how long the open documents are left alone after a save or
// reload before they are re-checked, so a burst (saving all buffers, a branch
// switch reloading them one by one) ends in one re-check.
const recheckDelay = time.Second

// recheckState is the pending re-check of the open documents.
type recheckState struct {
	delay time.Duration

	// runMu is held for a whole re-check. A running one isn't cancelled by a
	// newer one, which waits instead: for a tool in a container, cancelling
	// only detaches from it, and it would keep running next to its successor.
	runMu sync.Mutex

	mu    sync.Mutex
	timer *time.Timer
	// gen identifies the latest scheduled re-check; older ones do nothing.
	gen uint64
	// failureReported holds the names of providers whose failure to re-check
	// the user has been told about, until they next succeed.
	failureReported map[string]bool
}

// recheckedDocument is an open document taking part in a re-check, with the
// content it had when the re-check started.
type recheckedDocument struct {
	uri     protocol.DocumentURI
	doc     *document
	content string
	file    diagnostics.File
}

func (s *Server) handleRefreshCommand(ctx context.Context, reply jsonrpc2.Replier) error {
	// The user asked for it, so a failure is worth a message again.
	s.recheck.mu.Lock()
	clear(s.recheck.failureReported)
	s.recheck.mu.Unlock()

	s.scheduleRecheck("", 0)

	return reply(ctx, nil, nil)
}

// scheduleRecheck re-checks the open documents after delay, with the providers
// whose result for a file depends on other files (diagnostics.BatchAnalyzer).
// It replaces a re-check that hasn't started yet.
//
// justSaved, if not empty, is left out: its own run started after the save,
// so it has seen everything a re-check would.
func (s *Server) scheduleRecheck(justSaved protocol.DocumentURI, delay time.Duration) {
	if len(s.batchAnalyzers()) == 0 {
		return
	}

	s.recheck.mu.Lock()
	defer s.recheck.mu.Unlock()

	if s.recheck.timer != nil {
		s.recheck.timer.Stop()
	}
	s.recheck.gen++
	gen := s.recheck.gen
	s.recheck.timer = time.AfterFunc(delay, func() { s.runRecheck(gen, justSaved) })
}

// batchAnalyzers returns the providers a re-check runs.
func (s *Server) batchAnalyzers() []diagnostics.BatchAnalyzer {
	var analyzers []diagnostics.BatchAnalyzer
	for _, provider := range s.loadDiagnosticsProviders() {
		if analyzer, ok := provider.(diagnostics.BatchAnalyzer); ok && analyzer.AnalyzesAcrossFiles() {
			analyzers = append(analyzers, analyzer)
		}
	}
	return analyzers
}

// runRecheck runs the re-check numbered gen, unless a newer one is scheduled.
// Each provider analyzes all documents in one tool run. One that fails or
// times out leaves its previous diagnostics in place.
func (s *Server) runRecheck(gen uint64, justSaved protocol.DocumentURI) {
	s.recheck.runMu.Lock()
	defer s.recheck.runMu.Unlock()

	s.analysisSem <- struct{}{}
	defer func() { <-s.analysisSem }()

	s.recheck.mu.Lock()
	superseded := gen != s.recheck.gen
	s.recheck.mu.Unlock()
	if superseded {
		return
	}

	docs := s.documentsToRecheck(justSaved)
	if len(docs) == 0 {
		return
	}
	files := make([]diagnostics.File, len(docs))
	for i, d := range docs {
		files[i] = d.file
	}
	log.Printf("%s%s Re-checking %d open file(s)", logging.LogTagLSP, logging.LogTagServer, len(files))

	seq := s.analysisSeq.Add(1)
	ctx, cancel := context.WithTimeout(context.Background(), s.diagnosticsTimeout)
	defer cancel()

	analyzers := s.batchAnalyzers()
	results := make([]map[string][]protocol.Diagnostic, len(analyzers))
	var wg sync.WaitGroup
	for i, analyzer := range analyzers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			diags, err := analyzer.AnalyzeBatch(ctx, files)
			if providerTimedOut(ctx, err) {
				err = fmt.Errorf("timed out after %v", s.diagnosticsTimeout)
			}
			s.reportRecheckOutcome(analyzer.Name(), err)
			if err == nil {
				results[i] = diags
			}
		}()
	}
	wg.Wait()

	for _, d := range docs {
		byProvider := make(map[string][]protocol.Diagnostic)
		for i, analyzer := range analyzers {
			if diags, analyzed := results[i][d.file.Path]; analyzed {
				byProvider[analyzer.Id()] = diags
			}
		}
		if len(byProvider) > 0 {
			s.publishRecheck(d, seq, byProvider)
		}
	}
}

// documentsToRecheck returns the open documents to re-check, ordered by path.
// The tools read files from disk, so a document whose buffer differs from it
// (unsaved edits, a deleted file) is left out: the diagnostics would be on the
// wrong lines, and saving it runs its own analysis anyway.
func (s *Server) documentsToRecheck(justSaved protocol.DocumentURI) []recheckedDocument {
	var open []recheckedDocument
	s.docMu.RLock()
	for uri, doc := range s.documents {
		if uri != justSaved {
			open = append(open, recheckedDocument{uri: uri, doc: doc, content: doc.content})
		}
	}
	s.docMu.RUnlock()

	var docs []recheckedDocument
	for _, d := range open {
		filePath := utils.URIToPath(d.uri)
		if isIgnoredPath(filePath) {
			continue
		}
		file, ok := s.projectFile(filePath, "re-check")
		if !ok {
			continue
		}
		if onDisk, err := os.ReadFile(filePath); err != nil || string(onDisk) != d.content {
			continue
		}
		d.file = file
		docs = append(docs, d)
	}

	sort.Slice(docs, func(i, j int) bool { return docs[i].file.Path < docs[j].file.Path })
	return docs
}

// publishRecheck stores what the re-check numbered seq found for d and
// publishes it together with the other providers' diagnostics. It does nothing
// if d was closed, reloaded or edited since the re-check started. Before d's
// first own run has finished the result is only stored, for that run to use.
func (s *Server) publishRecheck(d recheckedDocument, seq uint64, results map[string][]protocol.Diagnostic) {
	s.publishMu.Lock()
	defer s.publishMu.Unlock()

	s.docMu.Lock()
	if s.documents[d.uri] != d.doc || d.doc.content != d.content {
		s.docMu.Unlock()
		return
	}
	d.doc.storeResults(seq, results)
	analysed := d.doc.analysed
	merged := s.mergedResultsLocked(d.doc)
	s.docMu.Unlock()

	if analysed {
		s.publishDiagnostics(context.Background(), d.uri, merged)
	}
}

// reportRecheckOutcome warns the user when a provider couldn't re-check the
// open documents (err), once until it next succeeds: re-checks run on their
// own after a save, and a broken tool already fails visibly for the saved file.
func (s *Server) reportRecheckOutcome(provider string, err error) {
	s.recheck.mu.Lock()
	alreadyReported := s.recheck.failureReported[provider]
	if err == nil {
		delete(s.recheck.failureReported, provider)
	} else {
		s.recheck.failureReported[provider] = true
	}
	s.recheck.mu.Unlock()

	if err == nil {
		return
	}
	log.Printf("%s%s Re-checking the open files with %s failed: %v", logging.LogTagLSP, logging.LogTagServer, provider, err)
	if !alreadyReported {
		s.showWindowMessage(context.Background(), protocol.MessageTypeWarning, fmt.Sprintf(
			"Re-checking the other open files with %s failed: %v. Their previous diagnostics were left unchanged. Further failures are not reported until it succeeds again.",
			provider, err,
		))
	}
}
