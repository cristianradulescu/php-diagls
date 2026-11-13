package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"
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
