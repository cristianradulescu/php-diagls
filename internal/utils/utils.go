package utils

import (
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf16"

	"go.lsp.dev/protocol"
)

// hunkHeaderRegexp captures the original start line (group 1) and, when
// present, the original line count (group 2), then the same for the new side
// (groups 3 and 4). A count is optional per the unified diff format and
// defaults to 1 ("@@ -3 +3 @@", "@@ -1,3 +1 @@").
var hunkHeaderRegexp = regexp.MustCompile(`@@\s+-(\d+)(?:,(\d+))?\s+\+(\d+)(?:,(\d+))?\s+@@`)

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

// RelativeToRoot returns filePath relative to root, the project root the
// server loaded its config from (and the tools' working directory inside the
// container). ok is false when filePath is not strictly inside root: outside
// it (including a sibling such as /proj2 for root /proj), root itself, on
// another volume, or when either path is empty or not absolute.
//
// Paths are compared lexically first (after cleaning, so "src/../a.php"
// works and "src/../../x.php" does not escape). Only if that fails are
// symlinks resolved on both sides, so a file the editor reaches through a
// symlink to the project (or a root given through one) is still found. A
// file that doesn't exist (yet) is resolved through its nearest existing
// ancestor. A path that is lexically inside root is accepted as is, even if
// a symlink below root points elsewhere: that is the path the tools see.
func RelativeToRoot(root, filePath string) (rel string, ok bool) {
	if rel, ok := relativeInside(root, filePath); ok {
		return rel, true
	}
	if root == "" || filePath == "" || !filepath.IsAbs(root) || !filepath.IsAbs(filePath) {
		return "", false
	}

	resolvedRoot, err := filepath.EvalSymlinks(root)
	if err != nil {
		return "", false
	}
	resolvedFile, err := evalSymlinksAllowMissing(filePath)
	if err != nil {
		return "", false
	}
	return relativeInside(resolvedRoot, resolvedFile)
}

// relativeInside is the lexical part of RelativeToRoot.
func relativeInside(root, path string) (string, bool) {
	if root == "" || path == "" || !filepath.IsAbs(root) || !filepath.IsAbs(path) {
		return "", false
	}
	rel, err := filepath.Rel(filepath.Clean(root), filepath.Clean(path))
	if err != nil || rel == "." || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", false
	}
	return rel, true
}

// evalSymlinksAllowMissing is filepath.EvalSymlinks for a clean absolute
// path that may not exist: it resolves the nearest existing ancestor and
// appends the missing components unchanged.
func evalSymlinksAllowMissing(path string) (string, error) {
	path = filepath.Clean(path)
	var missing []string
	for {
		resolved, err := filepath.EvalSymlinks(path)
		if err == nil {
			for i := len(missing) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, missing[i])
			}
			return resolved, nil
		}
		parent := filepath.Dir(path)
		if !errors.Is(err, fs.ErrNotExist) || parent == path {
			return "", err
		}
		missing = append(missing, filepath.Base(path))
		path = parent
	}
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

// UTF16Length returns the length of s in UTF-16 code units, which is what LSP
// positions count by default. Runes outside the Basic Multilingual Plane count
// as 2 (a surrogate pair). Each byte of invalid UTF-8 is decoded as U+FFFD and
// counts as 1, so the function is defined for any input.
func UTF16Length(s string) uint32 {
	return uint32(len(utf16.Encode([]rune(s))))
}

// CopyFile copies a file from src to dst
func CopyFile(src, dst string) error {
	data, err := os.ReadFile(src)
	if err != nil {
		return err
	}
	return os.WriteFile(dst, data, 0644)
}

// HunkStartOffset parses a unified diff hunk header ("@@ -l,s +l,s @@") and
// returns how many lines of the original precede the hunk, which is also the
// 0-based index of the first original line it covers. Normally that is l-1,
// but when the original count s is 0 (a pure insertion) l names the line
// AFTER which the new lines go, so l lines precede the hunk. ok is false when
// the header can't be parsed.
func HunkStartOffset(header string) (offset int, ok bool) {
	matches := hunkHeaderRegexp.FindStringSubmatch(header)
	if matches == nil {
		return 0, false
	}

	start, err := strconv.Atoi(matches[1])
	if err != nil {
		return 0, false
	}
	if count, err := strconv.Atoi(matches[2]); err == nil && count == 0 {
		return start, true
	}
	if start == 0 {
		// Only valid with a zero count; don't let it go negative regardless.
		return 0, true
	}
	return start - 1, true
}

