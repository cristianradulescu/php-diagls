package diagnostics

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/container"
	"github.com/cristianradulescu/php-diagls/internal/logging"
	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/protocol"
)

const (
	PhpCsFixerProviderId   string = "phpcsfixer"
	PhpCsFixerProviderName string = "php-cs-fixer"

	// maxConcurrentRuleAnalyses bounds how many per-rule docker execs run at
	// once when isolating diagnostics for files with multiple violated rules.
	maxConcurrentRuleAnalyses = 4
)

var (
	ruleDescriptionPrefixRe  = regexp.MustCompile(`Description of .* rule.`)
	ruleDescriptionConfigRe  = regexp.MustCompile(`(?s)(Fixer is configurable|Fixer applying).*`)
	ruleDescriptionExampleRe = regexp.MustCompile(`(?s)Fixing examples:.*`)
)

type PhpCsFixerOutputResult struct {
	Files []struct {
		Name  string   `json:"name"`
		Diff  string   `json:"diff"`
		Rules []string `json:"appliedFixers"`
	} `json:"files"`
}

type PhpCsFixer struct {
	config           config.DiagnosticsProvider
	ruleDescriptions sync.Map
}

func (dp *PhpCsFixer) Id() string {
	return PhpCsFixerProviderId
}

func (dp *PhpCsFixer) Name() string {
	return PhpCsFixerProviderName
}

func (dp *PhpCsFixer) Analyze(ctx context.Context, filePath string) ([]protocol.Diagnostic, error) {
	var diagnostics []protocol.Diagnostic

	projectRoot := utils.FindProjectRoot(filePath)
	relativeFilePath, _ := filepath.Rel(projectRoot, filePath)

	if utils.IsPathExcluded(relativeFilePath, dp.config.ExcludePaths) {
		return diagnostics, nil
	}

	configArg := ""
	if dp.config.ConfigFile != "" {
		configArg = "--config " + utils.ShellQuote(dp.config.ConfigFile)
	}
	result := container.RunCommandInContainer(
		ctx,
		dp.config.Container,
		fmt.Sprintf("%s fix %s --dry-run --diff --verbose --format json %s", utils.ShellQuote(dp.config.Path), utils.ShellQuote(relativeFilePath), configArg),
	)

	if result.Err != nil {
		return []protocol.Diagnostic{}, fmt.Errorf("running php-cs-fixer: %w", result.Err)
	}

	// php-cs-fixer still emits its JSON report on exit code 8 (changes found)
	// and 4 (invalid syntax); anything that doesn't parse is a real failure,
	// typically a config or bootstrap error reported on stderr.
	var fullAnalysisResult PhpCsFixerOutputResult
	if err := json.Unmarshal(result.Stdout, &fullAnalysisResult); err != nil {
		return []protocol.Diagnostic{}, fmt.Errorf("php-cs-fixer produced no report (exit %d): %s", result.ExitCode, utils.SummarizeOutput(result.Stderr, result.Stdout))
	}

	for _, file := range fullAnalysisResult.Files {
		// A single violated rule means file.Diff already is that rule's isolated
		// diff, so the extra --rules pass below would just reproduce it.
		if len(file.Rules) == 1 {
			rule := file.Rules[0]
			if file.Diff != "" {
				for _, lineRange := range dp.parseDiffForDiagnostics(file.Diff) {
					diagnostics = append(diagnostics, protocol.Diagnostic{
						Range:    lineRange,
						Severity: protocol.DiagnosticSeverityWarning,
						Source:   dp.Name(),
						Message:  dp.explainRule(ctx, rule),
						Code:     rule,
					})
				}
			} else {
				log.Printf("No diff for file %s", file.Name)
			}
			continue
		}

		// The per-rule passes are independent docker execs; run them
		// concurrently (bounded, so we don't fork one process per rule at
		// once) instead of paying each one's PHP bootstrap serially.
		rules := file.Rules
		ruleDiagnostics := make([][]protocol.Diagnostic, len(rules))
		sem := make(chan struct{}, maxConcurrentRuleAnalyses)
		var wg sync.WaitGroup

		for i, rule := range rules {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, rule string) {
				defer wg.Done()
				defer func() { <-sem }()
				ruleDiagnostics[i] = dp.analyzeRule(ctx, relativeFilePath, rule)
			}(i, rule)
		}
		wg.Wait()

		for _, diags := range ruleDiagnostics {
			diagnostics = append(diagnostics, diags...)
		}
	}

	return diagnostics, nil
}

