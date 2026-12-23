package server

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
	"go.lsp.dev/protocol"
)

// fakeBatchProvider is a scriptable BatchAnalyzer that records the files (base
// names) of each batch.
type fakeBatchProvider struct {
	fakeProvider
	perFileOnly bool
	batch       func(ctx context.Context, files []diagnostics.File) (map[string][]protocol.Diagnostic, error)

	mu      sync.Mutex
	batches [][]string
}

func (p *fakeBatchProvider) AnalyzesAcrossFiles() bool { return !p.perFileOnly }

func (p *fakeBatchProvider) AnalyzeBatch(ctx context.Context, files []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
	names := make([]string, len(files))
	for i, f := range files {
		names[i] = filepath.Base(f.Path)
	}
	p.mu.Lock()
	p.batches = append(p.batches, names)
	p.mu.Unlock()
	return p.batch(ctx, files)
}

func (p *fakeBatchProvider) seen() [][]string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.batches)
}

func batchOf(message string) func(context.Context, []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
	return func(_ context.Context, files []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
		out := make(map[string][]protocol.Diagnostic)
		for _, f := range files {
			out[f.Path] = []protocol.Diagnostic{diag(2, message)}
		}
		return out, nil
	}
}

func analyzeAs(message string) func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
	return func(context.Context, diagnostics.File) ([]protocol.Diagnostic, error) {
		return []protocol.Diagnostic{diag(1, message)}, nil
	}
}

// newRecheckServer returns a server with a per-file provider ("fixer") and a
// batch one ("stan"), and a short re-check delay.
func newRecheckServer(t *testing.T) (*Server, *fakeConn, *fakeBatchProvider) {
	t.Helper()
	stan := &fakeBatchProvider{fakeProvider: fakeProvider{id: "stan", analyze: analyzeAs("stan own")}, batch: batchOf("stan batch")}
	s, conn := newTestServer(t, &fakeProvider{id: "fixer", analyze: analyzeAs("fixer")}, stan)
	s.recheck.delay = 40 * time.Millisecond
	return s, conn, stan
}

