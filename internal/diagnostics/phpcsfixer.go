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
			if file.Diff != "" {
				rule := file.Rules[0]
				diagnostics = append(diagnostics, dp.singleRuleDiagnostics(file.Diff, rule, dp.explainRule(ctx, rule))...)
			} else {
				log.Printf("No diff for file %s", file.Name)
			}
			continue
		}

		// The per-rule passes are independent docker execs; run them
		// concurrently (bounded, so we don't fork one process per rule at
		// once) instead of paying each one's PHP bootstrap serially.
		rules := file.Rules
		results := make([]isolatedRuleResult, len(rules))
		sem := make(chan struct{}, maxConcurrentRuleAnalyses)
		var wg sync.WaitGroup

		for i, rule := range rules {
			wg.Add(1)
			sem <- struct{}{}
			go func(i int, rule string) {
				defer wg.Done()
				defer func() { <-sem }()
				results[i] = isolatedRuleResult{
					Rule:        rule,
					Description: dp.explainRule(ctx, rule),
					Diff:        dp.isolateRule(ctx, relativeFilePath, rule),
				}
			}(i, rule)
		}
		wg.Wait()

		// Isolated-pass failures are only logged, not returned: every rule is
		// still reported (see multiRuleDiagnostics), and a returned error
		// would raise a window message on every save for a failure that is
		// usually permanent (e.g. a custom fixer the isolated pass can't load).
		diagnostics = append(diagnostics, dp.multiRuleDiagnostics(file.Diff, results)...)
	}

	return diagnostics, nil
}

// singleRuleDiagnostics attributes every change in diff to rule, for a file
// whose only violated rule is rule (so diff already is its isolated diff).
func (dp *PhpCsFixer) singleRuleDiagnostics(diff string, rule string, description string) []protocol.Diagnostic {
	var diagnostics []protocol.Diagnostic
	for _, lineRange := range dp.parseDiffForDiagnostics(diff) {
		diagnostics = append(diagnostics, protocol.Diagnostic{
			Range:    lineRange,
			Severity: protocol.DiagnosticSeverityWarning,
			Source:   dp.Name(),
			Message:  description,
			Code:     rule,
		})
	}
	return diagnostics
}

// isolatedRuleResult is the outcome of one rule's isolated pass.
type isolatedRuleResult struct {
	Rule        string
	Description string
	// Diff is the rule's isolated diff; empty when the pass failed or
	// changed nothing.
	Diff string
}

// ruleIsolationCommand builds the per-rule pass for rule on relativeFilePath.
//
// php-cs-fixer rejects `--config` together with `--rules` ("Passing both
// `--config` and `--rules` options is not allowed.", FixCommand::execute,
// since 3.0), so the configured configFile can't be passed here. Without
// --config the tool still auto-discovers .php-cs-fixer.php /
// .php-cs-fixer.dist.php (file's directory, then cwd) and takes custom
// fixers, indent and line ending from it; --rules only replaces its rules,
// and with their default options. Risky rules are allowed explicitly
// (harmless in a dry run; the rule already ran in the first pass, so risky
// was allowed there), and the cache is off: these one-off rule sets have a
// different cache signature, so each pass would otherwise replace the
// project's .php-cs-fixer.cache (dry runs still write it).
func (dp *PhpCsFixer) ruleIsolationCommand(relativeFilePath string, rule string) string {
	return fmt.Sprintf(
		"%s fix %s --dry-run --diff --verbose --format json --using-cache=no --allow-risky=yes --rules %s",
		utils.ShellQuote(dp.config.Path), utils.ShellQuote(relativeFilePath), utils.ShellQuote(rule),
	)
}

// isolateRule re-runs php-cs-fixer on relativeFilePath restricted to rule and
// returns that rule's diff, or "" if the pass failed or changed nothing.
func (dp *PhpCsFixer) isolateRule(ctx context.Context, relativeFilePath string, rule string) string {
	result := container.RunCommandInContainer(ctx, dp.config.Container, dp.ruleIsolationCommand(relativeFilePath, rule))
	if result.Err != nil {
		log.Printf("php-cs-fixer: isolated pass for rule %s failed: %v", rule, result.Err)
		return ""
	}

	var report PhpCsFixerOutputResult
	if err := json.Unmarshal(result.Stdout, &report); err != nil {
		log.Printf("php-cs-fixer: isolated pass for rule %s produced no report (exit %d): %s", rule, result.ExitCode, utils.SummarizeOutput(result.Stderr, result.Stdout))
		return ""
	}

	var diff strings.Builder
	for _, file := range report.Files {
		diff.WriteString(file.Diff)
	}
	if diff.Len() == 0 {
		log.Printf("php-cs-fixer: isolated pass for rule %s changed nothing (configured rule options are not carried over)", rule)
	}
	return diff.String()
}