// analyzeRule isolates the diagnostics for a single rule violated in
// relativeFilePath by re-running php-cs-fixer restricted to that rule.
func (dp *PhpCsFixer) analyzeRule(ctx context.Context, relativeFilePath string, rule string) []protocol.Diagnostic {
	var diagnostics []protocol.Diagnostic

	ruleResult := container.RunCommandInContainer(
		ctx,
		dp.config.Container,
		fmt.Sprintf("%s fix %s --dry-run --diff --verbose --format json --rules %s", utils.ShellQuote(dp.config.Path), utils.ShellQuote(relativeFilePath), utils.ShellQuote(rule)),
	)

	if ruleResult.Err != nil {
		log.Printf("Error running php-cs-fixer for rule %s: %v", rule, ruleResult.Err)
		return diagnostics
	}

	var ruleAnalysisResult PhpCsFixerOutputResult
	if err := json.Unmarshal(ruleResult.Stdout, &ruleAnalysisResult); err != nil {
		log.Printf("Unmarshall err: %s", err)
		return diagnostics
	}

	for _, file := range ruleAnalysisResult.Files {
		if file.Diff == "" {
			log.Printf("No diff for file %s", file.Name)
			continue
		}

		for _, lineRange := range dp.parseDiffForDiagnostics(file.Diff) {
			diagnostics = append(diagnostics, protocol.Diagnostic{
				Range:    lineRange,
				Severity: protocol.DiagnosticSeverityWarning,
				Source:   dp.Name(),
				Message:  dp.explainRule(ctx, rule),
				Code:     rule,
			})
		}
	}

	return diagnostics
}

func NewPhpCsFixer(providerConfig config.DiagnosticsProvider) *PhpCsFixer {
	return &PhpCsFixer{
		config: providerConfig,
	}
}

func (dp *PhpCsFixer) parseDiffForDiagnostics(diff string) []protocol.Range {
	var linesRange []protocol.Range

	lines := strings.Split(diff, "\n")
	originalLineNum, lineChange := 0, false
	// "---"/"+++" are file headers only before the first hunk; inside one
	// they are removed/added content such as "--$i;" or "++$i;".
	inHunk := false

	for _, line := range lines {
		if !inHunk && (strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++")) {
			continue
		}

		if strings.HasPrefix(line, "@@") {
			inHunk = true
			if offset, ok := utils.HunkStartOffset(line); ok {
				originalLineNum = offset
			}
			lineChange = false
			continue
		}

		if len(line) == 0 {
			continue
		}

		switch line[0] {
		case '-':
			originalCode := line[1:]
			linesRange = append(linesRange, protocol.Range{
				Start: protocol.Position{Line: uint32(originalLineNum), Character: firstNonSpaceColumn(originalCode)},
				End:   protocol.Position{Line: uint32(originalLineNum), Character: utf16Length(originalCode)},
			})
			lineChange = true
			originalLineNum++
		case '+':
			// If the line is changed, mark the removed lines, as that's where the error is.
			// If a new line is added (ex: "blank_line_before_statement") we need the added line
			if !lineChange {
				linesRange = append(linesRange, protocol.Range{
					Start: protocol.Position{Line: uint32(originalLineNum), Character: 0},
					End:   protocol.Position{Line: uint32(originalLineNum), Character: 0},
				})
			}
			// Added lines don't exist in the original, so the original line
			// counter must not advance; a later context line will.
		case ' ':
			lineChange = false
			originalLineNum++
		}
	}

	return linesRange
}

// firstNonSpaceColumn returns the UTF-16 column of the first non-whitespace
// character in line, so a diagnostic on an indented line starts at the code
// rather than at the indentation.
func firstNonSpaceColumn(line string) uint32 {
	trimmed := strings.TrimLeftFunc(line, unicode.IsSpace)
	return utf16Length(line[:len(line)-len(trimmed)])
}

// utf16Length returns the length of s in UTF-16 code units, which is what LSP
// positions count by default.
func utf16Length(s string) uint32 {
	return uint32(len(utf16.Encode([]rune(s))))
}

func (dp *PhpCsFixer) explainRule(ctx context.Context, rule string) string {
	if cachedDescription, ok := dp.ruleDescriptions.Load(rule); ok {
		return cachedDescription.(string)
	}

	result := container.RunCommandInContainer(
		ctx,
		dp.config.Container,
		fmt.Sprintf("%s describe %s 2>/dev/null", utils.ShellQuote(dp.config.Path), utils.ShellQuote(rule)),
	)

	// Only cache descriptions that were actually produced. A cancelled or
	// timed-out describe call would otherwise pin an empty message to this
	// rule for the rest of the session.
	if result.Err != nil || result.ExitCode != 0 {
		log.Printf("Could not describe rule %s (exit %d): %v", rule, result.ExitCode, result.Err)
		return rule
	}

	ruleDescription := cleanRuleDescription(string(result.Stdout))
	if ruleDescription == "" {
		return rule
	}

	dp.ruleDescriptions.Store(rule, ruleDescription)

	return ruleDescription
}

