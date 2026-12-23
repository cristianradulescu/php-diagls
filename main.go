package main

import (
	"context"
	"errors"
	"flag"
	"io"
	"log"
	"os"

	"github.com/cristianradulescu/php-diagls/internal/logging"
	"github.com/cristianradulescu/php-diagls/internal/server"
	"go.lsp.dev/jsonrpc2"
	"go.lsp.dev/protocol"
)

func main() {
	// Many LSP clients pass --stdio to select the transport. It's the only
	// one this server speaks, so the flag is accepted and ignored.
	flag.Bool("stdio", false, "accepted for client compatibility; stdio is the only transport")
	allowLocal := flag.Bool("allow-local", false, "run the tools of providers without a container on this machine; a project's config picks the binary, so opening an untrusted project can then run its code")
	// Usage and flag errors must never reach stdout, which the LSP stream owns.
	// flag already defaults to stderr; set it explicitly so that stays true.
	flag.CommandLine.SetOutput(os.Stderr)
	flag.Parse()

	// LSP traffic owns stdout, so logs must never go there. log's default
	// writer is already stderr; set it explicitly so that stays true.
	log.SetOutput(os.Stderr)
	log.Printf("%s%s Starting PHP Diagnostics LSP server", logging.LogTagLSP, logging.LogTagMain)

	stream := jsonrpc2.NewStream(struct {
		io.Reader
		io.Writer
		io.Closer
	}{
		os.Stdin,  // Read from standard input.
		os.Stdout, // Write to standard output.
		os.Stdin,  // Close standard input (though typically stdin isn't closed by the server).
	})

	ctx := context.Background()
	conn := jsonrpc2.NewConn(stream)
	log.Printf("%s%s LSP server connection established", logging.LogTagLSP, logging.LogTagMain)

	lspServer := server.New(conn)
	lspServer.AllowLocal = *allowLocal
	log.Printf("%s%s Starting to handle requests...", logging.LogTagLSP, logging.LogTagMain)
	// CancelHandler intercepts $/cancelRequest and cancels the context of the
	// matching in-flight request, so long-running handlers (formatting) can
	// stop their tool run when the client gives up on them.
	conn.Go(ctx, protocol.CancelHandler(lspServer.Handle))

	// Wait for the connection to be done (e.g., closed by the client or an error occurs).
	log.Printf("%s%s LSP server is running, waiting for requests...", logging.LogTagLSP, logging.LogTagMain)
	<-conn.Done()

	// A clean shutdown never gets here: the exit notification terminates the
	// process from the server. Stdin reaching EOF means the client went away,
	// which isn't an error; anything else is.
	if err := conn.Err(); errors.Is(err, io.EOF) {
		log.Printf("%s%s Client closed the connection", logging.LogTagLSP, logging.LogTagMain)
	} else if err != nil {
		log.Fatalf("%s%s LSP server stopped with error: %v", logging.LogTagLSP, logging.LogTagMain, err)
	}

	log.Printf("%s%s LSP server shutdown complete", logging.LogTagLSP, logging.LogTagMain)
}
