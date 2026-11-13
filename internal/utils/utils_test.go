package utils_test

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/protocol"
)

func TestURIToPath(t *testing.T) {
	tests := []struct {
		name     string
		uri      protocol.DocumentURI
		expected string
	}{
		{
			name:     "standard file URI",
			uri:      "file:///home/user/project/file.php",
			expected: "/home/user/project/file.php",
		},
		{
			name:     "file URI with spaces",
			uri:      "file:///home/user/my%20project/file.php",
			expected: "/home/user/my project/file.php",
		},
		{
			name:     "file URI with non-ASCII characters",
			uri:      "file:///home/user/caf%C3%A9/file.php",
			expected: "/home/user/café/file.php",
		},
		{
			name:     "file URI with parentheses",
			uri:      "file:///home/user/proj%20(copy)/file.php",
			expected: "/home/user/proj (copy)/file.php",
		},
		{
			name:     "non-file scheme is returned unchanged",
			uri:      "untitled:Untitled-1",
			expected: "untitled:Untitled-1",
		},
		{
			name:     "Windows file URI",
			uri:      "file:///C:/Users/user/project/file.php",
			expected: "/C:/Users/user/project/file.php",
		},
		{
			name:     "relative path URI",
			uri:      "file://./file.php",
			expected: "./file.php",
		},
		{
			name:     "URI without file prefix",
			uri:      "/home/user/file.php",
			expected: "/home/user/file.php",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.URIToPath(tt.uri)
			if result != tt.expected {
				t.Errorf("URIToPath(%s) = %s; expected %s", tt.uri, result, tt.expected)
			}
		})
	}
}

func TestRelativeToRoot(t *testing.T) {
	sep := string(filepath.Separator)
	tests := []struct {
		name     string
		root     string
		filePath string
		wantRel  string
		wantOk   bool
	}{
		{name: "file at root", root: "/proj", filePath: "/proj/a.php", wantRel: "a.php", wantOk: true},
		{name: "nested file", root: "/proj", filePath: "/proj/src/Deep/A.php", wantRel: filepath.Join("src", "Deep", "A.php"), wantOk: true},
		{name: "root with trailing separator", root: "/proj/", filePath: "/proj/src/a.php", wantRel: filepath.Join("src", "a.php"), wantOk: true},
		{name: "unclean root", root: "/proj/src/..", filePath: "/proj/a.php", wantRel: "a.php", wantOk: true},
		{name: "dot-dot staying inside", root: "/proj", filePath: "/proj/src/../lib/a.php", wantRel: filepath.Join("lib", "a.php"), wantOk: true},
		{name: "name starting with dots", root: "/proj", filePath: "/proj/..a.php", wantRel: "..a.php", wantOk: true},
		{name: "filesystem root as project root", root: "/", filePath: "/p/a.php", wantRel: filepath.Join("p", "a.php"), wantOk: true},
		{name: "root itself", root: "/proj", filePath: "/proj", wantOk: false},
		{name: "root itself with trailing separator", root: "/proj", filePath: "/proj" + sep, wantOk: false},
		{name: "sibling with common prefix", root: "/proj", filePath: "/project2/x.php", wantOk: false},
		{name: "parent directory", root: "/proj/sub", filePath: "/proj/a.php", wantOk: false},
		{name: "unrelated directory", root: "/proj", filePath: "/tmp/Foo.php", wantOk: false},
		{name: "dot-dot escaping root", root: "/proj", filePath: "/proj/src/../../etc/a.php", wantOk: false},
		{name: "dot-dot escaping to a common-prefix sibling", root: "/proj", filePath: "/proj/../proj2/a.php", wantOk: false},
		{name: "relative file path", root: "/proj", filePath: "a.php", wantOk: false},
		{name: "relative file path with dot-dot", root: "/proj", filePath: "../proj/a.php", wantOk: false},
		{name: "relative root", root: "proj", filePath: "proj/a.php", wantOk: false},
		{name: "empty root", root: "", filePath: "/proj/a.php", wantOk: false},
		{name: "empty file path", root: "/proj", filePath: "", wantOk: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel, ok := utils.RelativeToRoot(tt.root, tt.filePath)
			if ok != tt.wantOk || rel != tt.wantRel {
				t.Errorf("RelativeToRoot(%q, %q) = (%q, %v); want (%q, %v)", tt.root, tt.filePath, rel, ok, tt.wantRel, tt.wantOk)
			}
		})
	}
}