func writeFile(t *testing.T, uri protocol.DocumentURI, content string) {
	t.Helper()
	path := strings.TrimPrefix(string(uri), "file://")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func didOpen(t *testing.T, s *Server, uri protocol.DocumentURI, content string) {
	t.Helper()
	notify(t, s, protocol.MethodTextDocumentDidOpen, protocol.DidOpenTextDocumentParams{
		TextDocument: protocol.TextDocumentItem{URI: uri, Text: content},
	})
}

func didClose(t *testing.T, s *Server, uri protocol.DocumentURI) {
	t.Helper()
	notify(t, s, protocol.MethodTextDocumentDidClose, protocol.DidCloseTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}

func didChange(t *testing.T, s *Server, uri protocol.DocumentURI, content string) {
	t.Helper()
	notify(t, s, protocol.MethodTextDocumentDidChange, protocol.DidChangeTextDocumentParams{
		TextDocument:   protocol.VersionedTextDocumentIdentifier{TextDocumentIdentifier: protocol.TextDocumentIdentifier{URI: uri}},
		ContentChanges: []protocol.TextDocumentContentChangeEvent{{Text: content}},
	})
}

// save changes uri's buffer to content, writes it and sends didSave.
func save(t *testing.T, s *Server, uri protocol.DocumentURI, content string) {
	t.Helper()
	didChange(t, s, uri, content)
	writeFile(t, uri, content)
	notify(t, s, protocol.MethodTextDocumentDidSave, protocol.DidSaveTextDocumentParams{
		TextDocument: protocol.TextDocumentIdentifier{URI: uri},
	})
}

func refresh(t *testing.T, s *Server) {
	t.Helper()
	r := newReply()
	call(t, s, protocol.MethodWorkspaceExecuteCommand, protocol.ExecuteCommandParams{Command: "php-diagls/refresh"}, r)
	if r.calls != 1 || r.err != nil {
		t.Fatalf("refresh should reply cleanly, got calls=%d err=%v", r.calls, r.err)
	}
}

// openAnalysed writes and opens the files and waits for their own runs.
func openAnalysed(t *testing.T, s *Server, conn *fakeConn, uris ...protocol.DocumentURI) {
	t.Helper()
	for _, uri := range uris {
		writeFile(t, uri, "<?php")
		didOpen(t, s, uri, "<?php")
	}
	conn.waitFor(t, 3*time.Second, func() bool {
		return !slices.ContainsFunc(uris, func(uri protocol.DocumentURI) bool { return len(conn.published(uri)) == 0 })
	})
}

func lastPublished(conn *fakeConn, uri protocol.DocumentURI) string {
	pubs := conn.published(uri)
	if len(pubs) == 0 {
		return "(none)"
	}
	var messages []string
	for _, d := range pubs[len(pubs)-1].Diagnostics {
		messages = append(messages, d.Message)
	}
	return strings.Join(messages, ", ")
}

func TestRecheck_Triggers(t *testing.T) {
	for _, tc := range []struct {
		name string
		act  func(t *testing.T, s *Server, dir string)
		want [][]string
	}{
		{
			name: "save re-checks the other open files",
			act:  func(t *testing.T, s *Server, dir string) { save(t, s, fileURI(dir, "b.php"), "<?php //1") },
			want: [][]string{{"a.php", "c.php"}},
		},
		{
			name: "saves in a row end in one re-check, without the last saved file",
			act: func(t *testing.T, s *Server, dir string) {
				save(t, s, fileURI(dir, "a.php"), "<?php //1")
				save(t, s, fileURI(dir, "b.php"), "<?php //1")
			},
			want: [][]string{{"a.php", "c.php"}},
		},
		{
			name: "save without changes",
			act:  func(t *testing.T, s *Server, dir string) { save(t, s, fileURI(dir, "b.php"), "<?php") },
		},
		{
			name: "reload with new content re-checks every open file",
			act: func(t *testing.T, s *Server, dir string) {
				uri := fileURI(dir, "b.php")
				writeFile(t, uri, "<?php //disk")
				didClose(t, s, uri)
				didOpen(t, s, uri, "<?php //disk")
			},
			want: [][]string{{"a.php", "b.php", "c.php"}},
		},
		{
			name: "reload with the same content",
			act: func(t *testing.T, s *Server, dir string) {
				didClose(t, s, fileURI(dir, "b.php"))
				didOpen(t, s, fileURI(dir, "b.php"), "<?php")
			},
		},
		{
			name: "opening another file",
			act: func(t *testing.T, s *Server, dir string) {
				writeFile(t, fileURI(dir, "d.php"), "<?php")
				didOpen(t, s, fileURI(dir, "d.php"), "<?php")
			},
		},
		{
			name: "refresh command re-checks every open file",
			act:  func(t *testing.T, s *Server, _ string) { refresh(t, s) },
			want: [][]string{{"a.php", "b.php", "c.php"}},
		},
		{
			name: "files with unsaved edits, deleted, ignored or outside the root are left out",
			act: func(t *testing.T, s *Server, dir string) {
				didChange(t, s, fileURI(dir, "a.php"), "<?php //unsaved")
				if err := os.Remove(filepath.Join(dir, "c.php")); err != nil {
					t.Fatal(err)
				}
				for _, uri := range []protocol.DocumentURI{fileURI(dir, "vendor/v.php"), fileURI(t.TempDir(), "other.php")} {
					writeFile(t, uri, "<?php")
					didOpen(t, s, uri, "<?php")
				}
				refresh(t, s)
			},
			want: [][]string{{"b.php"}},
		},
		{
			name: "closed files are left out",
			act: func(t *testing.T, s *Server, dir string) {
				didClose(t, s, fileURI(dir, "a.php"))
				save(t, s, fileURI(dir, "b.php"), "<?php //1")
			},
			want: [][]string{{"c.php"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			s, conn, stan := newRecheckServer(t)
			s.serverConfig.ProjectRoot = dir
			openAnalysed(t, s, conn, fileURI(dir, "a.php"), fileURI(dir, "b.php"), fileURI(dir, "c.php"))

			tc.act(t, s, dir)
			time.Sleep(5 * s.recheck.delay)

			got := stan.seen()
			if len(got) != len(tc.want) || !slices.EqualFunc(got, tc.want, slices.Equal) {
				t.Errorf("batches: got %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRecheck_SkippedWithoutCrossFileProvider(t *testing.T) {
	dir := t.TempDir()
	s, conn, stan := newRecheckServer(t)
	stan.perFileOnly = true
	openAnalysed(t, s, conn, fileURI(dir, "a.php"), fileURI(dir, "b.php"))

	save(t, s, fileURI(dir, "b.php"), "<?php //1")
	refresh(t, s)
	time.Sleep(5 * s.recheck.delay)

	if got := stan.seen(); len(got) != 0 {
		t.Errorf("expected no batch, got %v", got)
	}
}

func TestRecheck_KeepsOtherProvidersDiagnostics(t *testing.T) {
	dir := t.TempDir()
	a := fileURI(dir, "a.php")
	s, conn, _ := newRecheckServer(t)
	openAnalysed(t, s, conn, a)
	if got := lastPublished(conn, a); got != "fixer, stan own" {
		t.Fatalf("own run published %q", got)
	}

	refresh(t, s)
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(a)) == 2 })

	if got := lastPublished(conn, a); got != "fixer, stan batch" {
		t.Errorf("re-check should replace only its provider's diagnostics, published %q", got)
	}
}

func TestRecheck_FailureKeepsDiagnosticsAndWarnsOnce(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func(ctx context.Context) error
		want string
	}{
		{name: "tool failure", fail: func(context.Context) error { return errors.New("bad config") }, want: "bad config"},
		{name: "timeout", fail: func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }, want: "timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			a, b := fileURI(dir, "a.php"), fileURI(dir, "b.php")
			s, conn, stan := newRecheckServer(t)
			openAnalysed(t, s, conn, a, b)
			stan.batch = func(ctx context.Context, _ []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
				return nil, tc.fail(ctx)
			}
			if tc.want == "timed out" {
				s.diagnosticsTimeout = 50 * time.Millisecond
			}

			save(t, s, b, "<?php //1")
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.messages()) == 1 })
			if msg := conn.messages()[0]; !strings.Contains(msg, "stan") || !strings.Contains(msg, tc.want) {
				t.Errorf("message should name the provider and the cause, got %q", msg)
			}

			save(t, s, b, "<?php //2")
			conn.waitFor(t, 3*time.Second, func() bool { return len(stan.seen()) == 2 })
			time.Sleep(100 * time.Millisecond)
			if msgs := conn.messages(); len(msgs) != 1 {
				t.Errorf("a repeated failure should not be reported again, got %v", msgs)
			}
			if n := len(conn.published(a)); n != 1 {
				t.Errorf("a failed re-check must not publish, got %d publishes", n)
			}

			// An explicit refresh reports it again.
			refresh(t, s)
			conn.waitFor(t, 3*time.Second, func() bool { return len(conn.messages()) == 2 })
		})
	}
}

