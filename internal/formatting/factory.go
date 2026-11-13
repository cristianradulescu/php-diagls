package formatting

import (
	"fmt"
	"log"
	"sort"

	"github.com/cristianradulescu/php-diagls/internal/config"
	"github.com/cristianradulescu/php-diagls/internal/diagnostics"
	"github.com/cristianradulescu/php-diagls/internal/logging"
)

// The providers NewFormattingProvider can build must implement FormattingProvider.
var (
	_ FormattingProvider = (*diagnostics.PhpCsFixer)(nil)
	_ FormattingProvider = (*diagnostics.Mago)(nil)
)

// preferenceOrder lists the providers that can format, most preferred first.
// The server formats with a single provider: when several have formatting
// enabled, the first of them in this order is used and the others are
// ignored. php-cs-fixer comes first because it was the original formatter,
// so configs that already format with it keep doing so when mago is added.
var preferenceOrder = []string{
	diagnostics.PhpCsFixerProviderId,
	diagnostics.MagoProviderId,
}

// NewFormattingProvider creates a formatting provider from a diagnostics provider
// if formatting is enabled for that provider
func NewFormattingProvider(providerId string, providerConfig config.DiagnosticsProvider) (FormattingProvider, error) {
	// Only create formatting provider if formatting is enabled
	if !providerConfig.Format.Enabled {
		return nil, fmt.Errorf("formatting is not enabled for provider %s", providerId)
	}

	switch providerId {
	case diagnostics.PhpCsFixerProviderId:
		return diagnostics.NewPhpCsFixer(providerConfig), nil
	case diagnostics.MagoProviderId:
		return diagnostics.NewMago(providerConfig), nil
	default:
		return nil, fmt.Errorf("formatting not supported for provider: %s", providerId)
	}
}

// LoadFormattingProviders creates a formatting provider for every enabled
// diagnostics provider with formatting enabled. The result is never nil and
// is ordered by preferenceOrder (ids not in it come last, alphabetically), so
// its first element is the provider to format with regardless of map order.
func LoadFormattingProviders(diagnosticsProviders map[string]config.DiagnosticsProvider) []FormattingProvider {
	ids := make([]string, 0, len(diagnosticsProviders))
	for id, providerConfig := range diagnosticsProviders {
		if providerConfig.Enabled && providerConfig.Format.Enabled {
			ids = append(ids, id)
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		ri, rj := preferenceRank(ids[i]), preferenceRank(ids[j])
		if ri != rj {
			return ri < rj
		}
		return ids[i] < ids[j]
	})

	providers := []FormattingProvider{}
	for _, id := range ids {
		provider, err := NewFormattingProvider(id, diagnosticsProviders[id])
		if err != nil {
			log.Printf("%s%s Skipping formatting provider: %v", logging.LogTagLSP, logging.LogTagServer, err)
			continue
		}
		providers = append(providers, provider)
	}

	return providers
}

// preferenceRank is id's position in preferenceOrder, or len(preferenceOrder)
// for ids not listed there.
func preferenceRank(id string) int {
	for i, preferred := range preferenceOrder {
		if id == preferred {
			return i
		}
	}
	return len(preferenceOrder)
}
