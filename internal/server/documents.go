package server

import (
	"time"

	"go.lsp.dev/protocol"
)

// reloadWindow is how soon after its didClose a didOpen counts as a reload of
// the same document: Neovim sends the two back to back when it reads a file
// again that changed on disk ('autoread', :edit).
const reloadWindow = time.Second

// document is an open document.
type document struct {
	// content is the editor's buffer, as of the last sync.
	content string
	// saved is content as of the last open or save.
	saved string
	// results holds each provider's latest diagnostics, by provider id. A
	// publish replaces everything the client shows for the document, so a
	// re-check with some providers needs the others' results too.
	results map[string]providerResult
	// analysed is set once a run with all providers has finished; until then
	// results are incomplete and a re-check must not publish them.
	analysed bool
}

// providerResult is what a provider reported in the analysis numbered seq
// (see Server.analysisSeq).
type providerResult struct {
	seq         uint64
	diagnostics []protocol.Diagnostic
}

type closedDocument struct {
	at    time.Time
	saved string
}

// openDocument starts tracking uri with content. It reports whether this is a
// reload with new content: the file was changed outside the editor.
func (s *Server) openDocument(uri protocol.DocumentURI, content string) (reloaded bool) {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	s.pruneClosedLocked()
	previous, exists := s.closed[uri]
	delete(s.closed, uri)
	s.documents[uri] = &document{content: content, saved: content}

	return exists && previous.saved != content
}

func (s *Server) closeDocument(uri protocol.DocumentURI) {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	s.pruneClosedLocked()
	if doc, exists := s.documents[uri]; exists {
		s.closed[uri] = closedDocument{at: time.Now(), saved: doc.saved}
		delete(s.documents, uri)
	}
}

// pruneClosedLocked drops the documents closed too long ago to be reloaded.
// The caller must hold docMu.
func (s *Server) pruneClosedLocked() {
	for uri, doc := range s.closed {
		if time.Since(doc.at) > reloadWindow {
			delete(s.closed, uri)
		}
	}
}

func (s *Server) setDocumentContent(uri protocol.DocumentURI, content string) {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	if doc, exists := s.documents[uri]; exists {
		doc.content = content
		return
	}
	s.documents[uri] = &document{content: content}
}

func (s *Server) getDocumentContent(uri protocol.DocumentURI) (string, bool) {
	s.docMu.RLock()
	defer s.docMu.RUnlock()

	doc, exists := s.documents[uri]
	if !exists {
		return "", false
	}
	return doc.content, true
}

// markDocumentSaved records that uri's buffer was written to disk and reports
// whether that changed the file.
func (s *Server) markDocumentSaved(uri protocol.DocumentURI) (changed bool) {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	doc, exists := s.documents[uri]
	if !exists {
		return false
	}
	changed = doc.saved != doc.content
	doc.saved = doc.content
	return changed
}

// storeRunResults records what a run of all providers on uri reported and
// returns all of uri's diagnostics. A re-check that started after the run
// (seq) but finished before it has the newer result and is kept. A document
// that isn't open (watched-file events) is not tracked: its diagnostics are
// just the run's.
func (s *Server) storeRunResults(uri protocol.DocumentURI, seq uint64, results map[string][]protocol.Diagnostic) []protocol.Diagnostic {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	doc, exists := s.documents[uri]
	if !exists {
		doc = &document{}
	}
	doc.storeResults(seq, results)
	doc.analysed = true

	return s.mergedResultsLocked(doc)
}

// forgetResults drops uri's diagnostics, so that no re-check publishes them
// again.
func (s *Server) forgetResults(uri protocol.DocumentURI) {
	s.docMu.Lock()
	defer s.docMu.Unlock()

	if doc, exists := s.documents[uri]; exists {
		doc.results = nil
		doc.analysed = false
	}
}

// storeResults records the providers' results from the analysis numbered seq,
// except where there is one from a later analysis.
func (d *document) storeResults(seq uint64, results map[string][]protocol.Diagnostic) {
	if d.results == nil {
		d.results = make(map[string]providerResult, len(results))
	}
	for id, diags := range results {
		if d.results[id].seq < seq {
			d.results[id] = providerResult{seq: seq, diagnostics: diags}
		}
	}
}

// mergedResultsLocked returns all of doc's diagnostics, in provider order. The
// caller must hold docMu.
func (s *Server) mergedResultsLocked(doc *document) []protocol.Diagnostic {
	var merged []protocol.Diagnostic
	for _, provider := range s.loadDiagnosticsProviders() {
		merged = append(merged, doc.results[provider.Id()].diagnostics...)
	}
	return merged
}
