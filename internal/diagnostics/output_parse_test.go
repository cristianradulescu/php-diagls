package diagnostics

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/container"
	"go.lsp.dev/protocol"
)

func TestPhpStan_diagnosticsFromReport(t *testing.T) {
	dp := NewPhpStan(config.DiagnosticsProvider{})

	// Real phpstan --error-format=json shape.
	raw := `{
	  "totals": {"errors": 0, "file_errors": 2},
	  "files": {
	    "/app/src/Foo.php": {
	      "errors": 2,
	      "messages": [
	        {"message": "Method Foo::bar() has no return type specified.", "line": 12, "ignorable": true, "identifier": "missingType.return"},
	        {"message": "Undefined variable: $x", "line": 0, "ignorable": false}
	      ]
	    }
	  },
	  "errors": []
	}`
	var report PhpstanOutputResult
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}

	diags, err := dp.diagnosticsFromReport(report, "src/Foo.php")
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(diags) != 2 {
		t.Fatalf("expected 2 diagnostics, got %d", len(diags))
	}

	byMsg := map[string]protocol.Diagnostic{}
	for _, d := range diags {
		byMsg[d.Message] = d
	}
	warn := byMsg["Method Foo::bar() has no return type specified."]
	if warn.Range.Start.Line != 11 || warn.Severity != protocol.DiagnosticSeverityWarning || warn.Code != "missingType.return" || warn.Source != "phpstan" {
		t.Errorf("unexpected ignorable diagnostic: %+v", warn)
	}
	fatal := byMsg["Undefined variable: $x"]
	if fatal.Range.Start.Line != 0 || fatal.Severity != protocol.DiagnosticSeverityError || fatal.Code != nil {
		t.Errorf("unexpected non-ignorable diagnostic: %+v", fatal)
	}
}

func TestPhpStan_diagnosticsFromReport_SurfacesTopLevelErrors(t *testing.T) {
	dp := NewPhpStan(config.DiagnosticsProvider{})
	report := PhpstanOutputResult{Errors: []string{"Config file phpstan.neon does not exist.", "second"}}

	diags, err := dp.diagnosticsFromReport(report, "src/Foo.php")
	if len(diags) != 0 {
		t.Errorf("expected no diagnostics, got %d", len(diags))
	}
	if err == nil || !strings.Contains(err.Error(), "phpstan.neon does not exist") || !strings.Contains(err.Error(), "second") {
		t.Errorf("expected both errors surfaced, got %v", err)
	}
}