// What happens to a document while its re-check is running decides whether
// the re-check's result is still worth anything.
func TestRecheck_ResultAgainstNewerState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		during func(t *testing.T, s *Server, conn *fakeConn, uri protocol.DocumentURI)
		want   string
	}{
		{
			name: "newer own run wins",
			during: func(t *testing.T, s *Server, conn *fakeConn, uri protocol.DocumentURI) {
				s.scheduleDiagnosticsPriority(uri)
				conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(uri)) == 2 })
			},
			want: "fixer, stan own",
		},
		{
			name: "edited meanwhile",
			during: func(t *testing.T, s *Server, _ *fakeConn, uri protocol.DocumentURI) {
				didChange(t, s, uri, "<?php //edited")
			},
			want: "fixer, stan own",
		},
		{
			name:   "closed meanwhile",
			during: func(t *testing.T, s *Server, _ *fakeConn, uri protocol.DocumentURI) { didClose(t, s, uri) },
			want:   "",
		},
		{
			name: "deleted on disk meanwhile",
			during: func(t *testing.T, s *Server, _ *fakeConn, uri protocol.DocumentURI) {
				notify(t, s, protocol.MethodWorkspaceDidChangeWatchedFiles, protocol.DidChangeWatchedFilesParams{
					Changes: []*protocol.FileEvent{{URI: uri, Type: protocol.FileChangeTypeDeleted}},
				})
			},
			want: "",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			a := fileURI(t.TempDir(), "a.php")
			s, conn, stan := newRecheckServer(t)
			openAnalysed(t, s, conn, a)
			started, release := make(chan struct{}), make(chan struct{})
			stan.batch = func(ctx context.Context, files []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
				close(started)
				<-release
				return batchOf("stan batch")(ctx, files)
			}

			refresh(t, s)
			<-started
			tc.during(t, s, conn, a)
			close(release)
			time.Sleep(100 * time.Millisecond)

			if got := lastPublished(conn, a); got != tc.want {
				t.Errorf("last publish: got %q, want %q", got, tc.want)
			}
		})
	}
}