func TestRelativeToRoot_Symlinks(t *testing.T) {
	base := t.TempDir()
	project := filepath.Join(base, "project")
	if err := os.MkdirAll(filepath.Join(project, "src"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(project, "src", "A.php"), []byte("<?php"), 0o644); err != nil {
		t.Fatal(err)
	}
	outside := filepath.Join(base, "outside")
	if err := os.Mkdir(outside, 0o755); err != nil {
		t.Fatal(err)
	}
	// link -> project: the same project reached through a symlink.
	link := filepath.Join(base, "link")
	if err := os.Symlink(project, link); err != nil {
		t.Skipf("symlinks not supported: %v", err)
	}
	// project/ext -> outside: a link inside the project leading out of it.
	if err := os.Symlink(outside, filepath.Join(project, "ext")); err != nil {
		t.Fatal(err)
	}
	// elsewhere -> outside: a link outside the project to another directory.
	if err := os.Symlink(outside, filepath.Join(base, "elsewhere")); err != nil {
		t.Fatal(err)
	}

	srcA := filepath.Join("src", "A.php")
	tests := []struct {
		name     string
		root     string
		filePath string
		wantRel  string
		wantOk   bool
	}{
		{name: "file via symlink, root resolved", root: project, filePath: filepath.Join(link, "src", "A.php"), wantRel: srcA, wantOk: true},
		{name: "file resolved, root via symlink", root: link, filePath: filepath.Join(project, "src", "A.php"), wantRel: srcA, wantOk: true},
		{name: "missing file via symlink", root: project, filePath: filepath.Join(link, "src", "New", "B.php"), wantRel: filepath.Join("src", "New", "B.php"), wantOk: true},
		{name: "missing file, root via symlink", root: link, filePath: filepath.Join(project, "C.php"), wantRel: "C.php", wantOk: true},
		{name: "root via symlink, file via the same symlink", root: link, filePath: filepath.Join(link, "src", "A.php"), wantRel: srcA, wantOk: true},
		{name: "lexically inside through a link leading out", root: project, filePath: filepath.Join(project, "ext", "X.php"), wantRel: filepath.Join("ext", "X.php"), wantOk: true},
		{name: "outside file via another symlink", root: project, filePath: filepath.Join(base, "elsewhere", "X.php"), wantOk: false},
		{name: "symlinked root itself", root: project, filePath: link, wantOk: false},
		{name: "missing root", root: filepath.Join(base, "gone"), filePath: filepath.Join(project, "src", "A.php"), wantOk: false},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			rel, ok := utils.RelativeToRoot(tt.root, tt.filePath)
			if ok != tt.wantOk || rel != tt.wantRel {
				t.Errorf("RelativeToRoot(%q, %q) = (%q, %v); want (%q, %v)", tt.root, tt.filePath, rel, ok, tt.wantRel, tt.wantOk)
			}
		})
	}
}