func TestPhpStan_diagnosticsFromReport_FiltersByFile(t *testing.T) {
	dp := NewPhpStan(config.DiagnosticsProvider{})

	type msg struct {
		Message string `json:"message"`
		Line    int    `json:"line"`
	}
	type file struct {
		Messages []msg `json:"messages"`
	}

	tests := []struct {
		name         string
		relativePath string
		files        map[string][]msg
		want         []string // messages, in order
	}{
		{
			name:         "single matching absolute key",
			relativePath: "src/Foo.php",
			files:        map[string][]msg{"/app/src/Foo.php": {{"foo", 3}}},
			want:         []string{"foo"},
		},
		{
			name:         "trait error for another file is excluded",
			relativePath: "src/Bar.php",
			files: map[string][]msg{
				"/app/src/Bar.php": {{"bar", 5}},
				"/app/src/FooTrait.php (in context of class App\\Bar)": {{"in trait", 2}},
			},
			want: []string{"bar"},
		},
		{
			name:         "trait error is excluded even when nothing else is reported",
			relativePath: "src/Bar.php",
			files: map[string][]msg{
				"/app/src/FooTrait.php (in context of class App\\Bar)": {{"in trait", 2}},
			},
			want: nil,
		},
		{
			name:         "analysed trait file keeps its context-suffixed errors",
			relativePath: "src/FooTrait.php",
			files: map[string][]msg{
				"/app/src/FooTrait.php (in context of class App\\Bar)":  {{"in trait", 2}},
				"/app/src/FooTrait.php (in context of anonymous class)": {{"in trait", 2}},
			},
			want: []string{"in trait (in context of anonymous class)", "in trait (in context of class App\\Bar)"},
		},
		{
			name:         "unrelated other file is excluded",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/app/src/Foo.php":       {{"foo", 1}},
				"/app/config/boot.php":   {{"boot", 1}},
				"/app/src/Foo.php.bak":   {{"bak", 1}},
				"/app/src/Sub/Other.php": {{"other", 1}},
			},
			want: []string{"foo"},
		},
		{
			name:         "relative and dot-prefixed keys match",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"src/Foo.php":   {{"relative", 1}},
				"./src/Foo.php": {{"dotted", 2}},
			},
			want: []string{"relative", "dotted"},
		},
		{
			name:         "suffix must sit on a path-segment boundary",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/app/src/Foo.php":         {{"foo", 1}},
				"/app/other/xsrc/Foo.php":  {{"xsrc", 1}},
				"/app/src/Foo.php/Foo.php": {{"nested", 1}},
			},
			want: []string{"foo"},
		},
		{
			name:         "nothing matches by path: single same-named file is accepted",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/var/www/html/lib/Foo.php": {{"mapped", 4}},
				"/var/www/html/boot.php":    {{"boot", 1}},
			},
			want: []string{"mapped"},
		},
		{
			name:         "nothing matches by path: ambiguous same-named files are dropped",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/a/Foo.php": {{"a", 1}},
				"/b/Foo.php": {{"b", 1}},
			},
			want: nil,
		},
		{
			name:         "fallback is not used when something matched by path",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/app/src/Foo.php": {{"foo", 1}},
				"/app/lib/Foo.php": {{"lib", 1}},
			},
			want: []string{"foo"},
		},
		{
			name:         "sorted by line, stable within a line",
			relativePath: "src/Foo.php",
			files: map[string][]msg{
				"/app/src/Foo.php": {{"l9", 9}, {"l2a", 2}, {"l0", 0}, {"l2b", 2}, {"l1", 1}},
			},
			want: []string{"l0", "l1", "l2a", "l2b", "l9"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			files := map[string]file{}
			for k, v := range tt.files {
				files[k] = file{Messages: v}
			}
			raw, err := json.Marshal(map[string]any{"files": files, "errors": []string{}})
			if err != nil {
				t.Fatal(err)
			}
			var report PhpstanOutputResult
			if err := json.Unmarshal(raw, &report); err != nil {
				t.Fatal(err)
			}

			// Repeat to catch map-order nondeterminism.
			for range 20 {
				diags, err := dp.diagnosticsFromReport(report, tt.relativePath)
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				var got []string
				for _, d := range diags {
					got = append(got, d.Message)
				}
				if strings.Join(got, "|") != strings.Join(tt.want, "|") {
					t.Fatalf("got %q, want %q", got, tt.want)
				}
			}
		})
	}
}

func TestPhpStan_diagnosticsFromReport_ErrorsAlongsideFilteredDiagnostics(t *testing.T) {
	dp := NewPhpStan(config.DiagnosticsProvider{})
	raw := `{
	  "files": {
	    "/app/src/Foo.php": {"messages": [{"message": "foo", "line": 3, "ignorable": true}]},
	    "/app/src/Other.php": {"messages": [{"message": "other", "line": 1, "ignorable": true}]}
	  },
	  "errors": ["Bootstrap file boot.php does not exist."]
	}`
	var report PhpstanOutputResult
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}

	diags, err := dp.diagnosticsFromReport(report, "src/Foo.php")
	if len(diags) != 1 || diags[0].Message != "foo" || diags[0].Range.Start.Line != 2 {
		t.Errorf("expected only the Foo.php diagnostic, got %+v", diags)
	}
	if err == nil || !strings.Contains(err.Error(), "boot.php does not exist") {
		t.Errorf("expected top-level error surfaced, got %v", err)
	}
}

