package diagnostics

import (
	"context"
	"reflect"
	"strings"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"go.lsp.dev/protocol"
)

func rng(line, startChar, endChar uint32) protocol.Range {
	return protocol.Range{
		Start: protocol.Position{Line: line, Character: startChar},
		End:   protocol.Position{Line: line, Character: endChar},
	}
}

func TestPhpCsFixer_parseDiffForDiagnostics(t *testing.T) {
	dp := NewPhpCsFixer(config.DiagnosticsProvider{})

	tests := []struct {
		name string
		diff string
		want []protocol.Range
	}{
		{
			name: "empty diff",
			diff: "",
			want: nil,
		},
		{
			name: "removed line at hunk start",
			diff: "--- a\n+++ b\n@@ -1,3 +1,3 @@\n-line 1\n+LINE 1\n line 2\n line 3\n",
			want: []protocol.Range{rng(0, 0, 6)},
		},
		{
			name: "hunk count is not a column",
			// A 7-line hunk used to yield a start column of 6 (count - 1).
			diff: "--- a\n+++ b\n@@ -10,7 +10,7 @@\n line\n-$x = 1;\n+$x = 1 ;\n line\n",
			want: []protocol.Range{rng(10, 0, 7)},
		},
		{
			name: "indented line starts at code, ends at raw line length",
			diff: "--- a\n+++ b\n@@ -1,3 +1,3 @@\n line\n-        $a = array();\n+        $a = [];\n line\n",
			want: []protocol.Range{rng(1, 8, 21)},
		},
		{
			name: "multiple changes in one hunk track original lines",
			diff: "--- a\n+++ b\n@@ -1,5 +1,5 @@\n ctx\n-a\n+b\n ctx2\n-c\n+d\n",
			want: []protocol.Range{rng(1, 0, 1), rng(3, 0, 1)},
		},
		{
			name: "pure insertion is a zero-width range at insertion point",
			diff: "--- a\n+++ b\n@@ -1,2 +1,3 @@\n line 1\n+\n line 2\n",
			want: []protocol.Range{rng(1, 0, 0)},
		},
		{
			name: "insertion does not shift later removals",
			diff: "--- a\n+++ b\n@@ -1,3 +1,4 @@\n line 1\n+inserted\n line 2\n-line 3\n+LINE 3\n",
			want: []protocol.Range{rng(1, 0, 0), rng(2, 0, 6)},
		},
		{
			name: "hunk header without counts",
			diff: "--- a\n+++ b\n@@ -4 +4 @@\n-x\n+y\n",
			want: []protocol.Range{rng(3, 0, 1)},
		},
		{
			name: "multiple hunks",
			diff: "--- a\n+++ b\n@@ -1,3 +1,3 @@\n line 1\n-old 2\n+new 2\n line 3\n@@ -10,3 +10,3 @@\n line 10\n-old 11\n+new 11\n line 12\n",
			want: []protocol.Range{rng(1, 0, 5), rng(10, 0, 6)},
		},
		{
			name: "non-ASCII counted in UTF-16 units",
			diff: "--- a\n+++ b\n@@ -1 +1 @@\n-  $s = 'é😀';\n+  $s = \"é😀\";\n",
			// 2 spaces + `$s = '` (6) + é (1) + 😀 (2) + `';` (2) = 13
			want: []protocol.Range{rng(0, 2, 13)},
		},
		{
			name: "removed line starting with -- is content, not a header",
			diff: "--- a\n+++ b\n@@ -1,4 +1,3 @@\n <?php\n---$i;\n echo $i;\n-x\n+y\n",
			// The dropped "---$i;" line used to leave the later change one line early.
			want: []protocol.Range{rng(1, 0, 5), rng(3, 0, 1)},
		},
		{
			name: "added line starting with ++ is content, not a header",
			diff: "--- a\n+++ b\n@@ -1,2 +1,3 @@\n <?php\n+++$i;\n echo $i;\n",
			want: []protocol.Range{rng(1, 0, 0)},
		},
		{
			name: "pure insertion hunk goes after the named original line",
			diff: "--- a\n+++ b\n@@ -2,0 +3 @@\n+inserted\n",
			want: []protocol.Range{rng(2, 0, 0)},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dp.parseDiffForDiagnostics(tt.diff)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("parseDiffForDiagnostics()\n got: %+v\nwant: %+v", got, tt.want)
			}
		})
	}
}

func TestCleanRuleDescription(t *testing.T) {
	full := "Description of array_syntax rule.\nPHP arrays should be declared using the configured syntax.\n\nFixer is configurable using following option:\n* syntax ('long', 'short'): whether to use the `long` or `short` array syntax; defaults to 'short'\n\nFixing examples:\n * Example #1.\n"
	got := cleanRuleDescription(full)
	want := "PHP arrays should be declared using the configured syntax."
	if got != want {
		t.Errorf("cleanRuleDescription() = %q, want %q", got, want)
	}
	if cleanRuleDescription("") != "" {
		t.Errorf("empty input should yield empty output")
	}
}