func TestEnsureDiagnosticsArray(t *testing.T) {
	tests := []struct {
		name     string
		input    []protocol.Diagnostic
		expected []protocol.Diagnostic
	}{
		{
			name:     "nil input",
			input:    nil,
			expected: make([]protocol.Diagnostic, 0),
		},
		{
			name:     "empty slice",
			input:    []protocol.Diagnostic{},
			expected: []protocol.Diagnostic{},
		},
		{
			name: "non-empty slice",
			input: []protocol.Diagnostic{
				{
					Range: protocol.Range{
						Start: protocol.Position{Line: 0, Character: 0},
						End:   protocol.Position{Line: 0, Character: 10},
					},
					Message:  "Test diagnostic",
					Severity: protocol.DiagnosticSeverityError,
				},
			},
			expected: []protocol.Diagnostic{
				{
					Range: protocol.Range{
						Start: protocol.Position{Line: 0, Character: 0},
						End:   protocol.Position{Line: 0, Character: 10},
					},
					Message:  "Test diagnostic",
					Severity: protocol.DiagnosticSeverityError,
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.EnsureDiagnosticsArray(tt.input)

			if result == nil {
				t.Error("EnsureDiagnosticsArray should never return nil")
				return
			}

			if len(result) != len(tt.expected) {
				t.Errorf("Expected length %d, got %d", len(tt.expected), len(result))
				return
			}

			for i, expected := range tt.expected {
				if result[i].Message != expected.Message {
					t.Errorf("Diagnostic %d: expected message %s, got %s",
						i, expected.Message, result[i].Message)
				}
				if result[i].Severity != expected.Severity {
					t.Errorf("Diagnostic %d: expected severity %v, got %v", i, expected.Severity, result[i].Severity)
				}
			}
		})
	}
}

func TestSnakeCaseToHumanReadable(t *testing.T) {
	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "simple snake_case",
			input:    "php_cs_fixer",
			expected: "Php cs fixer",
		},
		{
			name:     "single word",
			input:    "phpstan",
			expected: "Phpstan",
		},
		{
			name:     "multiple underscores",
			input:    "very_long_snake_case_name",
			expected: "Very long snake case name",
		},
		{
			name:     "empty string",
			input:    "",
			expected: "",
		},
		{
			name:     "string without underscores",
			input:    "alreadynormal",
			expected: "Alreadynormal",
		},
		{
			name:     "leading underscore",
			input:    "_private_method",
			expected: "Private method",
		},
		{
			name:     "trailing underscore",
			input:    "method_name_",
			expected: "Method name",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.SnakeCaseToHumanReadable(tt.input)
			if result != tt.expected {
				t.Errorf("SnakeCaseToHumanReadable(%s) = %s; expected %s",
					tt.input, result, tt.expected)
			}
		})
	}
}

func TestUTF16Length(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  uint32
	}{
		{name: "empty", input: "", want: 0},
		{name: "ascii", input: "$a = 1;", want: 7},
		{name: "2-byte rune counts 1", input: "café", want: 4},
		{name: "3-byte rune counts 1", input: "日本", want: 2},
		{name: "4-byte rune is a surrogate pair", input: "a😀b", want: 4},
		{name: "cr counts 1", input: "a\r", want: 2},
		{name: "invalid byte counts as one replacement char", input: "a\xffb", want: 3},
		{name: "truncated multibyte sequence counts per byte", input: "a\xe6\x97", want: 3},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := utils.UTF16Length(tt.input); got != tt.want {
				t.Errorf("UTF16Length(%q) = %d; want %d", tt.input, got, tt.want)
			}
		})
	}
}