func TestSplitPhpstanFileKey(t *testing.T) {
	tests := []struct {
		key, wantPath, wantContext string
	}{
		{"/app/src/Foo.php", "/app/src/Foo.php", ""},
		{"/app/src/T.php (in context of class App\\Bar)", "/app/src/T.php", "class App\\Bar"},
		{"/app/src/T.php (in context of anonymous class)", "/app/src/T.php", "anonymous class"},
		{"/app/dir (in context of x/T.php", "/app/dir (in context of x/T.php", ""},
	}
	for _, tt := range tests {
		gotPath, gotContext := splitPhpstanFileKey(tt.key)
		if gotPath != tt.wantPath || gotContext != tt.wantContext {
			t.Errorf("splitPhpstanFileKey(%q) = (%q, %q), want (%q, %q)", tt.key, gotPath, gotContext, tt.wantPath, tt.wantContext)
		}
	}
}

func TestPhpLint_diagnosticsFromOutput(t *testing.T) {
	dp := NewPhpLint(config.DiagnosticsProvider{})
	ok := &container.CommandResult{ExitCode: 0}
	failed := &container.CommandResult{ExitCode: 255}

	tests := []struct {
		name     string
		output   string
		result   *container.CommandResult
		wantLine uint32
		wantMsg  string
		wantErr  string
	}{
		{
			name:   "clean file",
			output: "No syntax errors detected in src/Foo.php\n",
			result: ok,
		},
		{
			name:   "clean file with deprecation notice first",
			output: "Deprecated: Optional parameter declared before required in src/Foo.php on line 3\nNo syntax errors detected in src/Foo.php\n",
			result: ok,
		},
		{
			name:     "parse error on stdout",
			output:   "PHP Parse error:  syntax error, unexpected token \"}\" in src/Foo.php on line 7\nErrors parsing src/Foo.php\n",
			result:   failed,
			wantLine: 6,
			wantMsg:  "syntax error, unexpected token \"}\"",
		},
		{
			name:     "fatal error without PHP prefix",
			output:   "Fatal error: Cannot redeclare foo() in /app/src/Foo.php on line 1\n",
			result:   failed,
			wantLine: 0,
			wantMsg:  "Cannot redeclare foo()",
		},
		{
			name:    "unrecognised failure is an error",
			output:  "Error response from daemon: No such container: php\n",
			result:  &container.CommandResult{ExitCode: 1},
			wantErr: "php -l failed (exit 1)",
		},
		{
			name:    "command error is propagated",
			output:  "",
			result:  &container.CommandResult{ExitCode: -1, Err: errors.New("docker missing")},
			wantErr: "docker missing",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			diags, err := dp.diagnosticsFromOutput(tt.output, tt.result)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tt.wantMsg == "" {
				if len(diags) != 0 {
					t.Errorf("expected no diagnostics, got %+v", diags)
				}
				return
			}
			if len(diags) != 1 {
				t.Fatalf("expected 1 diagnostic, got %d", len(diags))
			}
			d := diags[0]
			if d.Range.Start.Line != tt.wantLine || d.Message != tt.wantMsg || d.Severity != protocol.DiagnosticSeverityError || d.Source != "php-lint" {
				t.Errorf("unexpected diagnostic: %+v", d)
			}
		})
	}
}

