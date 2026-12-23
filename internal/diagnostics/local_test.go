package diagnostics

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/cristianradulescu/php-diagls/internal/config"
)

// localProject is a project whose vendor/bin holds a fake tool that prints
// output and exits with exitCode. The fake only works if it is started in the
// project root, and every docker call fails the test.
func localProject(t *testing.T, output string, exitCode string) (File, config.DiagnosticsProvider) {
	t.Helper()
	dir := t.TempDir()
	bin := t.TempDir()
	dockerCalls := filepath.Join(bin, "calls")
	for path, content := range map[string]string{
		filepath.Join(dir, "src/Foo.php"):     "<?php\n$a = 1;\n",
		filepath.Join(dir, "output"):          output,
		filepath.Join(dir, "vendor/bin/tool"): "#!/bin/sh\ntest -f src/Foo.php || exit 99\ncat output\nexit " + exitCode + "\n",
		filepath.Join(bin, "docker"):          "#!/bin/sh\necho \"$@\" >> '" + dockerCalls + "'\nexit 1\n",
	} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Cleanup(func() {
		if calls, err := os.ReadFile(dockerCalls); err == nil {
			t.Errorf("a local provider must not call docker, got: %s", calls)
		}
	})

	return File{Path: filepath.Join(dir, "src/Foo.php"), RelativePath: "src/Foo.php"},
		config.DiagnosticsProvider{Enabled: true, Path: "vendor/bin/tool", ProjectRoot: dir, Format: config.FormatConfig{Enabled: true}}
}

func TestLocalProviders_Analyze(t *testing.T) {
	tests := []struct {
		provider string
		commands []string
		output   string
		exitCode string
		want     string
	}{
		{
			provider: PhpLintProviderId,
			output:   "PHP Parse error:  syntax error, unexpected token \";\" in src/Foo.php on line 2\nErrors parsing src/Foo.php\n",
			exitCode: "255",
			want:     `syntax error, unexpected token ";"`,
		},
		{
			provider: PhpStanProviderId,
			output:   `{"totals":{"errors":0,"file_errors":1},"files":{"/any/root/src/Foo.php":{"errors":1,"messages":[{"message":"Bad type.","line":2,"ignorable":true}]}},"errors":[]}`,
			exitCode: "1",
			want:     "Bad type.",
		},
		{
			provider: PhpCsFixerProviderId,
			output:   `{"files":[{"name":"src/Foo.php","appliedFixers":["some_rule"],"diff":"--- a\n+++ b\n@@ -1,2 +1,2 @@\n <?php\n-$a = 1;\n+$a=1;\n"}]}`,
			exitCode: "8",
			// The fake prints the report for `describe` too and fails, so the
			// rule name is the message.
			want: "some_rule",
		},
		{
			provider: MagoProviderId,
			commands: []string{MagoCommandLint},
			output:   `{"issues":[{"level":"Error","code":"some-code","message":"Bad code.","annotations":[]}]}`,
			exitCode: "1",
			want:     "Bad code.",
		},
	}

	for _, tt := range tests {
		t.Run(tt.provider, func(t *testing.T) {
			file, cfg := localProject(t, tt.output, tt.exitCode)
			cfg.Commands = tt.commands
			provider, err := NewDiagnosticsProvider(tt.provider, cfg)
			if err != nil {
				t.Fatal(err)
			}
			got, err := provider.Analyze(t.Context(), file)
			if err != nil {
				t.Fatal(err)
			}
			if len(got) != 1 || !strings.Contains(got[0].Message, tt.want) {
				t.Errorf("diagnostics = %+v, want one containing %q", got, tt.want)
			}
		})
	}
}

func TestLocalProviders_Format(t *testing.T) {
	const content, want = "<?php\n$a = 1;\n", "<?php\n$a=1;\n"

	t.Run(PhpCsFixerProviderId, func(t *testing.T) {
		file, cfg := localProject(t, "--- a\n+++ b\n@@ -1,2 +1,2 @@\n <?php\n-$a = 1;\n+$a=1;\n", "8")
		got, err := NewPhpCsFixer(cfg).Format(t.Context(), file, content)
		if err != nil || got != want {
			t.Errorf("Format() = %q, %v; want %q", got, err, want)
		}
	})
	t.Run(MagoProviderId, func(t *testing.T) {
		file, cfg := localProject(t, want, "0")
		got, err := NewMago(cfg).Format(t.Context(), file, content)
		if err != nil || got != want {
			t.Errorf("Format() = %q, %v; want %q", got, err, want)
		}
	})
}

func TestNewDiagnosticsProvider_MissingLocalBinary(t *testing.T) {
	_, cfg := localProject(t, "", "0")
	cfg.Path = "vendor/bin/missing"

	_, err := NewDiagnosticsProvider(PhpStanProviderId, cfg)
	if err == nil {
		t.Fatal("expected an error")
	}
	for _, want := range []string{PhpStanProviderId, cfg.Path, cfg.ProjectRoot} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error should name %q, got: %v", want, err)
		}
	}
	if strings.Contains(err.Error(), "container") {
		t.Errorf("error must not mention a container, got: %v", err)
	}
}