func TestCopyFile(t *testing.T) {
	tests := []struct {
		name    string
		setup   func(t *testing.T) (src, dst string)
		wantErr bool
		verify  func(t *testing.T, src, dst string)
	}{
		{
			name: "copy valid file",
			setup: func(t *testing.T) (src, dst string) {
				t.Helper()
				tmpDir := t.TempDir()

				// Create source file
				src = filepath.Join(tmpDir, "source.txt")
				content := "Hello, World!\nThis is a test file."
				if err := os.WriteFile(src, []byte(content), 0644); err != nil {
					t.Fatalf("Failed to create source file: %v", err)
				}

				// Destination path
				dst = filepath.Join(tmpDir, "destination.txt")
				return src, dst
			},
			wantErr: false,
			verify: func(t *testing.T, src, dst string) {
				t.Helper()
				// Verify destination file exists
				if _, err := os.Stat(dst); os.IsNotExist(err) {
					t.Error("Destination file was not created")
					return
				}

				// Verify content matches
				srcContent, err := os.ReadFile(src)
				if err != nil {
					t.Fatalf("Failed to read source: %v", err)
				}
				dstContent, err := os.ReadFile(dst)
				if err != nil {
					t.Fatalf("Failed to read destination: %v", err)
				}

				if string(srcContent) != string(dstContent) {
					t.Errorf("Content mismatch.\nSource: %s\nDestination: %s",
						string(srcContent), string(dstContent))
				}
			},
		},
		{
			name: "source file does not exist",
			setup: func(t *testing.T) (src, dst string) {
				t.Helper()
				tmpDir := t.TempDir()
				src = filepath.Join(tmpDir, "nonexistent.txt")
				dst = filepath.Join(tmpDir, "destination.txt")
				return src, dst
			},
			wantErr: true,
			verify:  nil,
		},
		{
			name: "destination directory does not exist",
			setup: func(t *testing.T) (src, dst string) {
				t.Helper()
				tmpDir := t.TempDir()

				// Create source file
				src = filepath.Join(tmpDir, "source.txt")
				if err := os.WriteFile(src, []byte("test"), 0644); err != nil {
					t.Fatalf("Failed to create source file: %v", err)
				}

				// Destination in non-existent directory
				dst = filepath.Join(tmpDir, "nonexistent", "destination.txt")
				return src, dst
			},
			wantErr: true,
			verify:  nil,
		},
		{
			name: "copy preserves content exactly",
			setup: func(t *testing.T) (src, dst string) {
				t.Helper()
				tmpDir := t.TempDir()

				// Create source with various content
				src = filepath.Join(tmpDir, "source.txt")
				content := "Line 1\nLine 2\n\nLine 4 with special chars: !@#$%^&*()\nUnicode: 你好世界 🎉"
				if err := os.WriteFile(src, []byte(content), 0644); err != nil {
					t.Fatalf("Failed to create source file: %v", err)
				}

				dst = filepath.Join(tmpDir, "destination.txt")
				return src, dst
			},
			wantErr: false,
			verify: func(t *testing.T, src, dst string) {
				t.Helper()
				srcContent, _ := os.ReadFile(src)
				dstContent, _ := os.ReadFile(dst)

				// Byte-by-byte comparison
				if len(srcContent) != len(dstContent) {
					t.Errorf("File sizes differ: src=%d, dst=%d", len(srcContent), len(dstContent))
				}

				for i := 0; i < len(srcContent) && i < len(dstContent); i++ {
					if srcContent[i] != dstContent[i] {
						t.Errorf("Byte mismatch at position %d: src=%d, dst=%d",
							i, srcContent[i], dstContent[i])
						break
					}
				}
			},
		},
		{
			name: "copy empty file",
			setup: func(t *testing.T) (src, dst string) {
				t.Helper()
				tmpDir := t.TempDir()

				src = filepath.Join(tmpDir, "empty.txt")
				if err := os.WriteFile(src, []byte(""), 0644); err != nil {
					t.Fatalf("Failed to create empty file: %v", err)
				}

				dst = filepath.Join(tmpDir, "empty-copy.txt")
				return src, dst
			},
			wantErr: false,
			verify: func(t *testing.T, src, dst string) {
				t.Helper()
				dstContent, err := os.ReadFile(dst)
				if err != nil {
					t.Fatalf("Failed to read destination: %v", err)
				}
				if len(dstContent) != 0 {
					t.Errorf("Expected empty file, got %d bytes", len(dstContent))
				}
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			src, dst := tt.setup(t)

			err := utils.CopyFile(src, dst)

			// Check error expectation
			if tt.wantErr && err == nil {
				t.Error("Expected error but got none")
				return
			}
			if !tt.wantErr && err != nil {
				t.Errorf("Unexpected error: %v", err)
				return
			}

			// Run verification if provided and no error expected
			if !tt.wantErr && tt.verify != nil {
				tt.verify(t, src, dst)
			}
		})
	}
}

