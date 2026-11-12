package utils_test

import (
	"errors"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/utils"
)

func TestApplyUnifiedDiff(t *testing.T) {
	tests := []struct {
		name     string
		original string
		diff     string
		expected string
		wantErr  bool
	}{
		{
			name: "simple single line change",
			original: `line 1
line 2
line 3`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,3 +1,3 @@
 line 1
-line 2
+line TWO
 line 3`,
			expected: `line 1
line TWO
line 3`,
			wantErr: false,
		},
		{
			name: "multiple changes in one hunk",
			original: `<?php
function hello() {
    echo "world";
}
?>`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,5 +1,6 @@
 <?php
-function hello() {
-    echo "world";
+function hello()
+{
+    echo 'world';
 }
 ?>`,
			expected: `<?php
function hello()
{
    echo 'world';
}
?>`,
			wantErr: false,
		},
		{
			name: "adding lines at beginning",
			original: `line 2
line 3`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,3 @@
+line 1
 line 2
 line 3`,
			expected: `line 1
line 2
line 3`,
			wantErr: false,
		},
		{
			name: "adding lines at end",
			original: `line 1
line 2`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,3 @@
 line 1
 line 2
+line 3`,
			expected: `line 1
line 2
line 3`,
			wantErr: false,
		},
		{
			name: "removing lines",
			original: `line 1
line 2
line 3
line 4`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,4 +1,2 @@
 line 1
-line 2
-line 3
 line 4`,
			expected: `line 1
line 4`,
			wantErr: false,
		},
		{
			name:     "empty diff returns original",
			original: "original content",
			diff:     "",
			expected: "original content",
			wantErr:  false,
		},
		{
			name:     "whitespace-only diff returns original",
			original: "original content",
			diff:     "   \n\n  \t\n",
			expected: "original content",
			wantErr:  false,
		},
		{
			name: "complex multi-hunk diff",
			original: `line 1
line 2
line 3
line 4
line 5
line 6
line 7
line 8`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,3 +1,3 @@
 line 1
-line 2
+line TWO
 line 3
@@ -5,4 +5,4 @@
 line 5
-line 6
+line SIX
 line 7
 line 8`,
			expected: `line 1
line TWO
line 3
line 4
line 5
line SIX
line 7
line 8`,
			wantErr: false,
		},
		{
			name: "php-cs-fixer style diff - array formatting",
			original: `<?php
$array = array(1, 2, 3);`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,6 @@
 <?php
-$array = array(1, 2, 3);
+$array = [
+    1,
+    2,
+    3,
+];`,
			expected: `<?php
$array = [
    1,
    2,
    3,
];`,
			wantErr: false,
		},
		{
			name: "php-cs-fixer style diff - whitespace changes",
			original: `<?php
if($test){
echo "hello";
}`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,4 +1,4 @@
 <?php
-if($test){
-echo "hello";
+if ($test) {
+    echo 'hello';
 }`,
			expected: `<?php
if ($test) {
    echo 'hello';
}`,
			wantErr: false,
		},
		{
			name: "diff with context lines",
			original: `line 1
line 2
line 3
line 4
line 5`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,5 +1,5 @@
 line 1
 line 2
-line 3
+line THREE
 line 4
 line 5`,
			expected: `line 1
line 2
line THREE
line 4
line 5`,
			wantErr: false,
		},
		{
			name:     "entire file replacement",
			original: "old line 1\nold line 2",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,2 @@
-old line 1
-old line 2
+new line 1
+new line 2`,
			expected: `new line 1
new line 2`,
			wantErr: false,
		},
		{
			name: "diff with trailing newline handling",
			original: `line 1
line 2
`,
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,2 @@
-line 1
+line ONE
 line 2`,
			expected: `line ONE
line 2
`,
			wantErr: false,
		},
		{
			name:     "empty original content",
			original: "",
			diff: `--- a/test.php
+++ b/test.php
@@ -0,0 +1,2 @@
+new line 1
+new line 2`,
			// Note: ApplyUnifiedDiff adds a trailing newline when building result
			expected: `new line 1
new line 2
`,
			wantErr: false,
		},
		{
			name:     "malformed hunk header is an error",
			original: "line 1\nline 2",
			diff: `--- a/test.php
+++ b/test.php
@@ invalid @@
 line 1
 line 2`,
			expected: "line 1\nline 2",
			wantErr:  true,
		},
		{
			name:     "diff with only header lines has no hunks",
			original: "line 1\nline 2",
			diff: `--- a/test.php
+++ b/test.php`,
			expected: "line 1\nline 2",
			wantErr:  true,
		},
		{
			name:     "very long lines",
			original: "short\n" + string(make([]byte, 10000)) + "\nshort",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,3 +1,3 @@
-short
+modified
 ` + string(make([]byte, 10000)) + `
 short`,
			expected: "modified\n" + string(make([]byte, 10000)) + "\nshort",
			wantErr:  false,
		},
		{
			name:     "adding a final newline",
			original: "<?php\necho 1;",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n <?php\n-echo 1;\n\\ No newline at end of file\n+echo 1;",
			expected: "<?php\necho 1;\n",
			wantErr:  false,
		},
		{
			name:     "adding a final newline with trailing diff newline",
			original: "<?php\necho 1;",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n <?php\n-echo 1;\n\\ No newline at end of file\n+echo 1;\n",
			expected: "<?php\necho 1;\n",
			wantErr:  false,
		},
		{
			name:     "removing a final newline",
			original: "<?php\necho 1;\n",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n <?php\n-echo 1;\n+echo 1;\n\\ No newline at end of file",
			expected: "<?php\necho 1;",
			wantErr:  false,
		},
		{
			name:     "last line changed, both sides lack a final newline",
			original: "<?php\necho \"a\";",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n <?php\n-echo \"a\";\n\\ No newline at end of file\n+echo 'a';\n\\ No newline at end of file",
			expected: "<?php\necho 'a';",
			wantErr:  false,
		},
		{
			name:     "unchanged last line, both sides lack a final newline",
			original: "<?php\necho \"a\";\necho 1;",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n <?php\n-echo \"a\";\n+echo 'a';\n echo 1;\n\\ No newline at end of file",
			expected: "<?php\necho 'a';\necho 1;",
			wantErr:  false,
		},
		{
			name:     "last line changed, both sides have a final newline",
			original: "<?php\necho \"a\";\n",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n <?php\n-echo \"a\";\n+echo 'a';",
			expected: "<?php\necho 'a';\n",
			wantErr:  false,
		},
		{
			name:     "change in the middle of a file lacking a final newline",
			original: "line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7",
			diff:     "--- Original\n+++ New\n@@ -2,3 +2,3 @@\n line 2\n-line 3\n+line THREE\n line 4",
			expected: "line 1\nline 2\nline THREE\nline 4\nline 5\nline 6\nline 7",
			wantErr:  false,
		},
		{
			name:     "change in the middle of a file with a final newline",
			original: "line 1\nline 2\nline 3\nline 4\nline 5\nline 6\nline 7\n",
			diff:     "--- Original\n+++ New\n@@ -2,3 +2,3 @@\n line 2\n-line 3\n+line THREE\n line 4",
			expected: "line 1\nline 2\nline THREE\nline 4\nline 5\nline 6\nline 7\n",
			wantErr:  false,
		},
		{
			name:     "hunk header without counts",
			original: "a\nb\nc\n",
			diff:     "@@ -3 +3 @@\n-c\n+C",
			expected: "a\nb\nC\n",
			wantErr:  false,
		},
		{
			name:     "hunk header without old count",
			original: "a\nb\nc\n",
			diff:     "--- Original\n+++ New\n@@ -3 +3,2 @@\n-c\n+C\n+D",
			expected: "a\nb\nC\nD\n",
			wantErr:  false,
		},
		{
			name:     "hunk header without new count",
			original: "a\nb\nc\nd\n",
			diff:     "--- Original\n+++ New\n@@ -3,2 +3 @@\n-c\n-d\n+CD",
			expected: "a\nb\nCD\n",
			wantErr:  false,
		},
		{
			name:     "later hunk header without counts",
			original: "a\nb\nc\nd\ne\n",
			diff:     "--- Original\n+++ New\n@@ -1,2 +1,2 @@\n-a\n+A\n b\n@@ -5 +5 @@\n-e\n+E",
			expected: "A\nb\nc\nd\nE\n",
			wantErr:  false,
		},
		{
			name:     "pure insertion goes after the named original line",
			original: "a\nb\nc\n",
			diff:     "--- Original\n+++ New\n@@ -2,0 +3 @@\n+inserted",
			expected: "a\nb\ninserted\nc\n",
			wantErr:  false,
		},
		{
			name:     "added line starting with ++ is content, not a header",
			original: "<?php\n$i = 0;\n$i++;\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n <?php\n $i = 0;\n-$i++;\n+++$i;",
			expected: "<?php\n$i = 0;\n++$i;\n",
			wantErr:  false,
		},
		{
			name:     "removed line starting with -- is content, not a header",
			original: "<?php\n--$i;\necho $i;\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,2 @@\n <?php\n---$i;\n echo $i;",
			expected: "<?php\necho $i;\n",
			wantErr:  false,
		},
		{
			name:     "removed line starting with '-- ' is content, not a header",
			original: "<?php\n$q = <<<SQL\n-- legacy\nSELECT 1;\nSQL;\n",
			diff:     "--- Original\n+++ New\n@@ -1,5 +1,4 @@\n <?php\n $q = <<<SQL\n--- legacy\n SELECT 1;\n SQL;",
			expected: "<?php\n$q = <<<SQL\nSELECT 1;\nSQL;\n",
			wantErr:  false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := utils.ApplyUnifiedDiff(tt.original, tt.diff)

			// Check error expectation
			if tt.wantErr && err == nil {
				t.Error("Expected error but got none")
				return
			}
			if !tt.wantErr && err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			// Check result
			if result != tt.expected {
				t.Errorf("\n=== ApplyUnifiedDiff() Result Mismatch ===\n"+
					"Got:\n%q\n\n"+
					"Want:\n%q\n"+
					"=====================================",
					result, tt.expected)
			}
		})
	}
}

