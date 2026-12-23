package diagnostics

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/config"
)

func TestPhpStan_batchDiagnosticsFromReport(t *testing.T) {
	const message = `{"messages":[{"message":"%","line":3}]}`
	entry := func(key, text string) string {
		k, _ := json.Marshal(key)
		return string(k) + ":" + strings.Replace(message, "%", text, 1)
	}

	for _, tt := range []struct {
		name string
		// files maps the relative paths of the batch to their contents.
		files  map[string]string
		report []string
		want   map[string]string
	}{
		{
			name:   "each file gets its own errors",
			files:  map[string]string{"src/A.php": "", "src/B.php": "", "src/C.php": ""},
			report: []string{entry("/app/src/A.php", "a"), entry("/app/src/B.php", "b")},
			want:   map[string]string{"src/A.php": "a", "src/B.php": "b", "src/C.php": ""},
		},
		{
			name:   "clean file with the same name as one with errors",
			files:  map[string]string{"src/Entity/Post.php": "", "src/Dto/Post.php": ""},
			report: []string{entry("/app/src/Dto/Post.php", "dto")},
			want:   map[string]string{"src/Entity/Post.php": "", "src/Dto/Post.php": "dto"},
		},
		{
			name:   "path that is a suffix of another",
			files:  map[string]string{"index.php": "", "public/index.php": ""},
			report: []string{entry("/app/public/index.php", "public"), entry("/app/index.php", "root")},
			want:   map[string]string{"index.php": "root", "public/index.php": "public"},
		},
		{
			name:   "unmapped path falls back to the only file with its name",
			files:  map[string]string{"src/A.php": "", "src/B.php": ""},
			report: []string{entry("/mnt/other/A.php", "a")},
			want:   map[string]string{"src/A.php": "a", "src/B.php": ""},
		},
		{
			name: "trait errors only when the using class is in the trait's file",
			files: map[string]string{
				"src/T.php":    "<?php trait T {}",
				"src/User.php": "<?php class User { use T; }",
				"src/Both.php": "<?php trait Both {}\nfinal class BothUser { use Both; }",
			},
			report: []string{
				entry(`/app/src/T.php (in context of class App\User)`, "t"),
				entry(`/app/src/Both.php (in context of class App\BothUser)`, "both"),
			},
			want: map[string]string{"src/T.php": "", "src/User.php": "", "src/Both.php": `both (in context of class App\BothUser)`},
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			root := t.TempDir()
			var files []File
			for rel, content := range tt.files {
				path := filepath.Join(root, rel)
				if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
					t.Fatal(err)
				}
				files = append(files, File{Path: path, RelativePath: rel})
			}
			var report PhpstanOutputResult
			if err := json.Unmarshal([]byte(`{"files":{`+strings.Join(tt.report, ",")+`}}`), &report); err != nil {
				t.Fatal(err)
			}

			got, err := NewPhpStan(config.DiagnosticsProvider{}).batchDiagnosticsFromReport(report, files)
			if err != nil {
				t.Fatal(err)
			}

			for rel, want := range tt.want {
				diags, analyzed := got[filepath.Join(root, rel)]
				if !analyzed {
					t.Errorf("%s is missing from the result", rel)
				}
				var messages []string
				for _, d := range diags {
					messages = append(messages, d.Message)
				}
				if joined := strings.Join(messages, "; "); joined != want {
					t.Errorf("%s: got %q, want %q", rel, joined, want)
				}
			}
		})
	}
}

func TestPhpStan_batchDiagnosticsFromReport_TopLevelErrors(t *testing.T) {
	got, err := NewPhpStan(config.DiagnosticsProvider{}).batchDiagnosticsFromReport(
		PhpstanOutputResult{Errors: []string{"bad config"}}, []File{{Path: "/p/a.php", RelativePath: "a.php"}})
	if err == nil || !strings.Contains(err.Error(), "bad config") || got != nil {
		t.Errorf("expected only an error, got %v, %v", got, err)
	}
}

func TestBatchAnalyzers(t *testing.T) {
	cfg := config.DiagnosticsProvider{Container: "nonexistent-container", Path: "/usr/bin/tool", ExcludePaths: []string{"tests"}}
	lintOnly := cfg
	lintOnly.Commands = []string{MagoCommandLint}
	analyzeOnly := cfg
	analyzeOnly.Commands = []string{MagoCommandAnalyze}

	for _, tt := range []struct {
		name        string
		provider    BatchAnalyzer
		acrossFiles bool
	}{
		{"phpstan", NewPhpStan(cfg), true},
		{"mago by default", NewMago(cfg), true},
		{"mago analyze", NewMago(analyzeOnly), true},
		{"mago lint", NewMago(lintOnly), false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.provider.AnalyzesAcrossFiles(); got != tt.acrossFiles {
				t.Errorf("AnalyzesAcrossFiles() = %v, want %v", got, tt.acrossFiles)
			}

			// Nothing left after the excludes: no tool run, so no error.
			got, err := tt.provider.AnalyzeBatch(t.Context(), []File{{Path: "/p/tests/a.php", RelativePath: "tests/a.php"}})
			if len(got) != 0 || err != nil {
				t.Errorf("excluded files: got %v, %v", got, err)
			}

			got, err = tt.provider.AnalyzeBatch(t.Context(), []File{{Path: "/p/a.php", RelativePath: "a.php"}, {Path: "/p/b.php", RelativePath: "b.php"}})
			if got != nil || err == nil {
				t.Errorf("failing tool: expected only an error, got %v, %v", got, err)
			}
		})
	}
}
