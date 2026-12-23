package diagnostics

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"os"
	"path"
	"path/filepath"
	"regexp"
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

func (dp *PhpStan) Analyze(ctx context.Context, file File) ([]protocol.Diagnostic, error) {
	if utils.IsPathExcluded(file.RelativePath, dp.config.ExcludePaths) {
		return nil, nil
	}

	report, err := dp.run(ctx, []File{file})
	if err != nil {
		return []protocol.Diagnostic{}, err
	}

	return dp.diagnosticsFromReport(report, file.RelativePath)
}

// AnalyzesAcrossFiles is always true: phpstan resolves the classes and
// functions a file uses from the files that declare them.
func (dp *PhpStan) AnalyzesAcrossFiles() bool {
	return true
}

func (dp *PhpStan) AnalyzeBatch(ctx context.Context, files []File) (map[string][]protocol.Diagnostic, error) {
	files = includedFiles(files, dp.config.ExcludePaths)
	if len(files) == 0 {
		return nil, nil
	}

	report, err := dp.run(ctx, files)
	if err != nil {
		return nil, err
	}

	return dp.batchDiagnosticsFromReport(report, files)
}

// run analyzes files with a single phpstan run and returns its report.
func (dp *PhpStan) run(ctx context.Context, files []File) (PhpstanOutputResult, error) {
	var report PhpstanOutputResult

	configArg := ""
	if dp.config.ConfigFile != "" {
		configArg = "--configuration=" + utils.ShellQuote(dp.config.ConfigFile)
	}
	result := container.RunCommandInContainer(
		ctx,
		dp.config.Container,
		fmt.Sprintf("%s analyze %s --memory-limit=-1 --no-progress --error-format=json %s", utils.ShellQuote(dp.config.Path), quotedRelativePaths(files), configArg),
	)

	if result.Err != nil {
		return report, fmt.Errorf("running phpstan: %w", result.Err)
	}

	// phpstan exits 1 when it reports errors but still prints the JSON
	// report; output that doesn't parse means it never got that far.
	if err := json.Unmarshal(result.Stdout, &report); err != nil {
		return report, fmt.Errorf("phpstan produced no report (exit %d): %s", result.ExitCode, utils.SummarizeOutput(result.Stderr, result.Stdout))
	}

	return report, nil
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
	diagnostics := dp.diagnosticsForKeys(report, phpstanReportFilesFor(report, relativeFilePath, nil))

	return diagnostics, phpstanReportError(report)
}

// batchDiagnosticsFromReport splits the report of one run on several files
// into the diagnostics of each, keyed by File.Path.
//
// phpstan checks a trait only through the classes using it that are part of
// the same run. A trait analyzed on its own therefore has no such errors, and
// they are left out here too, unless the using class is in the trait's own
// file: otherwise they would come and go with whichever other files are open.
func (dp *PhpStan) batchDiagnosticsFromReport(report PhpstanOutputResult, files []File) (map[string][]protocol.Diagnostic, error) {
	if err := phpstanReportError(report); err != nil {
		return nil, err
	}

	relativePaths := make([]string, len(files))
	for i, file := range files {
		relativePaths[i] = file.RelativePath
	}

	diagnostics := make(map[string][]protocol.Diagnostic, len(files))
	for _, file := range files {
		keys := slices.DeleteFunc(phpstanReportFilesFor(report, file.RelativePath, relativePaths), func(key string) bool {
			_, traitContext := splitPhpstanFileKey(key)
			return traitContext != "" && !declaresClass(file.Path, traitContext)
		})
		diagnostics[file.Path] = dp.diagnosticsForKeys(report, keys)
	}

	return diagnostics, nil
}

// phpstanReportError returns the report's non-file errors as an error, or nil.
func phpstanReportError(report PhpstanOutputResult) error {
	if len(report.Errors) == 0 {
		return nil
	}
	return fmt.Errorf("phpstan reported: %s", strings.Join(report.Errors, "; "))
}

// declaresClass reports whether the file at path declares the class named by
// a phpstan trait context such as "class App\Bar".
func declaresClass(path string, traitContext string) bool {
	content, err := os.ReadFile(path)
	if err != nil {
		return false
	}
	name := traitContext[strings.LastIndexAny(traitContext, " \\")+1:]
	return regexp.MustCompile(`\b(class|enum)\s+` + regexp.QuoteMeta(name) + `\b`).Match(content)
}

// diagnosticsForKeys converts the messages of the given report.Files keys,
// ordered by line.
func (dp *PhpStan) diagnosticsForKeys(report PhpstanOutputResult, keys []string) []protocol.Diagnostic {
	var diagnostics []protocol.Diagnostic

	for _, key := range keys {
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

	return diagnostics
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
//
// batch lists every file of the run when there were several. A key then
// belongs only to the file with the longest matching path ("public/index.php"
// rather than "index.php"), and the fallback is off if another file has the
// same base name, so one file's errors can't show up on another.
func phpstanReportFilesFor(report PhpstanOutputResult, relativeFilePath string, batch []string) []string {
	keys := make([]string, 0, len(report.Files))
	for key := range report.Files {
		keys = append(keys, key)
	}
	sort.Strings(keys)

	target := normalisePhpstanPath(relativeFilePath)

	var others []string
	sharedBaseName := false
	for _, file := range batch {
		if other := normalisePhpstanPath(file); other != target {
			others = append(others, other)
			sharedBaseName = sharedBaseName || path.Base(other) == path.Base(target)
		}
	}

	var matched, dropped []string
	for _, key := range keys {
		filePath, _ := splitPhpstanFileKey(key)
		matches := phpstanPathMatches(filePath, target)
		belongsToOther := slices.ContainsFunc(others, func(other string) bool {
			return phpstanPathMatches(filePath, other) && (!matches || len(other) > len(target))
		})
		switch {
		case belongsToOther:
		case matches:
			matched = append(matched, key)
		default:
			dropped = append(dropped, key)
		}
	}

	if len(matched) == 0 && len(dropped) > 0 && !sharedBaseName {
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

// phpstanPathMatches reports whether filePath, as reported by phpstan, is the
// normalised relative path target.
func phpstanPathMatches(filePath, target string) bool {
	p := normalisePhpstanPath(filePath)
	return p == target || strings.HasSuffix(p, "/"+target)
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