// An own run that started before the re-check but finishes after it must not
// bring back the older result, and until a document's first own run is done a
// re-check has nothing complete to publish.
func TestRecheck_OlderOwnRunKeepsNewerRecheck(t *testing.T) {
	a := fileURI(t.TempDir(), "a.php")
	s, conn, stan := newRecheckServer(t)
	started, release := make(chan struct{}), make(chan struct{})
	stan.analyze = func(ctx context.Context, f diagnostics.File) ([]protocol.Diagnostic, error) {
		close(started)
		<-release
		return analyzeAs("stan own")(ctx, f)
	}
	writeFile(t, a, "<?php")
	didOpen(t, s, a, "<?php")
	<-started

	refresh(t, s)
	conn.waitFor(t, 3*time.Second, func() bool { return len(stan.seen()) == 1 })
	time.Sleep(50 * time.Millisecond)
	if got := lastPublished(conn, a); got != "(none)" {
		t.Errorf("re-check published %q before the first own run finished", got)
	}

	close(release)
	conn.waitFor(t, 3*time.Second, func() bool { return len(conn.published(a)) == 1 })
	if got := lastPublished(conn, a); got != "fixer, stan batch" {
		t.Errorf("got %q, want the newer re-check's result", got)
	}
}

// Re-checks don't overlap: those requested while one is running are done
// after it, as one.
func TestRecheck_OneAtATime(t *testing.T) {
	a := fileURI(t.TempDir(), "a.php")
	s, conn, stan := newRecheckServer(t)
	openAnalysed(t, s, conn, a)
	release := make(chan struct{})
	stan.batch = func(ctx context.Context, files []diagnostics.File) (map[string][]protocol.Diagnostic, error) {
		<-release
		return batchOf("stan batch")(ctx, files)
	}

	refresh(t, s)
	conn.waitFor(t, 3*time.Second, func() bool { return len(stan.seen()) == 1 })
	for range 5 {
		refresh(t, s)
		time.Sleep(10 * time.Millisecond)
	}
	if n := len(stan.seen()); n != 1 {
		t.Errorf("%d re-checks started while one was running", n-1)
	}

	close(release)
	conn.waitFor(t, 3*time.Second, func() bool { return len(stan.seen()) == 2 })
	time.Sleep(100 * time.Millisecond)
	if n := len(stan.seen()); n != 2 {
		t.Errorf("expected the 5 requests to end in one re-check, got %d", n-1)
	}
}

func TestClosedDocumentsAreForgotten(t *testing.T) {
	dir := t.TempDir()
	s, _ := newTestServer(t)
	s.openDocument(fileURI(dir, "a.php"), "old")
	s.closeDocument(fileURI(dir, "a.php"))
	s.closed[fileURI(dir, "a.php")] = closedDocument{at: time.Now().Add(-2 * reloadWindow), saved: "old"}

	if s.openDocument(fileURI(dir, "a.php"), "new") {
		t.Error("a document reopened after reloadWindow is not a reload")
	}
	if len(s.closed) != 0 {
		t.Errorf("expected no closed documents to linger, got %v", s.closed)
	}
}