func TestPhpCsFixer_explainRule_DoesNotCacheFailures(t *testing.T) {
	dp := NewPhpCsFixer(config.DiagnosticsProvider{Container: "nonexistent-container-xyz", Path: "/usr/local/bin/php-cs-fixer"})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if got := dp.explainRule(ctx, "array_syntax"); got != "array_syntax" {
		t.Errorf("failed describe should fall back to the rule name, got %q", got)
	}
	if _, cached := dp.ruleDescriptions.Load("array_syntax"); cached {
		t.Errorf("failed describe must not be cached")
	}
}

func TestPhpCsFixer_ruleIsolationCommand(t *testing.T) {
	tests := []struct {
		name   string
		config config.DiagnosticsProvider
		file   string
		rule   string
		want   string
	}{
		{
			name:   "without config file",
			config: config.DiagnosticsProvider{Path: "/usr/local/bin/php-cs-fixer"},
			file:   "src/Foo.php",
			rule:   "array_syntax",
			want:   "'/usr/local/bin/php-cs-fixer' fix 'src/Foo.php' --dry-run --diff --verbose --format json --using-cache=no --allow-risky=yes --rules 'array_syntax'",
		},
		{
			// php-cs-fixer rejects --config together with --rules, so the
			// configured file must not be passed; it is auto-discovered instead.
			name:   "config file is not passed",
			config: config.DiagnosticsProvider{Path: "/usr/local/bin/php-cs-fixer", ConfigFile: ".php-cs-fixer.dist.php"},
			file:   "src/Foo.php",
			rule:   "concat_space",
			want:   "'/usr/local/bin/php-cs-fixer' fix 'src/Foo.php' --dry-run --diff --verbose --format json --using-cache=no --allow-risky=yes --rules 'concat_space'",
		},
		{
			name:   "arguments are shell-quoted",
			config: config.DiagnosticsProvider{Path: "/opt/my tools/php-cs-fixer", ConfigFile: "conf dir/it's.php"},
			file:   "src/it's here.php",
			rule:   "Vendor/custom_rule",
			want:   `'/opt/my tools/php-cs-fixer' fix 'src/it'\''s here.php' --dry-run --diff --verbose --format json --using-cache=no --allow-risky=yes --rules 'Vendor/custom_rule'`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := NewPhpCsFixer(tt.config).ruleIsolationCommand(tt.file, tt.rule)
			if got != tt.want {
				t.Errorf("ruleIsolationCommand()\n got: %s\nwant: %s", got, tt.want)
			}
			if strings.Contains(got, "--config") {
				t.Errorf("ruleIsolationCommand() must not pass --config with --rules: %s", got)
			}
		})
	}
}

// Original file for the multi-rule tests (0-based lines):
//
//	0 <?php
//	1 $a = array(1);
//	2 $b = 'x'.'y';
//	3 echo $a;
const (
	combinedTwoRulesDiff = "--- a\n+++ b\n@@ -1,4 +1,4 @@\n <?php\n-$a = array(1);\n+$a = [1];\n-$b = 'x'.'y';\n+$b = 'x' . 'y';\n echo $a;\n"
	isolatedArraySyntax  = "--- a\n+++ b\n@@ -2 +2 @@\n-$a = array(1);\n+$a = [1];\n"
	isolatedConcatSpace  = "--- a\n+++ b\n@@ -3 +3 @@\n-$b = 'x'.'y';\n+$b = 'x' . 'y';\n"
	// A change the user's configuration doesn't make (default options differ).
	isolatedConcatWrongLine = "--- a\n+++ b\n@@ -4 +4 @@\n-echo $a;\n+echo  $a;\n"
)

func warning(r protocol.Range, code, message string) protocol.Diagnostic {
	return protocol.Diagnostic{
		Range:    r,
		Severity: protocol.DiagnosticSeverityWarning,
		Source:   PhpCsFixerProviderName,
		Message:  message,
		Code:     code,
	}
}

