package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/container"
	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/protocol"
)

const (
	PhpStanProviderId   string = "phpstan"
	PhpStanProviderName string = "phpstan"
)

type PhpstanOutputResult struct {
	Files map[string]struct {
		Messages []struct {
			Message    string  `json:"message"`
			Line       int     `json:"line"`
			Ignorable  bool    `json:"ignorable"`
			Identifier *string `json:"identifier,omitempty"`
		} `json:"messages"`
	} `json:"files"`
	Errors []string `json:"errors"`
}

type PhpStan struct {
	config config.DiagnosticsProvider
}

func (dp *PhpStan) Id() string {
	return PhpStanProviderId
}

func (dp *PhpStan) Name() string {
	return PhpStanProviderName
}

func (dp *PhpStan) Analyze(ctx context.Context, filePath string) ([]protocol.Diagnostic, error) {
	var diagnostics []protocol.Diagnostic

	projectRoot := utils.FindProjectRoot(filePath)
	relativeFilePath, _ := filepath.Rel(projectRoot, filePath)

	if utils.IsPathExcluded(relativeFilePath, dp.config.ExcludePaths) {
		return diagnostics, nil
	}

	configArg := ""
	if dp.config.ConfigFile != "" {
		configArg = "--configuration=" + utils.ShellQuote(dp.config.ConfigFile)
	}
	result := container.RunCommandInContainer(
		ctx,
		dp.config.Container,
		fmt.Sprintf("%s analyze %s --memory-limit=-1 --no-progress --error-format=json %s", utils.ShellQuote(dp.config.Path), utils.ShellQuote(relativeFilePath), configArg),
	)

	if result.Err != nil {
		return []protocol.Diagnostic{}, fmt.Errorf("running phpstan: %w", result.Err)
	}

	// phpstan exits 1 when it reports errors but still prints the JSON
	// report; output that doesn't parse means it never got that far.
	var report PhpstanOutputResult
	if err := json.Unmarshal(result.Stdout, &report); err != nil {
		return []protocol.Diagnostic{}, fmt.Errorf("phpstan produced no report (exit %d): %s", result.ExitCode, utils.SummarizeOutput(result.Stderr, result.Stdout))
	}

	return dp.diagnosticsFromReport(report, relativeFilePath)
}

// diagnosticsFromReport converts a parsed phpstan JSON report into LSP
// diagnostics for relativeFilePath (relative to the project root on the
// host). Non-file errors (bad config, missing autoloader, ...) come back in
// the top-level "errors" array and are returned as an error alongside
// whatever file diagnostics were produced.
//
// The report's "files" keys are paths as seen inside the container, and can
// name files other than the analysed one: errors inside a trait are keyed by
// the trait's file plus " (in context of class X)", and bootstrap/included
// files can show up too. Only entries belonging to relativeFilePath are kept
// (see phpstanReportFilesFor); the rest are logged and dropped.
func (dp *PhpStan) diagnosticsFromReport(report PhpstanOutputResult, relativeFilePath string) ([]protocol.Diagnostic, error) {
	var diagnostics []protocol.Diagnostic

	for _, key := range phpstanReportFilesFor(report, relativeFilePath) {
		_, traitContext := splitPhpstanFileKey(key)
		for _, message := range report.Files[key].Messages {
			line := uint32(0)
			if message.Line > 0 {
				line = uint32(message.Line - 1)
			}

			severity := protocol.DiagnosticSeverityError
			if message.Ignorable {
				severity = protocol.DiagnosticSeverityWarning
			}

			text := message.Message
			if traitContext != "" {
				// The same trait line can fail differently per using class.
				text += " (in context of " + traitContext + ")"
			}

			diagnostic := protocol.Diagnostic{
				Range:    protocol.Range{Start: protocol.Position{Line: line, Character: 0}, End: protocol.Position{Line: line, Character: 100}},
				Severity: severity,
				Source:   dp.Name(),
				Message:  text,
			}
			if message.Identifier != nil {
				diagnostic.Code = *message.Identifier
			}
			diagnostics = append(diagnostics, diagnostic)
		}
	}

	sort.SliceStable(diagnostics, func(i, j int) bool {
		return diagnostics[i].Range.Start.Line < diagnostics[j].Range.Start.Line
	})

	if len(report.Errors) > 0 {
		return diagnostics, fmt.Errorf("phpstan reported: %s", strings.Join(report.Errors, "; "))
	}

	return diagnostics, nil
}

// phpstanReportFilesFor returns, sorted, the keys of report.Files whose
// messages belong to relativeFilePath.
//
// The container's project root is unknown, so a key matches when its path
// (context suffix stripped, separators normalised, cleaned) equals the
// relative path or ends with "/" + relative path, i.e. on a path-segment
// boundary. A trait error is therefore kept when the trait file itself is
// analysed and dropped when the class using the trait is, since its line
// numbers refer to the trait file.
//
// Safety valve: if no key matches that way, a path-mapping mismatch (symlinks,
// unusual mounts) would otherwise hide every diagnostic for good. In that case
// a key is accepted if it is the only distinct path in the report with the
// analysed file's base name.
func phpstanReportFilesFor(report PhpstanOutputResult, relativeFilePath string) []string {
	keys := make([]string, 0, len(report.Files))
	for key := range report.Files {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	target := normalisePhpstanPath(relativeFilePath)

	var matched, dropped []string
	for _, key := range keys {
		filePath, _ := splitPhpstanFileKey(key)
		if p := normalisePhpstanPath(filePath); p == target || strings.HasSuffix(p, "/"+target) {
			matched = append(matched, key)
		} else {
			dropped = append(dropped, key)
		}
	}

	if len(matched) == 0 && len(dropped) > 0 {
		var candidates []string
		paths := map[string]bool{}
		for _, key := range dropped {
			filePath, _ := splitPhpstanFileKey(key)
			p := normalisePhpstanPath(filePath)
			if path.Base(p) == path.Base(target) {
				candidates = append(candidates, key)
				paths[p] = true
			}
		}
		if len(paths) == 1 {
			log.Printf("phpstan: no report entry matches %s by path; falling back to same-named %q", relativeFilePath, candidates)
			matched = candidates
			dropped = slices.DeleteFunc(dropped, func(key string) bool { return slices.Contains(candidates, key) })
		}
	}

	for _, key := range dropped {
		log.Printf("phpstan: ignoring %d message(s) reported for %q while analysing %s", len(report.Files[key].Messages), key, relativeFilePath)
	}

	return matched
}

// splitPhpstanFileKey splits a phpstan report key such as
// "/app/src/FooTrait.php (in context of class App\Bar)" into the file path
// and the context ("class App\Bar"); context is empty for plain paths.
func splitPhpstanFileKey(key string) (filePath string, traitContext string) {
	const marker = " (in context of "
	if i := strings.LastIndex(key, marker); i >= 0 && strings.HasSuffix(key, ")") {
		return key[:i], key[i+len(marker) : len(key)-1]
	}
	return key, ""
}

// normalisePhpstanPath turns a host or container path into a cleaned
// slash-separated path ("./src//Foo.php" -> "src/Foo.php").
func normalisePhpstanPath(p string) string {
	return path.Clean(strings.ReplaceAll(filepath.ToSlash(p), "\\", "/"))
}

func NewPhpStan(providerConfig config.DiagnosticsProvider) *PhpStan {
	return &PhpStan{
		config: providerConfig,
	}
}
