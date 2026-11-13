package formatting

import (
	"context"

	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
)

// FormattingProvider defines the interface for document formatting providers
type FormattingProvider interface {
	// Id returns the unique identifier of the formatting provider
	Id() string

	// Name returns the human-readable name of the formatting provider
	Name() string

	// Format applies formatting to the given file content and returns the formatted content
	Format(ctx context.Context, file diagnostics.File, content string) (string, error)
}