// TestApplyUnifiedDiff_Verification covers diffs that don't apply cleanly to
// the given original: they must fail (returning the original unchanged)
// instead of producing wrong content.
func TestApplyUnifiedDiff_Verification(t *testing.T) {
	const decoratedOriginal = "<?php\n$a=1;\n$b=2;\n$c=3;\n$d=4;\n"
	const decoratedDiff = "   1) php://stdin\n      ---------- begin diff ----------\n--- Original\n+++ New\n@@ -1,5 +1,5 @@\n <?php\n-$a=1;\n+$a = 1;\n $b=2;\n $c=3;\n $d=4;\n      ----------- end diff -----------"

	tests := []struct {
		name      string
		original  string
		diff      string
		expected  string
		wantErr   bool
		wantErrIs error
	}{
		{
			name:     "context line mismatch",
			original: "a\nb\nc\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n a\n-b\n+B\n x",
			expected: "a\nb\nc\n",
			wantErr:  true,
		},
		{
			name:     "removed line mismatch",
			original: "a\nb\nc\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n a\n-x\n+B\n c",
			expected: "a\nb\nc\n",
			wantErr:  true,
		},
		{
			name:     "trailing whitespace difference is a mismatch",
			original: "a\nb \n",
			diff:     "@@ -1,2 +1,2 @@\n a\n-b\n+B",
			expected: "a\nb \n",
			wantErr:  true,
		},
		{
			name:     "php-cs-fixer text report decoration around the diff",
			original: decoratedOriginal,
			diff:     decoratedDiff,
			expected: "<?php\n$a = 1;\n$b=2;\n$c=3;\n$d=4;\n",
		},
		{
			name:     "decorated diff with report footer and trailing newlines",
			original: decoratedOriginal,
			diff:     decoratedDiff + "\n\nFound 1 of 1 files that can be fixed in 0.010 seconds, 14.00 MB memory used\n",
			expected: "<?php\n$a = 1;\n$b=2;\n$c=3;\n$d=4;\n",
		},
		{
			name:     "unparseable hunk header",
			original: "a\nb\n",
			diff:     "@@ -x,1 +1,1 @@\n-a\n+A",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "hunk header missing closing @@",
			original: "a\nb\n",
			diff:     "@@ -1,1 +1,1\n-a\n+A",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "start line 0 with a non-zero count",
			original: "a\nb\n",
			diff:     "@@ -0,1 +1,1 @@\n-a\n+A",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "hunk runs past the end of the original",
			original: "a\nb\n",
			diff:     "@@ -2,2 +2,2 @@\n b\n-c\n+C",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "hunk starts past the end of the original",
			original: "a\nb\n",
			diff:     "@@ -5 +5 @@\n-e\n+E",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "absurd hunk header numbers don't overflow the bounds check",
			original: "a\nb\n",
			diff:     "@@ -9223372036854775807,9223372036854775807 +1 @@\n-a",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "overlapping hunks",
			original: "a\nb\nc\nd\n",
			diff:     "@@ -1,2 +1,2 @@\n-a\n+A\n b\n@@ -2,2 +2,2 @@\n-b\n+B\n c",
			expected: "a\nb\nc\nd\n",
			wantErr:  true,
		},
		{
			name:     "hunks out of order",
			original: "a\nb\nc\nd\n",
			diff:     "@@ -4 +4 @@\n-d\n+D\n@@ -1 +1 @@\n-a\n+A",
			expected: "a\nb\nc\nd\n",
			wantErr:  true,
		},
		{
			name:     "hunk body longer than its header counts",
			original: "a\nb\n",
			diff:     "@@ -1 +1 @@\n-a\n+A\n+extra",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:     "hunk body shorter than its header counts",
			original: "a\nb\nc\n",
			diff:     "@@ -1,3 +1,3 @@\n-a\n+A\n b",
			expected: "a\nb\nc\n",
			wantErr:  true,
		},
		{
			name:     "hunk truncated by the next hunk header",
			original: "a\nb\nc\nd\n",
			diff:     "@@ -1,2 +1,2 @@\n-a\n+A\n@@ -4 +4 @@\n-d\n+D",
			expected: "a\nb\nc\nd\n",
			wantErr:  true,
		},
		{
			name:     "diff content before the first hunk",
			original: "a\n",
			diff:     "+stray\n@@ -1 +1 @@\n-a\n+A",
			expected: "a\n",
			wantErr:  true,
		},
		{
			name:     "second file header after a hunk",
			original: "a\nb\n",
			diff:     "--- Original\n+++ New\n@@ -1 +1 @@\n-a\n+A\n--- Other\n+++ Other\n@@ -2 +2 @@\n-b\n+B",
			expected: "a\nb\n",
			wantErr:  true,
		},
		{
			name:      "non-empty garbage with no hunk",
			original:  "a\n",
			diff:      "PHP Warning: something went wrong\nin some file\n",
			expected:  "a\n",
			wantErr:   true,
			wantErrIs: utils.ErrNoHunks,
		},
		{
			name:     "empty diff is no change",
			original: "a\r\nb\n",
			diff:     "",
			expected: "a\r\nb\n",
		},
		{
			name:     "newline-only diff is no change",
			original: "a\n",
			diff:     "\n\n",
			expected: "a\n",
		},
		{
			name:     "CRLF content round-trips",
			original: "<?php\r\n$a=1;\r\n$b=2;\r\n",
			diff:     "--- Original\r\n+++ New\r\n@@ -1,3 +1,3 @@\r\n <?php\r\n-$a=1;\r\n+$a = 1;\r\n $b=2;\r\n",
			expected: "<?php\r\n$a = 1;\r\n$b=2;\r\n",
		},
		{
			name:     "CRLF buffer with a diff that lost its carriage returns",
			original: "<?php\r\n$a=1;\r\n$b=2;\r\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n <?php\n-$a=1;\n+$a = 1;\n $b=2;\n",
			expected: "<?php\r\n$a=1;\r\n$b=2;\r\n",
			wantErr:  true,
		},
		{
			name:     "empty line is an empty context line",
			original: "<?php\n\n$a=1;\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n <?php\n\n-$a=1;\n+$a = 1;",
			expected: "<?php\n\n$a = 1;\n",
		},
		{
			name:     "empty context line must match an empty original line",
			original: "<?php\nx\n$a=1;\n",
			diff:     "--- Original\n+++ New\n@@ -1,3 +1,3 @@\n <?php\n\n-$a=1;\n+$a = 1;",
			expected: "<?php\nx\n$a=1;\n",
			wantErr:  true,
		},
		{
			name:     "whitespace-only final added line is kept",
			original: "a\nb\n",
			diff:     "@@ -1,2 +1,2 @@\n a\n-b\n+    \n",
			expected: "a\n    \n",
		},
		{
			name:     "final blank context line before the trailing newline",
			original: "a\nb\n\n",
			diff:     "@@ -1,3 +1,3 @@\n-a\n+A\n b\n \n",
			expected: "A\nb\n\n",
		},
		{
			name:     "no-newline marker for an original that has a final newline",
			original: "<?php\necho 1;\n",
			diff:     "@@ -1,2 +1,2 @@\n <?php\n-echo 1;\n\\ No newline at end of file\n+echo 1;",
			expected: "<?php\necho 1;\n",
			wantErr:  true,
		},
		{
			name:     "no-newline marker on a line that is not the last",
			original: "a\nb\nc",
			diff:     "@@ -1 +1 @@\n-a\n+A\n\\ No newline at end of file",
			expected: "a\nb\nc",
			wantErr:  true,
		},
		{
			name:     "no-newline marker outside a hunk",
			original: "a\n",
			diff:     "\\ No newline at end of file\n@@ -1 +1 @@\n-a\n+A",
			expected: "a\n",
			wantErr:  true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := utils.ApplyUnifiedDiff(tt.original, tt.diff)
			if tt.wantErr && err == nil {
				t.Errorf("Expected error but got none (result %q)", result)
				return
			}
			if !tt.wantErr && err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}
			if tt.wantErrIs != nil && !errors.Is(err, tt.wantErrIs) {
				t.Errorf("Expected error %v, got %v", tt.wantErrIs, err)
			}
			if result != tt.expected {
				t.Errorf("\nGot:\n%q\n\nWant:\n%q", result, tt.expected)
			}
		})
	}
}

