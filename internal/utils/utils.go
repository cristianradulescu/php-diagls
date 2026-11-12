package utils

import (
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"unicode"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"go.lsp.dev/protocol"
)

var hunkHeaderRegexp = regexp.MustCompile(`@@\s+-(\d+),(\d+)?\s+\+(\d+),(\d+)?\s+@@`)

// projectRootCache memoizes FindProjectRoot by the file's starting directory.
// The project root can't change during a session (config is loaded once at
// initialize), so repeated analyses of the same file/directory don't need to
// re-walk the filesystem with os.Stat every time.
var projectRootCache sync.Map // map[string]string: starting dir -> resolved root

// URIToPath converts a document URI to a local filesystem path, decoding
// percent-escapes (e.g. "%20" -> " "). Unlike protocol.DocumentURI.Filename it
// never panics: anything that isn't a parseable file:// URI is returned with
// the scheme prefix stripped, so callers always get a usable string.
func URIToPath(uri protocol.DocumentURI) string {
	raw := string(uri)
	if !strings.HasPrefix(raw, "file://") {
		return raw
	}

	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme != "file" {
		return strings.TrimPrefix(raw, "file://")
	}

	// A "file://./x" style URI parses as host "." and path "/x"; keep the
	// host so the relative form survives.
	return parsed.Host + parsed.Path
}

// Find the project root directory by looking for the config file
func FindProjectRoot(filePath string) string {
	startDir := filepath.Dir(filePath)
	if cached, ok := projectRootCache.Load(startDir); ok {
		return cached.(string)
	}

	root := findProjectRoot(startDir)
	projectRootCache.Store(startDir, root)
	return root
}

func findProjectRoot(startDir string) string {
	dir := startDir

	for {
		configPath := filepath.Join(dir, config.ConfigFileName)
		if _, err := os.Stat(configPath); err == nil {
			return dir
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			// Reached filesystem root
			break
		}
		dir = parent
	}

	// If no config found, use the starting directory
	return startDir
}

// IsPathExcluded reports whether relativePath (a project-root-relative path,
// using '/' separators) matches any of the given exclude patterns.
//
// A pattern matches if:
//   - it equals a path segment/directory that the file lives under
//     (e.g. pattern "tests" excludes "tests/Foo.php" and "tests/Sub/Bar.php"),
//   - it equals the relative path itself, or
//   - it is a glob pattern (per filepath.Match) that matches the relative
//     path or any of its parent directories.
func IsPathExcluded(relativePath string, excludePaths []string) bool {
	if relativePath == "" || len(excludePaths) == 0 {
		return false
	}

	normalizedPath := filepath.ToSlash(relativePath)
	segments := strings.Split(normalizedPath, "/")

	for _, rawPattern := range excludePaths {
		pattern := strings.Trim(filepath.ToSlash(rawPattern), "/")
		if pattern == "" {
			continue
		}

		if pattern == normalizedPath {
			return true
		}

		// Directory-style match: pattern matches any path segment
		// (e.g. "tests" excludes everything under a "tests" directory).
		for _, segment := range segments[:len(segments)-1] {
			if segment == pattern {
				return true
			}
		}

		// Glob match against the full path and each parent directory prefix.
		if matched, err := filepath.Match(pattern, normalizedPath); err == nil && matched {
			return true
		}
		for i := 1; i < len(segments); i++ {
			prefix := strings.Join(segments[:i], "/")
			if matched, err := filepath.Match(pattern, prefix); err == nil && matched {
				return true
			}
		}
	}

	return false
}

func EnsureDiagnosticsArray(diagnostics []protocol.Diagnostic) []protocol.Diagnostic {
	if diagnostics == nil {
		return make([]protocol.Diagnostic, 0)
	}
	return diagnostics
}

func SnakeCaseToHumanReadable(stringToConvert string) string {
	stringToConvert = strings.Trim(stringToConvert, "_")
	if stringToConvert == "" {
		return ""
	}

	parts := strings.Split(stringToConvert, "_")
	runes := []rune(parts[0])
	runes[0] = unicode.ToUpper(runes[0])
	parts[0] = string(runes)

	return strings.Join(parts, " ")

}

// CopyFile copies a file from src to dst
func CopyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

// ApplyUnifiedDiff applies a unified diff to the original content to produce the modified content
func ApplyUnifiedDiff(originalContent, diff string) (string, error) {
	lines := strings.Split(originalContent, "\n")
	diffLines := strings.Split(diff, "\n")

	result := make([]string, 0, len(lines))
	originalLineNum := 0

	// "\ No newline at end of file" refers to the diff line right before it:
	// after a '-' line the original lacks a final newline, after a '+' line
	// the new content does, and after a context line both do.
	var prevKind byte
	originalLacksEOL, newLacksEOL := false, false

	i := 0
	for i < len(diffLines) {
		line := diffLines[i]

		// Skip diff header lines
		if strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++") {
			i++
			continue
		}

		// Handle hunk header
		if strings.HasPrefix(line, "@@") {
			matches := hunkHeaderRegexp.FindStringSubmatch(line)
			if len(matches) >= 2 {
				if startLine, err := strconv.Atoi(matches[1]); err == nil {
					// Copy lines before this hunk
					for originalLineNum < startLine-1 && originalLineNum < len(lines) {
						result = append(result, lines[originalLineNum])
						originalLineNum++
					}
				}
			}
			i++
			continue
		}

		// Handle diff content
		if len(line) == 0 {
			i++
			continue
		}

		switch line[0] {
		case ' ':
			// Context line - copy from original
			if originalLineNum < len(lines) {
				result = append(result, lines[originalLineNum])
				originalLineNum++
			}
		case '-':
			// Removed line - skip it in original
			if originalLineNum < len(lines) {
				originalLineNum++
			}
		case '+':
			// Added line - add to result
			result = append(result, line[1:])
		case '\\':
			// "\ No newline at end of file" marker for the preceding line
			switch prevKind {
			case '-':
				originalLacksEOL = true
			case '+':
				newLacksEOL = true
			case ' ':
				originalLacksEOL = true
				newLacksEOL = true
			}
		}
		prevKind = line[0]

		i++
	}

	// Copy any remaining lines from original
	for originalLineNum < len(lines) {
		result = append(result, lines[originalLineNum])
		originalLineNum++
	}

	modified := strings.Join(result, "\n")

	// A trailing newline in the original survives the steps above as a final
	// empty element of lines, so the result already carries the original's
	// ending. Only adjust it when a marker says the diff changes it; without
	// a marker the original's ending is kept as is.
	if newLacksEOL {
		modified = strings.TrimSuffix(modified, "\n")
	} else if originalLacksEOL && !strings.HasSuffix(modified, "\n") {
		modified += "\n"
	}

	return modified, nil
}

// ShellQuote returns s wrapped in single quotes so that a POSIX shell treats
// it as one literal word, regardless of spaces or metacharacters in it.
// Embedded single quotes are closed, escaped and reopened ('\”).
func ShellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

// SummarizeOutput returns a short, single-line excerpt of a tool's output for
// use in user-facing error messages: the first non-empty source is used,
// whitespace is collapsed, and long output is truncated.
func SummarizeOutput(primary, fallback []byte) string {
	out := strings.TrimSpace(string(primary))
	if out == "" {
		out = strings.TrimSpace(string(fallback))
	}
	if out == "" {
		return "(no output)"
	}
	out = strings.Join(strings.Fields(out), " ")
	const max = 300
	if len(out) > max {
		out = out[:max] + "…"
	}
	return out
}