func TestPhpCsFixer_multiRuleDiagnostics(t *testing.T) {
	dp := NewPhpCsFixer(config.DiagnosticsProvider{})

	const (
		arrayDesc  = "Array desc."
		concatDesc = "Concat desc."
		noteOne    = "\n(Location approximate: php-cs-fixer could not isolate this rule's changes.)"
		noteMany   = "Location approximate: php-cs-fixer could not isolate which of these rules changes this line:"
	)
	array := func(diff string) isolatedRuleResult {
		return isolatedRuleResult{Rule: "array_syntax", Description: arrayDesc, Diff: diff}
	}
	concat := func(diff string) isolatedRuleResult {
		return isolatedRuleResult{Rule: "concat_space", Description: concatDesc, Diff: diff}
	}

	tests := []struct {
		name     string
		combined string
		results  []isolatedRuleResult
		want     []protocol.Diagnostic
	}{
		{
			name:     "each rule gets its isolated ranges",
			combined: combinedTwoRulesDiff,
			results:  []isolatedRuleResult{array(isolatedArraySyntax), concat(isolatedConcatSpace)},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax", arrayDesc),
				warning(rng(2, 0, 13), "concat_space", concatDesc),
			},
		},
		{
			name:     "empty isolated result falls back to unclaimed combined ranges",
			combined: combinedTwoRulesDiff,
			results:  []isolatedRuleResult{array(isolatedArraySyntax), concat("")},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax", arrayDesc),
				warning(rng(2, 0, 13), "concat_space", concatDesc+noteOne),
			},
		},
		{
			name:     "isolated change on a line the configuration doesn't change is ignored",
			combined: combinedTwoRulesDiff,
			results:  []isolatedRuleResult{array(isolatedArraySyntax), concat(isolatedConcatWrongLine)},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax", arrayDesc),
				warning(rng(2, 0, 13), "concat_space", concatDesc+noteOne),
			},
		},
		{
			name:     "all rules empty are still reported, once per changed range",
			combined: combinedTwoRulesDiff,
			results: []isolatedRuleResult{
				array(""),
				{Rule: "concat_space", Description: "concat_space", Diff: ""}, // describe failed
			},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax, concat_space", noteMany+"\n- array_syntax: "+arrayDesc+"\n- concat_space"),
				warning(rng(2, 0, 13), "array_syntax, concat_space", noteMany+"\n- array_syntax: "+arrayDesc+"\n- concat_space"),
			},
		},
		{
			name:     "unresolved rule goes to the first changed range when every line is claimed",
			combined: "--- a\n+++ b\n@@ -2 +2 @@\n-$a = array(1);\n+$a = [1];\n",
			results:  []isolatedRuleResult{array(isolatedArraySyntax), concat("")},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax", arrayDesc),
				warning(rng(1, 0, 14), "concat_space", concatDesc+noteOne),
			},
		},
		{
			name:     "no parseable change in the combined diff still reports the rules",
			combined: "",
			results:  []isolatedRuleResult{array(""), concat("")},
			want: []protocol.Diagnostic{
				warning(protocol.Range{}, "array_syntax, concat_space", noteMany+"\n- array_syntax: "+arrayDesc+"\n- concat_space: "+concatDesc),
			},
		},
		{
			name: "isolated insertion right after a combined change is kept",
			// Combined: line 1 changed and a blank line inserted before line 2.
			combined: "--- a\n+++ b\n@@ -1,3 +1,4 @@\n <?php\n-$a = array(1);\n+$a = [1];\n+\n echo $a;\n",
			results: []isolatedRuleResult{
				array(isolatedArraySyntax),
				{Rule: "blank_line_before_statement", Description: "Blank desc.", Diff: "--- a\n+++ b\n@@ -2,2 +2,3 @@\n $a = array(1);\n+\n echo $a;\n"},
			},
			want: []protocol.Diagnostic{
				warning(rng(1, 0, 14), "array_syntax", arrayDesc),
				warning(rng(2, 0, 0), "blank_line_before_statement", "Blank desc."),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := dp.multiRuleDiagnostics(tt.combined, tt.results)
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("multiRuleDiagnostics()\n got: %+v\nwant: %+v", got, tt.want)
			}
		})
	}
}

func TestPhpCsFixer_singleRuleDiagnostics(t *testing.T) {
	dp := NewPhpCsFixer(config.DiagnosticsProvider{})

	got := dp.singleRuleDiagnostics(combinedTwoRulesDiff, "array_syntax", "Array desc.")
	want := []protocol.Diagnostic{
		warning(rng(1, 0, 14), "array_syntax", "Array desc."),
		warning(rng(2, 0, 13), "array_syntax", "Array desc."),
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("singleRuleDiagnostics()\n got: %+v\nwant: %+v", got, want)
	}
}

func TestChangedOriginalLines(t *testing.T) {
	tests := []struct {
		name string
		diff string
		want map[uint32]bool
	}{
		{name: "empty diff", diff: "", want: map[uint32]bool{}},
		{
			name: "replacement marks only the replaced lines",
			diff: combinedTwoRulesDiff,
			want: map[uint32]bool{1: true, 2: true},
		},
		{
			name: "extra added line after a replacement marks its insertion point",
			diff: "--- a\n+++ b\n@@ -1,3 +1,4 @@\n <?php\n-$a = array(1);\n+$a = [1];\n+\n echo $a;\n",
			want: map[uint32]bool{1: true, 2: true},
		},
		{
			name: "pure insertion",
			diff: "--- a\n+++ b\n@@ -1,2 +1,3 @@\n line 1\n+\n line 2\n",
			want: map[uint32]bool{1: true},
		},
		{
			name: "removed line starting with -- is content, not a header",
			diff: "--- a\n+++ b\n@@ -1,2 +1,1 @@\n <?php\n---$i;\n",
			want: map[uint32]bool{1: true},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := changedOriginalLines(tt.diff); !reflect.DeepEqual(got, tt.want) {
				t.Errorf("changedOriginalLines() = %v, want %v", got, tt.want)
			}
		})
	}
}