func TestHunkStartOffset(t *testing.T) {
	tests := []struct {
		header     string
		wantOffset int
		wantOk     bool
	}{
		{header: "@@ -1,3 +1,3 @@", wantOffset: 0, wantOk: true},
		{header: "@@ -10,7 +10,8 @@ function foo()", wantOffset: 9, wantOk: true},
		{header: "@@ -3 +3 @@", wantOffset: 2, wantOk: true},
		{header: "@@ -3 +3,2 @@", wantOffset: 2, wantOk: true},
		{header: "@@ -1,3 +1 @@", wantOffset: 0, wantOk: true},
		{header: "@@ -2,0 +3 @@", wantOffset: 2, wantOk: true},
		{header: "@@ -0,0 +1,2 @@", wantOffset: 0, wantOk: true},
		{header: "@@ invalid @@", wantOffset: 0, wantOk: false},
	}

	for _, tt := range tests {
		t.Run(tt.header, func(t *testing.T) {
			offset, ok := utils.HunkStartOffset(tt.header)
			if offset != tt.wantOffset || ok != tt.wantOk {
				t.Errorf("HunkStartOffset(%q) = (%d, %v), want (%d, %v)", tt.header, offset, ok, tt.wantOffset, tt.wantOk)
			}
		})
	}
}

