package diagnostics

import (
	"context"
	"fmt"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/container"
	"go.lsp.dev/protocol"
)

// File is a file to analyze or format, as resolved by the server against the
// project root (the directory the config was loaded from). Providers never
// work out the root themselves.
type File struct {
	// Path is the file's absolute path on the host.
	Path string
	// RelativePath is Path relative to the project root, which is the tools'
	// working directory inside the container. It is always inside the root.
	RelativePath string
}

type DiagnosticsProvider interface {
	Id() string
	Name() string
	Analyze(ctx context.Context, file File) ([]protocol.Diagnostic, error)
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
