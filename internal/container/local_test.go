package container_test

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/container"
)

// writeScript writes an executable shell script and returns its path.
func writeScript(t *testing.T, path, body string) string {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("#!/bin/sh\n"+body+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	return path
}

func TestRunCommandLocally(t *testing.T) {
	dir := t.TempDir()
	writeScript(t, filepath.Join(dir, "vendor/bin/tool"), `echo "tool $1"`)

	tests := []struct {
		name       string
		command    string
		stdin      []string
		wantStdout string
		wantStderr string
		wantExit   int
	}{
		{name: "runs in dir", command: "pwd -P", wantStdout: realPath(t, dir)},
		{name: "path relative to dir", command: "'vendor/bin/tool' 'a b'", wantStdout: "tool a b"},
		{name: "absolute path", command: "'" + filepath.Join(dir, "vendor/bin/tool") + "' x", wantStdout: "tool x"},
		{name: "exit code and stderr", command: "echo out; echo err >&2; exit 8", wantStdout: "out", wantStderr: "err", wantExit: 8},
		{name: "stdin", command: "cat", stdin: []string{"<?php echo 'x';"}, wantStdout: "<?php echo 'x';"},
		// The server's own stdin is the LSP stream; a tool must never read it.
		{name: "no stdin", command: "cat; echo done", wantStdout: "done"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// With and without a deadline, i.e. with and without `timeout`.
			bounded, cancel := context.WithTimeout(t.Context(), 20*time.Second)
			defer cancel()
			for _, ctx := range []context.Context{t.Context(), bounded} {
				result := container.RunCommandLocally(ctx, dir, tt.command, tt.stdin...)
				if result.Err != nil {
					t.Fatalf("unexpected error: %v", result.Err)
				}
				if got := strings.TrimSpace(string(result.Stdout)); got != tt.wantStdout {
					t.Errorf("stdout = %q, want %q", got, tt.wantStdout)
				}
				if got := strings.TrimSpace(string(result.Stderr)); got != tt.wantStderr {
					t.Errorf("stderr = %q, want %q", got, tt.wantStderr)
				}
				if result.ExitCode != tt.wantExit {
					t.Errorf("exit code = %d, want %d", result.ExitCode, tt.wantExit)
				}
			}
		})
	}
}

func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// Killing only the shell would leave the tool and its workers running.
func TestRunCommandLocally_LeavesNoProcessesBehind(t *testing.T) {
	tests := []struct {
		name string
		ctx  func(parent context.Context) (context.Context, context.CancelFunc)
		// cancel ends the run early; otherwise its deadline does.
		cancel bool
	}{
		{name: "cancelled", ctx: context.WithCancel, cancel: true},
		{name: "cancelled under a deadline", ctx: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, 20*time.Second)
		}, cancel: true},
		{name: "timed out", ctx: func(parent context.Context) (context.Context, context.CancelFunc) {
			return context.WithTimeout(parent, 500*time.Millisecond)
		}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			// A tool with a worker of its own; both record their pid.
			writeScript(t, filepath.Join(dir, "tool"), "sleep 30 &\necho $! > worker.pid\necho $$ > tool.pid\nwait")

			ctx, cancel := tt.ctx(t.Context())
			defer cancel()
			done := make(chan *container.CommandResult, 1)
			go func() { done <- container.RunCommandLocally(ctx, dir, "./tool; true") }()

			pids := []int{waitForPid(t, filepath.Join(dir, "worker.pid")), waitForPid(t, filepath.Join(dir, "tool.pid"))}
			if tt.cancel {
				cancel()
			}

			select {
			case result := <-done:
				if result.Err == nil {
					t.Error("an interrupted run must return an error")
				}
			case <-time.After(10 * time.Second):
				t.Fatal("the run did not end")
			}
			for _, pid := range pids {
				waitUntilGone(t, pid)
			}
		})
	}
}

func waitForPid(t *testing.T, path string) int {
	t.Helper()
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(5 * time.Millisecond) {
		content, _ := os.ReadFile(path)
		if pid, err := strconv.Atoi(strings.TrimSpace(string(content))); err == nil && strings.HasSuffix(string(content), "\n") {
			return pid
		}
	}
	t.Fatalf("no pid in %s", path)
	return 0
}

// waitUntilGone fails unless pid has exited; a zombie nobody has reaped yet
// counts as exited.
func waitUntilGone(t *testing.T, pid int) {
	t.Helper()
	state := ""
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		out, err := exec.Command("ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		state = strings.TrimSpace(string(out))
		if err != nil || state == "" || strings.HasPrefix(state, "Z") {
			return
		}
	}
	t.Errorf("process %d is still running (state %s)", pid, state)
}

func TestValidateLocalBinary(t *testing.T) {
	dir := t.TempDir()
	absolute := writeScript(t, filepath.Join(dir, "vendor/bin/tool"), "true")
	if err := os.WriteFile(filepath.Join(dir, "not-executable"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	tests := []struct {
		name      string
		path      string
		wantError bool
	}{
		{name: "absolute", path: absolute},
		{name: "relative to the project root", path: "vendor/bin/tool"},
		{name: "missing", path: "vendor/bin/missing", wantError: true},
		{name: "not executable", path: "./not-executable", wantError: true},
		{name: "empty", path: "", wantError: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := container.ValidateLocalBinary(dir, tt.path)
			if (err != nil) != tt.wantError {
				t.Fatalf("error = %v, want error: %v", err, tt.wantError)
			}
			if err == nil {
				return
			}
			if !strings.Contains(err.Error(), strconv.Quote(tt.path)) {
				t.Errorf("error should name the path %q, got: %v", tt.path, err)
			}
			if strings.Contains(err.Error(), "container") {
				t.Errorf("error of a local binary must not mention a container, got: %v", err)
			}
		})
	}
}

// The docker command line for providers with a container.
func TestRunCommandInContainer_DockerCommand(t *testing.T) {
	bin := t.TempDir()
	writeScript(t, filepath.Join(bin, "docker"), `printf '[%s]' "$@"`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))

	tests := []struct {
		name  string
		stdin []string
		want  string
	}{
		{name: "without stdin", want: "[exec][php][sh][-c][php -l 'a.php']"},
		{name: "empty stdin", stdin: []string{""}, want: "[exec][php][sh][-c][php -l 'a.php']"},
		{name: "with stdin", stdin: []string{"x"}, want: "[exec][-i][php][sh][-c][php -l 'a.php']"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := container.RunCommandInContainer(t.Context(), "php", "php -l 'a.php'", tt.stdin...)
			if result.Err != nil {
				t.Fatal(result.Err)
			}
			if got := string(result.Stdout); got != tt.want {
				t.Errorf("docker args = %s, want %s", got, tt.want)
			}
		})
	}
}