// TestApplyUnifiedDiff_EdgeCases tests specific edge cases that need special attention
func TestApplyUnifiedDiff_EdgeCases(t *testing.T) {
	tests := []struct {
		name     string
		original string
		diff     string
		expected string
	}{
		{
			name:     "diff with no changes (only context)",
			original: "line 1\nline 2\nline 3",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,3 +1,3 @@
 line 1
 line 2
 line 3`,
			expected: "line 1\nline 2\nline 3",
		},
		{
			name:     "adding line in middle of file",
			original: "line 1\nline 3",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,3 @@
 line 1
+line 2
 line 3`,
			expected: "line 1\nline 2\nline 3",
		},
		{
			name:     "multiple consecutive additions",
			original: "line 1\nline 5",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,2 +1,5 @@
 line 1
+line 2
+line 3
+line 4
 line 5`,
			expected: "line 1\nline 2\nline 3\nline 4\nline 5",
		},
		{
			name:     "multiple consecutive deletions",
			original: "line 1\nline 2\nline 3\nline 4\nline 5",
			diff: `--- a/test.php
+++ b/test.php
@@ -1,5 +1,2 @@
 line 1
-line 2
-line 3
-line 4
 line 5`,
			expected: "line 1\nline 5",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := utils.ApplyUnifiedDiff(tt.original, tt.diff)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if result != tt.expected {
				t.Errorf("\nGot:\n%q\n\nWant:\n%q", result, tt.expected)
			}
		})
	}
}

// TestApplyUnifiedDiff_RealWorldExamples tests with actual php-cs-fixer output examples
func TestApplyUnifiedDiff_RealWorldExamples(t *testing.T) {
	tests := []struct {
		name     string
		original string
		diff     string
		expected string
	}{
		{
			name: "real php-cs-fixer - single_quote rule",
			original: `<?php
echo "Hello World";`,
			diff: `--- a.php
+++ b.php
@@ -1,2 +1,2 @@
 <?php
-echo "Hello World";
+echo 'Hello World';`,
			expected: `<?php
echo 'Hello World';`,
		},
		{
			name: "real php-cs-fixer - braces rule",
			original: `<?php
function test(){
return true;
}`,
			diff: `--- a.php
+++ b.php
@@ -1,4 +1,5 @@
 <?php
-function test(){
-return true;
+function test()
+{
+    return true;
 }`,
			expected: `<?php
function test()
{
    return true;
}`,
		},
		{
			name: "real php-cs-fixer - no_unused_imports rule",
			original: `<?php
use Vendor\Package\ClassA;
use Vendor\Package\ClassB;

$a = new ClassA();`,
			diff: `--- a.php
+++ b.php
@@ -1,5 +1,4 @@
 <?php
 use Vendor\Package\ClassA;
-use Vendor\Package\ClassB;
 
 $a = new ClassA();`,
			expected: `<?php
use Vendor\Package\ClassA;

$a = new ClassA();`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result, err := utils.ApplyUnifiedDiff(tt.original, tt.diff)
			if err != nil {
				t.Fatalf("Unexpected error: %v", err)
			}
			if result != tt.expected {
				t.Errorf("\nGot:\n%s\n\nWant:\n%s", result, tt.expected)
			}
		})
	}
}