// multiRuleDiagnostics builds the diagnostics for a file the first pass
// reported several violated rules for, from that pass's combinedDiff and each
// rule's isolated pass.
//
// The isolated passes run each rule with its default options, so their
// ranges are kept only on lines combinedDiff (the user's real configuration)
// also changes. A rule left with no ranges is never dropped: it falls back
// to the combined diff's changed ranges that no isolated rule claimed, or to
// the first changed range when every line is already claimed. Unresolved
// rules share one diagnostic per fallback range rather than one each, as
// which of them changes which line is unknown.
func (dp *PhpCsFixer) multiRuleDiagnostics(combinedDiff string, results []isolatedRuleResult) []protocol.Diagnostic {
	var diagnostics []protocol.Diagnostic

	changed := changedOriginalLines(combinedDiff)
	claimed := make(map[uint32]bool)
	var unresolved []isolatedRuleResult

	for _, result := range results {
		found := false
		for _, lineRange := range dp.parseDiffForDiagnostics(result.Diff) {
			if !changed[lineRange.Start.Line] {
				continue
			}
			found = true
			claimed[lineRange.Start.Line] = true
			diagnostics = append(diagnostics, protocol.Diagnostic{
				Range:    lineRange,
				Severity: protocol.DiagnosticSeverityWarning,
				Source:   dp.Name(),
				Message:  result.Description,
				Code:     result.Rule,
			})
		}
		if !found {
			unresolved = append(unresolved, result)
		}
	}

	if len(unresolved) == 0 {
		return diagnostics
	}

	combinedRanges := dp.parseDiffForDiagnostics(combinedDiff)
	var fallbackRanges []protocol.Range
	for _, lineRange := range combinedRanges {
		if !claimed[lineRange.Start.Line] {
			fallbackRanges = append(fallbackRanges, lineRange)
		}
	}
	if len(fallbackRanges) == 0 {
		if len(combinedRanges) > 0 {
			fallbackRanges = combinedRanges[:1]
		} else {
			fallbackRanges = []protocol.Range{{}}
		}
	}

	code, message := fallbackCodeAndMessage(unresolved)
	for _, lineRange := range fallbackRanges {
		diagnostics = append(diagnostics, protocol.Diagnostic{
			Range:    lineRange,
			Severity: protocol.DiagnosticSeverityWarning,
			Source:   dp.Name(),
			Message:  message,
			Code:     code,
		})
	}

	return diagnostics
}

// fallbackCodeAndMessage describes the rules whose changes could not be
// isolated, for diagnostics placed on the combined diff instead.
func fallbackCodeAndMessage(unresolved []isolatedRuleResult) (string, string) {
	const note = "Location approximate: php-cs-fixer could not isolate"
	if len(unresolved) == 1 {
		r := unresolved[0]
		return r.Rule, r.Description + "\n(" + note + " this rule's changes.)"
	}

	names := make([]string, len(unresolved))
	lines := []string{note + " which of these rules changes this line:"}
	for i, r := range unresolved {
		names[i] = r.Rule
		if r.Description == "" || r.Description == r.Rule {
			lines = append(lines, "- "+r.Rule)
		} else {
			lines = append(lines, "- "+r.Rule+": "+r.Description)
		}
	}
	return strings.Join(names, ", "), strings.Join(lines, "\n")
}

// changedOriginalLines returns the original-file lines a unified diff
// touches: every removed line, plus the insertion point of each added line
// that doesn't replace a removed one. parseDiffForDiagnostics drops such an
// insertion when it follows a removal, but an isolated pass that makes only
// that insertion reports it there.
func changedOriginalLines(diff string) map[uint32]bool {
	changed := make(map[uint32]bool)
	originalLineNum, inHunk := 0, false
	// Removed/added line counts of the current -/+ block.
	removed, added := 0, 0

	for _, line := range strings.Split(diff, "\n") {
		if !inHunk && (strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++")) {
			continue
		}
		if strings.HasPrefix(line, "@@") {
			inHunk = true
			if offset, ok := utils.HunkStartOffset(line); ok {
				originalLineNum = offset
			}
			removed, added = 0, 0
			continue
		}
		if len(line) == 0 {
			continue
		}

		switch line[0] {
		case '-':
			if added > 0 {
				removed, added = 0, 0
			}
			removed++
			changed[uint32(originalLineNum)] = true
			originalLineNum++
		case '+':
			added++
			if added > removed {
				changed[uint32(originalLineNum)] = true
			}
		case ' ':
			removed, added = 0, 0
			originalLineNum++
		}
	}

	return changed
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
