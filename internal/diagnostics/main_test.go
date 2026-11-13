package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/config"
)

func TestFormatInterruptedError(t *testing.T) {
	tests := []struct {
		name        string
		ctxErr      error
		timeout     time.Duration
		wantText    string
		wantTimeout bool
		wantIs      error
	}{
		{
			name:        "own timeout names the timeout",
			ctxErr:      context.DeadlineExceeded,
			timeout:     30 * time.Second,
			wantText:    "timed out after 30s (raise format.timeoutSeconds to allow longer)",
			wantTimeout: true,
			wantIs:      context.DeadlineExceeded,
		},
		{
			name:        "wrapped deadline from the container layer",
			ctxErr:      fmt.Errorf("command cancelled: %w", context.DeadlineExceeded),
			timeout:     5 * time.Second,
			wantText:    "timed out after 5s (raise format.timeoutSeconds to allow longer)",
			wantTimeout: true,
			wantIs:      context.DeadlineExceeded,
		},
		{
			name:     "cancellation stays a cancellation",
			ctxErr:   context.Canceled,
			timeout:  30 * time.Second,
			wantText: "formatting cancelled: context canceled",
			wantIs:   context.Canceled,
		},
		{
			name:     "caller's own deadline has no timeout to name",
			ctxErr:   context.DeadlineExceeded,
			wantText: "formatting cancelled: context deadline exceeded",
			wantIs:   context.DeadlineExceeded,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := formatInterruptedError(tt.ctxErr, tt.timeout)
			if err.Error() != tt.wantText {
				t.Errorf("text = %q, want %q", err.Error(), tt.wantText)
			}
			if !errors.Is(err, tt.wantIs) {
				t.Errorf("errors.Is(%v, %v) = false", err, tt.wantIs)
			}
			var timeoutErr FormatTimeoutError
			if got := errors.As(err, &timeoutErr); got != tt.wantTimeout {
				t.Errorf("is FormatTimeoutError = %v, want %v", got, tt.wantTimeout)
			}
		})
	}
}

func TestWithFormatTimeout(t *testing.T) {
	const tolerance = 2 * time.Second

	tests := []struct {
		name           string
		cfg            config.FormatConfig
		callerDeadline time.Duration // 0: caller's context has no deadline
		wantTimeout    time.Duration
	}{
		{
			name:        "no deadline, unset timeout uses the default",
			wantTimeout: 30 * time.Second,
		},
		{
			name:        "no deadline, configured timeout",
			cfg:         config.FormatConfig{TimeoutSeconds: 5},
			wantTimeout: 5 * time.Second,
		},
		{
			name:        "no deadline, negative timeout uses the default",
			cfg:         config.FormatConfig{TimeoutSeconds: -1},
			wantTimeout: 30 * time.Second,
		},
		{
			name:           "caller deadline is kept",
			cfg:            config.FormatConfig{TimeoutSeconds: 5},
			callerDeadline: time.Hour,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parent := t.Context()
			if tt.callerDeadline > 0 {
				var parentCancel context.CancelFunc
				parent, parentCancel = context.WithTimeout(parent, tt.callerDeadline)
				defer parentCancel()
			}

			start := time.Now()
			ctx, cancel, timeout := withFormatTimeout(parent, tt.cfg)
			if timeout != tt.wantTimeout {
				t.Errorf("timeout = %v, want %v", timeout, tt.wantTimeout)
			}

			deadline, ok := ctx.Deadline()
			if !ok {
				t.Fatal("context has no deadline")
			}

			if tt.callerDeadline > 0 {
				if ctx != parent {
					t.Error("caller's context was replaced")
				}
				parentDeadline, _ := parent.Deadline()
				if !deadline.Equal(parentDeadline) {
					t.Errorf("deadline = %v, want caller's %v", deadline, parentDeadline)
				}
				cancel()
				if err := parent.Err(); err != nil {
					t.Errorf("cancel ended the caller's context: %v", err)
				}
				return
			}

			want := start.Add(tt.wantTimeout)
			if diff := deadline.Sub(want); diff < -tolerance || diff > tolerance {
				t.Errorf("deadline = %v, want about %v", deadline, want)
			}
			if err := ctx.Err(); err != nil {
				t.Fatalf("context ended early: %v", err)
			}
			cancel()
			if err := ctx.Err(); !errors.Is(err, context.Canceled) {
				t.Errorf("after cancel, ctx.Err() = %v, want context.Canceled", err)
			}
			if err := parent.Err(); err != nil {
				t.Errorf("cancel ended the caller's context: %v", err)
			}
		})
	}
}

func TestToolExitError(t *testing.T) {
	tests := []struct {
		name   string
		stderr string
		stdout string
		want   string
	}{
		{
			name:   "stderr is summarized",
			stderr: "  PHP Parse error:\n   syntax error, unexpected end of file  \n",
			stdout: "ignored",
			want:   "php-cs-fixer failed (exit 4): PHP Parse error: syntax error, unexpected end of file",
		},
		{
			name:   "stdout when stderr is empty",
			stdout: "Files that were not fixed due to errors reported during linting before fixing:\n1) php://stdin",
			want:   "php-cs-fixer failed (exit 4): Files that were not fixed due to errors reported during linting before fixing: 1) php://stdin",
		},
		{
			name: "no output at all",
			want: "php-cs-fixer failed (exit 4): (no output)",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := toolExitError("php-cs-fixer", 4, []byte(tt.stderr), []byte(tt.stdout)).Error()
			if got != tt.want {
				t.Errorf("got %q, want %q", got, tt.want)
			}
		})
	}
}