// ErrNoHunks is returned by ApplyUnifiedDiff when the diff is not blank but
// contains no hunk, so there is nothing that could be applied.
var ErrNoHunks = errors.New("diff contains no hunks")

// ApplyUnifiedDiff applies a single-file unified diff to originalContent and
// returns the modified content. The diff is verified against the original
// while it is applied: every context and removed line must equal the original
// line it describes, hunks must lie within the original, in order and without
// overlapping, and each hunk body must match its header's line counts. Any
// violation returns an error (and originalContent), never a partially or
// wrongly applied result. A blank diff means "no changes".
//
// Text outside hunks (e.g. a tool's report decoration around the diff) is
// ignored, except that a line there which looks like diff content ('+', '-'
// or '\' prefix, other than "---"/"+++" file headers before the first hunk)
// is an error: it means the hunk counts and the body disagree.
func ApplyUnifiedDiff(originalContent, diff string) (string, error) {
	if strings.TrimSpace(diff) == "" {
		return originalContent, nil
	}

	// orig holds the original's lines without their terminators; the final
	// newline (if any) is tracked separately in origEOL.
	orig := strings.Split(originalContent, "\n")
	origEOL := strings.HasSuffix(originalContent, "\n")
	if origEOL || originalContent == "" {
		orig = orig[:len(orig)-1]
	}

	diffLines := strings.Split(diff, "\n")
	fail := func(diffLine int, format string, args ...any) (string, error) {
		return originalContent, fmt.Errorf("diff line %d: %s", diffLine+1, fmt.Sprintf(format, args...))
	}

	out := make([]string, 0, len(orig))
	pos := 0 // index of the next original line not yet copied or consumed
	seenHunk := false

	// "\ No newline at end of file" refers to the diff line right before it:
	// after a '-' line the original lacks a final newline, after a '+' line
	// the new content does, and after a context line both do.
	originalLacksEOL, newLacksEOL := false, false
	newEndsAt := -1 // len(out) when the new side's marker was seen

	i := 0
	for i < len(diffLines) {
		line := diffLines[i]

		if !strings.HasPrefix(line, "@@") {
			switch {
			case !seenHunk && (strings.HasPrefix(line, "---") || strings.HasPrefix(line, "+++")):
				// File header. Only before the first hunk: inside a hunk
				// "+++$i;" / "---$i;" are content, and php-cs-fixer emits a
				// single-file diff, so a later one can't be a header.
			case strings.HasPrefix(line, "+"), strings.HasPrefix(line, "-"), strings.HasPrefix(line, `\`):
				if seenHunk {
					return fail(i, "diff content %q after a hunk ended (hunk header counts don't match its body?)", line)
				}
				return fail(i, "diff content %q before the first hunk", line)
			default:
				// Not diff content: blank lines, report text, decoration.
			}
			i++
			continue
		}

		h, ok := parseHunkHeader(line)
		if !ok {
			return fail(i, "malformed hunk header %q", line)
		}
		if h.oldStart == 0 && h.oldCount > 0 {
			return fail(i, "invalid hunk header %q: start line 0 with non-zero count", line)
		}
		start := h.oldOffset()
		if start < pos {
			return fail(i, "hunk %q starts before the end of the previous hunk (original line %d)", line, pos)
		}
		if start > len(orig) || h.oldCount > len(orig)-start { // no start+count: it could overflow
			return fail(i, "hunk %q runs past the end of the original (%d lines)", line, len(orig))
		}
		out = append(out, orig[pos:start]...)
		pos = start
		seenHunk = true
		i++

		remOld, remNew := h.oldCount, h.newCount
		var prev byte // kind of the previous hunk line, 0 if none
		for {
			if i >= len(diffLines) {
				if remOld > 0 || remNew > 0 {
					return fail(i-1, "diff ends inside a hunk (%d original and %d new lines missing)", remOld, remNew)
				}
				break
			}
			line := diffLines[i]

			// An empty line is an empty context line: some producers drop
			// the single space prefix of blank context lines.
			kind, text := byte(' '), ""
			if line != "" {
				kind, text = line[0], line[1:]
			}

			if kind == '\\' {
				// Belongs to the previous line, even after the counts are used up.
				switch prev {
				case '-', ' ':
					if pos != len(orig) || origEOL {
						return fail(i, "%q follows original line %d, but that line is not the original's last line without a newline", line, pos)
					}
					originalLacksEOL = true
					if prev == ' ' {
						newLacksEOL, newEndsAt = true, len(out)
					}
				case '+':
					newLacksEOL, newEndsAt = true, len(out)
				default:
					return fail(i, "%q does not follow a hunk line", line)
				}
				prev = 0
				i++
				continue
			}

			if remOld == 0 && remNew == 0 {
				break
			}

			switch kind {
			case ' ':
				if remOld == 0 || remNew == 0 {
					return fail(i, "context line exceeds hunk header counts")
				}
				if orig[pos] != text {
					return fail(i, "context line %q does not match original line %d %q", text, pos+1, orig[pos])
				}
				out = append(out, text)
				pos++
				remOld--
				remNew--
			case '-':
				if remOld == 0 {
					return fail(i, "removed line exceeds hunk header counts")
				}
				if orig[pos] != text {
					return fail(i, "removed line %q does not match original line %d %q", text, pos+1, orig[pos])
				}
				pos++
				remOld--
			case '+':
				if remNew == 0 {
					return fail(i, "added line exceeds hunk header counts")
				}
				out = append(out, text)
				remNew--
			default:
				return fail(i, "unexpected line %q inside a hunk (%d original and %d new lines still expected)", line, remOld, remNew)
			}
			prev = kind
			i++
		}
	}

	if !seenHunk {
		return originalContent, ErrNoHunks
	}

	out = append(out, orig[pos:]...)
	if newLacksEOL && newEndsAt != len(out) {
		return originalContent, errors.New("diff marks a line as lacking a final newline, but it is not the last line of the result")
	}
	if len(out) == 0 {
		return "", nil
	}

	// Without a marker the original's ending is kept as is (an empty
	// original has none, so the new last line gets the conventional one).
	newEOL := origEOL || originalContent == ""
	if originalLacksEOL {
		newEOL = true
	}
	if newLacksEOL {
		newEOL = false
	}

	modified := strings.Join(out, "\n")
	if newEOL {
		modified += "\n"
	}
	return modified, nil
}

// hunkHeader holds the parsed numbers of a "@@ -l,s +l,s @@" line; omitted
// counts default to 1.
type hunkHeader struct {
	oldStart, oldCount, newStart, newCount int
}

// parseHunkHeader parses a hunk header that starts at the beginning of line.
func parseHunkHeader(line string) (hunkHeader, bool) {
	loc := hunkHeaderRegexp.FindStringSubmatchIndex(line)
	if loc == nil || loc[0] != 0 {
		return hunkHeader{}, false
	}
	group := func(n int) (int, bool) {
		if loc[2*n] < 0 {
			return 1, true
		}
		v, err := strconv.Atoi(line[loc[2*n]:loc[2*n+1]])
		return v, err == nil
	}
	var h hunkHeader
	var ok1, ok2, ok3, ok4 bool
	h.oldStart, ok1 = group(1)
	h.oldCount, ok2 = group(2)
	h.newStart, ok3 = group(3)
	h.newCount, ok4 = group(4)
	return h, ok1 && ok2 && ok3 && ok4
}

// oldOffset is the number of original lines preceding the hunk (see
// HunkStartOffset).
func (h hunkHeader) oldOffset() int {
	if h.oldCount == 0 {
		return h.oldStart
	}
	if h.oldStart == 0 {
		return 0
	}
	return h.oldStart - 1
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