func TestMago_diagnosticsFromReport(t *testing.T) {
	dp := NewMago(config.DiagnosticsProvider{})

	content := []byte("<?php\n\ndeclare(strict_types=1);\n\n$s = \"é😀\"; if ($s == \"x\") { echo $s; }\n")

	// Real `mago lint --reporting-format json` output for content (edits
	// and notes trimmed), plus issues exercising the fallbacks.
	raw := `{"issues": [
	  {"level": "Warning", "code": "identity-comparison", "message": "Use identity comparison ` + "`===`" + `.", "help": "Use ` + "`===`" + `.",
	   "annotations": [
	     {"message": "Other location", "kind": "Secondary", "span": {"file_id": {"name": "src/Utf.php"}, "start": {"offset": 0, "line": 0}, "end": {"offset": 5, "line": 0}}},
	     {"message": "Equality operator is used here", "kind": "Primary", "span": {"file_id": {"name": "src/Utf.php"}, "start": {"offset": 55, "line": 4}, "end": {"offset": 57, "line": 4}}}
	   ]},
	  {"level": "Error", "code": "parse", "message": "Parse error", "annotations": [
	     {"kind": "Primary", "span": {"file_id": {"name": "src/Utf.php"}, "start": {"offset": 9999, "line": 2}, "end": {"offset": 10000, "line": 2}}}
	   ]},
	  {"level": "Note", "code": "elsewhere", "message": "In another file", "annotations": [
	     {"kind": "Primary", "span": {"file_id": {"name": "src/Other.php"}, "start": {"offset": 0, "line": 0}, "end": {"offset": 1, "line": 0}}}
	   ]},
	  {"level": "Help", "message": "No location", "annotations": []}
	]}`
	var report MagoReport
	if err := json.Unmarshal([]byte(raw), &report); err != nil {
		t.Fatal(err)
	}

	diags := dp.diagnosticsFromReport(report, "lint", "src/Utf.php", content)
	if len(diags) != 3 {
		t.Fatalf("expected 3 diagnostics (other-file issue dropped), got %d: %+v", len(diags), diags)
	}

	// Byte offset 55 is 22 bytes into line 4, after "é" (2 bytes, 1 UTF-16
	// unit) and "😀" (4 bytes, 2 UTF-16 units): column 19.
	cmp := diags[0]
	wantRange := protocol.Range{Start: protocol.Position{Line: 4, Character: 19}, End: protocol.Position{Line: 4, Character: 21}}
	if cmp.Range != wantRange {
		t.Errorf("expected range %+v, got %+v", wantRange, cmp.Range)
	}
	if cmp.Severity != protocol.DiagnosticSeverityWarning || cmp.Code != "identity-comparison" || cmp.Source != "mago lint" {
		t.Errorf("unexpected diagnostic: %+v", cmp)
	}
	if cmp.Message != "Use identity comparison `===`.\nEquality operator is used here\nHelp: Use `===`." {
		t.Errorf("unexpected message: %q", cmp.Message)
	}

	// Offsets outside the file fall back to spanning the reported line.
	parse := diags[1]
	if parse.Range != (protocol.Range{Start: protocol.Position{Line: 2}, End: protocol.Position{Line: 2, Character: 100}}) {
		t.Errorf("unexpected fallback range: %+v", parse.Range)
	}
	if parse.Severity != protocol.DiagnosticSeverityError || parse.Message != "Parse error" {
		t.Errorf("unexpected parse diagnostic: %+v", parse)
	}

	noLocation := diags[2]
	if noLocation.Range.Start.Line != 0 || noLocation.Severity != protocol.DiagnosticSeverityHint || noLocation.Code != nil {
		t.Errorf("unexpected location-less diagnostic: %+v", noLocation)
	}
}

func TestMago_diagnosticsFromReport_WithoutContent(t *testing.T) {
	dp := NewMago(config.DiagnosticsProvider{})
	report := MagoReport{Issues: []MagoIssue{{
		Level:   "Error",
		Code:    "invalid-argument",
		Message: "Invalid argument",
		Annotations: []MagoAnnotation{{
			Kind: "Primary",
			Span: MagoSpan{Start: MagoPosition{Offset: 40, Line: 3}, End: MagoPosition{Offset: 45, Line: 3}},
		}},
	}}}

	// An unreadable file must not lose the diagnostic, only its columns.
	diags := dp.diagnosticsFromReport(report, "analyze", "src/Foo.php", nil)
	if len(diags) != 1 {
		t.Fatalf("expected 1 diagnostic, got %d", len(diags))
	}
	want := protocol.Range{Start: protocol.Position{Line: 3}, End: protocol.Position{Line: 3, Character: 100}}
	if diags[0].Range != want || diags[0].Source != "mago analyze" {
		t.Errorf("unexpected diagnostic: %+v", diags[0])
	}
}

func TestMagoSeverity(t *testing.T) {
	tests := map[string]protocol.DiagnosticSeverity{
		"Error":   protocol.DiagnosticSeverityError,
		"Warning": protocol.DiagnosticSeverityWarning,
		"Note":    protocol.DiagnosticSeverityInformation,
		"Help":    protocol.DiagnosticSeverityHint,
	}
	for level, want := range tests {
		if got := magoSeverity(level); got != want {
			t.Errorf("magoSeverity(%q) = %v, want %v", level, got, want)
		}
	}
}

