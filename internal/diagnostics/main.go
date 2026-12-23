package diagnostics

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/container"
	"github.com/cristianradulescu/php-diagls/internal/utils"
	"go.lsp.dev/protocol"
)

// File is a file to analyze or format, as resolved by the server against the
// project root (the directory the config was loaded from). Providers never
// work out the root themselves.
type File struct {
	// Path is the file's absolute path on the host.
	Path string
	// RelativePath is Path relative to the project root, which is the tools'
	// working directory, in the container or on the host. It is always inside
	// the root.
	RelativePath string
}

type DiagnosticsProvider interface {
	Id() string
	Name() string
	Analyze(ctx context.Context, file File) ([]protocol.Diagnostic, error)
}

// BatchAnalyzer is implemented by providers whose tool looks at other files too
// (types, signatures), so that a file's diagnostics can go stale without the
// file itself changing. The server uses it to re-check the open files after
// another file changed, with one tool run for all of them.
type BatchAnalyzer interface {
	DiagnosticsProvider
	// AnalyzesAcrossFiles reports whether the provider, as configured, runs
	// anything whose result depends on other files. If not, re-checking
	// unchanged files with it is pointless.
	AnalyzesAcrossFiles() bool
	// AnalyzeBatch analyzes files in one tool run and returns the diagnostics
	// of each, keyed by File.Path: the same ones Analyze would return for the
	// file on its own. Files the provider excludes are missing from the
	// result. Unlike Analyze it returns no partial results with an error.
	AnalyzeBatch(ctx context.Context, files []File) (map[string][]protocol.Diagnostic, error)
}

// includedFiles returns the files that excludePaths doesn't exclude.
func includedFiles(files []File, excludePaths []string) []File {
	var included []File
	for _, file := range files {
		if !utils.IsPathExcluded(file.RelativePath, excludePaths) {
			included = append(included, file)
		}
	}
	return included
}

// quotedRelativePaths returns the files' relative paths as shell arguments.
func quotedRelativePaths(files []File) string {
	quoted := make([]string, len(files))
	for i, file := range files {
		quoted[i] = utils.ShellQuote(file.RelativePath)
	}
	return strings.Join(quoted, " ")
}

// FormatTimeoutError is returned by Format when it was cut short by the
// timeout it set itself (format.timeoutSeconds). Its text is shown to the
// user, so it names the timeout; it still matches context.DeadlineExceeded.
type FormatTimeoutError struct {
	Timeout time.Duration
}

func (e FormatTimeoutError) Error() string {
	return fmt.Sprintf("timed out after %v (raise format.timeoutSeconds to allow longer)", e.Timeout)
}

func (e FormatTimeoutError) Unwrap() error { return context.DeadlineExceeded }

// defaultFormatTimeout bounds a Format run when format.timeoutSeconds is not
// set (or not positive) and the caller's context has no deadline.
const defaultFormatTimeout = 30 * time.Second

// withFormatTimeout bounds ctx by the configured format timeout unless the
// caller already set a deadline. It returns the timeout it applied (0 if
// none, as formatInterruptedError expects); cancel is always safe to defer.
func withFormatTimeout(ctx context.Context, cfg config.FormatConfig) (context.Context, context.CancelFunc, time.Duration) {
	if _, hasDeadline := ctx.Deadline(); hasDeadline {
		return ctx, func() {}, 0
	}
	timeout := defaultFormatTimeout
	if cfg.TimeoutSeconds > 0 {
		timeout = time.Duration(cfg.TimeoutSeconds) * time.Second
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	return ctx, cancel, timeout
}

// formatInterruptedError returns the error for a Format run whose context
// ended with ctxErr. timeout is the deadline Format added itself, or 0 when
// the caller's context already carried one.
func formatInterruptedError(ctxErr error, timeout time.Duration) error {
	if errors.Is(ctxErr, context.DeadlineExceeded) && timeout > 0 {
		return FormatTimeoutError{Timeout: timeout}
	}
	return fmt.Errorf("formatting cancelled: %w", ctxErr)
}

// toolExitError is the error for a tool that exited with an unexpected code.
// It carries a short excerpt of the tool's output (stderr preferred), since a
// bare exit code tells the user nothing about why it failed.
func toolExitError(tool string, exitCode int, stderr, stdout []byte) error {
	return fmt.Errorf("%s failed (exit %d): %s", tool, exitCode, utils.SummarizeOutput(stderr, stdout))
}

// runTool runs cmd where cfg says the provider's tool is installed: in its
// container, or on the host in the project root if it has none.
func runTool(ctx context.Context, cfg config.DiagnosticsProvider, cmd string, stdin ...string) *container.CommandResult {
	if cfg.IsLocal() {
		return container.RunCommandLocally(ctx, cfg.ProjectRoot, cmd, stdin...)
	}
	return container.RunCommandInContainer(ctx, cfg.Container, cmd, stdin...)
}

func NewDiagnosticsProvider(providerId string, providerConfig config.DiagnosticsProvider) (DiagnosticsProvider, error) {
	err := validateProviderConfig(providerConfig)
	if err != nil {
		return nil, fmt.Errorf("failed to initialize %s; error: %s", providerId, err)
	}

	switch providerId {
	case PhpCsFixerProviderId:
		return NewPhpCsFixer(providerConfig), nil
	case PhpStanProviderId:
		return NewPhpStan(providerConfig), nil
	case PhpLintProviderId:
		return NewPhpLint(providerConfig), nil
	case MagoProviderId:
		if err := validateMagoCommands(providerConfig.Commands); err != nil {
			return nil, fmt.Errorf("failed to initialize %s; error: %s", providerId, err)
		}
		return NewMago(providerConfig), nil
	default:
		return nil, fmt.Errorf("unknown diagnostics provider: %s", providerId)
	}
}

func validateProviderConfig(providerConfig config.DiagnosticsProvider) error {
	if providerConfig.IsLocal() {
		return container.ValidateLocalBinary(providerConfig.ProjectRoot, providerConfig.Path)
	}

	err := container.ValidateContainer(providerConfig.Container)
	if err != nil {
		return err
	}

	err = container.ValidateBinaryInContainer(providerConfig.Container, providerConfig.Path)
	if err != nil {
		return err
	}

	return nil
}