func TestIsPathExcluded(t *testing.T) {
	tests := []struct {
		name         string
		relativePath string
		excludePaths []string
		expected     bool
	}{
		{
			name:         "no exclude paths configured",
			relativePath: "tests/Foo.php",
			excludePaths: nil,
			expected:     false,
		},
		{
			name:         "directory name matches top-level segment",
			relativePath: "tests/Foo.php",
			excludePaths: []string{"tests"},
			expected:     true,
		},
		{
			name:         "directory name matches nested segment",
			relativePath: "tests/Unit/Foo.php",
			excludePaths: []string{"tests"},
			expected:     true,
		},
		{
			name:         "file not under excluded directory",
			relativePath: "src/Foo.php",
			excludePaths: []string{"tests"},
			expected:     false,
		},
		{
			name:         "exact relative path match",
			relativePath: "config/services.php",
			excludePaths: []string{"config/services.php"},
			expected:     true,
		},
		{
			name:         "glob pattern match",
			relativePath: "src/Legacy/Foo.php",
			excludePaths: []string{"src/Legacy*"},
			expected:     true,
		},
		{
			name:         "leading/trailing slashes are trimmed from pattern",
			relativePath: "tests/Foo.php",
			excludePaths: []string{"/tests/"},
			expected:     true,
		},
		{
			name:         "multiple patterns, one matches",
			relativePath: "public/index.php",
			excludePaths: []string{"tests", "var", "public"},
			expected:     true,
		},
		{
			name:         "multiple patterns, none match",
			relativePath: "src/Foo.php",
			excludePaths: []string{"tests", "var", "public"},
			expected:     false,
		},
		{
			name:         "empty relative path",
			relativePath: "",
			excludePaths: []string{"tests"},
			expected:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := utils.IsPathExcluded(tt.relativePath, tt.excludePaths)
			if result != tt.expected {
				t.Errorf("IsPathExcluded(%q, %v) = %v; expected %v", tt.relativePath, tt.excludePaths, result, tt.expected)
			}
		})
	}
}

func TestShellQuote(t *testing.T) {
	tests := []struct {
		in   string
		want string
	}{
		{"src/Foo.php", "'src/Foo.php'"},
		{"src/My File.php", "'src/My File.php'"},
		{"a$(b).php", "'a$(b).php'"},
		{"it's.php", `'it'\''s.php'`},
		{"", "''"},
	}
	for _, tt := range tests {
		if got := utils.ShellQuote(tt.in); got != tt.want {
			t.Errorf("ShellQuote(%q) = %s, want %s", tt.in, got, tt.want)
		}
	}
}

func TestShellQuote_RoundTripsThroughShell(t *testing.T) {
	inputs := []string{"plain.php", "with space.php", "it's.php", "a$(echo x)`y`;z.php", `back\slash.php`}
	for _, in := range inputs {
		out, err := exec.Command("sh", "-c", "printf %s "+utils.ShellQuote(in)).Output()
		if err != nil {
			t.Fatalf("sh failed for %q: %v", in, err)
		}
		if string(out) != in {
			t.Errorf("shell saw %q, want %q", out, in)
		}
	}
}

func TestSummarizeOutput(t *testing.T) {
	if got := utils.SummarizeOutput(nil, nil); got != "(no output)" {
		t.Errorf("empty -> %q", got)
	}
	if got := utils.SummarizeOutput([]byte("  "), []byte("fallback\n  text ")); got != "fallback text" {
		t.Errorf("fallback -> %q", got)
	}
	if got := utils.SummarizeOutput([]byte("a\n\n b\tc"), []byte("x")); got != "a b c" {
		t.Errorf("collapse -> %q", got)
	}
	long := strings.Repeat("y", 400)
	if got := utils.SummarizeOutput([]byte(long), nil); len([]rune(got)) != 301 || !strings.HasSuffix(got, "…") {
		t.Errorf("truncate -> len %d", len([]rune(got)))
	}
}