func TestValidateMagoCommands(t *testing.T) {
	if err := validateMagoCommands(nil); err != nil {
		t.Errorf("empty commands should be valid, got %v", err)
	}
	if err := validateMagoCommands([]string{"lint", "analyze"}); err != nil {
		t.Errorf("lint+analyze should be valid, got %v", err)
	}
	if err := validateMagoCommands([]string{"lint", "format"}); err == nil || !strings.Contains(err.Error(), `"format"`) {
		t.Errorf("expected unsupported command error, got %v", err)
	}
}

func TestMergeMagoDiagnostics(t *testing.T) {
	rng := protocol.Range{Start: protocol.Position{Line: 1, Character: 12}, End: protocol.Position{Line: 1, Character: 13}}
	parse := func(source string) protocol.Diagnostic {
		return protocol.Diagnostic{Range: rng, Code: "parse", Source: source, Message: "Parse error"}
	}
	other := protocol.Diagnostic{Range: rng, Code: "mixed-operand", Source: "mago analyze", Message: "Mixed"}

	merged := mergeMagoDiagnostics([][]protocol.Diagnostic{
		{parse("mago lint")},
		{parse("mago analyze"), other},
	})

	if len(merged) != 2 {
		t.Fatalf("expected the duplicate parse error to be dropped, got %+v", merged)
	}
	if merged[0].Source != "mago lint" || merged[1].Code != "mixed-operand" {
		t.Errorf("unexpected merge result: %+v", merged)
	}
}

func TestMagoFormatResult(t *testing.T) {
	const content = "<?php\necho  1;\n"
	tests := []struct {
		name     string
		content  string
		exitCode int
		stdout   string
		stderr   string
		want     string
		wantErr  string // substring; empty means no error
	}{
		{name: "formatted output", content: content, stdout: "<?php\n\necho 1;\n", want: "<?php\n\necho 1;\n"},
		{name: "unchanged output", content: content, stdout: content, want: content},
		{name: "leading HTML kept", content: "<p>hi</p>\n<?php echo  1;\n", stdout: "<p>hi</p>\n<?php echo 1;\n", want: "<p>hi</p>\n<?php echo 1;\n"},
		{name: "empty stdout", content: content, want: content, wantErr: "mago format exited 0 but printed nothing (stderr: (no output))"},
		{name: "empty stdout shows stderr", content: content, stderr: "WARN something\n", want: content, wantErr: "(stderr: WARN something)"},
		{name: "empty stdout for whitespace-only file", content: "\n\n", want: "\n\n", wantErr: "printed nothing"},
		{name: "whitespace-only stdout", content: content, stdout: "\n \n", want: content, wantErr: "printed only whitespace for a non-empty file"},
		{name: "whitespace-only file stays whitespace", content: "\n\n", stdout: "\n", want: "\n"},
		{name: "non-zero exit", content: content, exitCode: 2, stderr: "error: failed to parse\n", want: content, wantErr: "mago format failed (exit 2): error: failed to parse"},
		{name: "non-zero exit falls back to stdout", content: content, exitCode: 2, stdout: "partial", want: content, wantErr: "mago format failed (exit 2): partial"},
		{name: "empty content, empty stdout", content: "", stdout: "", want: ""},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := magoFormatResult(tt.content, tt.exitCode, []byte(tt.stdout), []byte(tt.stderr))
			if tt.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
				t.Fatalf("expected error containing %q, got %v", tt.wantErr, err)
			}
			if got != tt.want {
				t.Errorf("expected %q, got %q", tt.want, got)
			}
		})
	}
}

// An empty buffer is returned before mago is run: with a nonexistent
// container, reaching docker would fail (exit 1) and return an error.
func TestMago_Format_EmptyContent(t *testing.T) {
	dp := NewMago(config.DiagnosticsProvider{
		Enabled:   true,
		Container: "php-diagls-nonexistent-container",
		Path:      "/usr/local/bin/mago",
		Format:    config.FormatConfig{Enabled: true},
	})
	got, err := dp.Format(t.Context(), File{Path: "/tmp/test.php", RelativePath: "test.php"}, "")
	if err != nil || got != "" {
		t.Errorf("expected empty content and no error, got %q, %v", got, err)
	}
}