// cleanRuleDescription reduces the output of `php-cs-fixer describe <rule>`
// to its one-paragraph summary by stripping the "Description of X rule."
// header and the configuration/examples sections that follow it.
func cleanRuleDescription(fullRuleDescription string) string {
	ruleDescription := ruleDescriptionPrefixRe.ReplaceAllString(strings.TrimSpace(fullRuleDescription), "")
	ruleDescription = ruleDescriptionConfigRe.ReplaceAllString(ruleDescription, "")
	ruleDescription = ruleDescriptionExampleRe.ReplaceAllString(ruleDescription, "")
	return strings.TrimSpace(ruleDescription)
}

// CanFormat returns true if formatting is enabled for this provider
func (dp *PhpCsFixer) CanFormat() bool {
	return dp.config.Format.Enabled
}

func (dp *PhpCsFixer) Format(ctx context.Context, filePath string, content string) (string, error) {
	if !dp.CanFormat() {
		return content, fmt.Errorf("formatting is not enabled for %s", dp.Name())
	}

	projectRoot := utils.FindProjectRoot(filePath)
	relativeFilePath, _ := filepath.Rel(projectRoot, filePath)
	if utils.IsPathExcluded(relativeFilePath, dp.config.ExcludePaths) {
		return content, nil
	}

	if _, hasDeadline := ctx.Deadline(); !hasDeadline {
		var cancel context.CancelFunc
		timeout := 30 * time.Second
		if dp.config.Format.TimeoutSeconds > 0 {
			timeout = time.Duration(dp.config.Format.TimeoutSeconds) * time.Second
		}
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
		log.Printf("%s%s Added %v timeout for php-cs-fixer formatting", logging.LogTagLSP, logging.LogTagServer, timeout)
	}

	configArg := ""
	if dp.config.ConfigFile != "" {
		configArg = "--config " + utils.ShellQuote(dp.config.ConfigFile)
	}

	cmd := fmt.Sprintf("%s fix - --diff %s", utils.ShellQuote(dp.config.Path), configArg)

	startTime := time.Now()
	result := container.RunCommandInContainer(ctx, dp.config.Container, cmd, content)
	duration := time.Since(startTime)

	if result.Err != nil {
		if ctx.Err() != nil {
			log.Printf("%s%s php-cs-fixer execution cancelled: %v", logging.LogTagLSP, logging.LogTagServer, ctx.Err())
			return content, fmt.Errorf("formatting cancelled: %w", ctx.Err())
		}

		log.Printf("%s%s php-cs-fixer failed after %v: %v", logging.LogTagLSP, logging.LogTagServer, duration, result.Err)
		return content, fmt.Errorf("php-cs-fixer command failed: %w", result.Err)
	}

	if result.ExitCode == 8 {
		log.Printf("%s%s php-cs-fixer found formatting changes (exit code 8) in %v", logging.LogTagLSP, logging.LogTagServer, duration)
	} else if result.ExitCode != 0 {
		log.Printf("%s%s php-cs-fixer returned non-zero exit code %d after %v", logging.LogTagLSP, logging.LogTagServer, result.ExitCode, duration)
		log.Printf("%s%s php-cs-fixer stderr: %s", logging.LogTagLSP, logging.LogTagServer, string(result.Stderr))
		return content, fmt.Errorf("php-cs-fixer failed with exit code %d", result.ExitCode)
	} else {
		log.Printf("%s%s php-cs-fixer completed successfully in %v, output length: %d bytes", logging.LogTagLSP, logging.LogTagServer, duration, len(result.Stdout))
	}

	// Pass stdout untrimmed: trimming could eat a whitespace-only final "+"
	// line or a final blank context line, which the verified apply needs.
	diffStr := string(result.Stdout)
	if strings.TrimSpace(diffStr) == "" {
		return content, nil
	}

	formattedContent, err := utils.ApplyUnifiedDiff(content, diffStr)
	if errors.Is(err, utils.ErrNoHunks) && result.ExitCode == 0 {
		// Exit code 0 means nothing to fix; the output is only report text.
		return content, nil
	}
	if err != nil {
		return content, fmt.Errorf("failed to apply diff: %w", err)
	}

	return formattedContent, nil
}
