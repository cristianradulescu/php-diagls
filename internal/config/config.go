package config

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

const (
	Name           string = "php-diagls"
	Version        string = "0.3.0"
	ConfigFileName string = ".php-diagls.json"

	ConfigItemDiagnosticsProviders string = "diagnosticsProviders"
)

type Config struct {
	RawData              json.RawMessage
	DiagnosticsProviders map[string]DiagnosticsProvider
	// ProjectRoot is the absolute, cleaned directory the config was loaded
	// from. It is the only project root: tools run with it as their working
	// directory (in the container or on the host) and get file paths relative
	// to it, and files outside it are neither analyzed nor formatted.
	ProjectRoot string
	initialized bool
}

type FormatConfig struct {
	Enabled        bool `json:"enabled"`
	TimeoutSeconds int  `json:"timeoutSeconds,omitempty"`
}

type DiagnosticsProvider struct {
	Enabled bool `json:"enabled"`
	// Container is the Docker container the tool runs in. Without one the
	// provider is local: the tool runs on the host (see IsLocal).
	Container    string       `json:"container,omitempty"`
	Path         string       `json:"path"`
	ConfigFile   string       `json:"configFile"`
	Format       FormatConfig `json:"format"`
	ExcludePaths []string     `json:"excludePaths,omitempty"`
	// Commands lists the subcommands a multi-command tool runs for
	// diagnostics (currently only mago: "lint", "analyze").
	Commands []string `json:"commands,omitempty"`
	// ProjectRoot is Config.ProjectRoot, copied here by LoadConfig because
	// local tools have to be started in it.
	ProjectRoot string `json:"-"`
}

// IsLocal reports whether the provider's tool runs on the host rather than in
// a container.
func (provider DiagnosticsProvider) IsLocal() bool {
	return provider.Container == ""
}

func (config *Config) IsInitialized() bool {
	return config.initialized
}

// LoadConfig loads ConfigFileName from projectRoot. When the file does not
// exist the error matches fs.ErrNotExist (errors.Is); any other error means
// the file exists but can't be read or is invalid, and names the file.
func (config *Config) LoadConfig(projectRoot string) (*Config, error) {
	projectRoot, err := filepath.Abs(projectRoot)
	if err != nil {
		return config, fmt.Errorf("failed to resolve project root: %w", err)
	}

	configPath := filepath.Join(projectRoot, ConfigFileName)

	// A missing file is reported by wrapping the read error, so callers can
	// tell it apart from a broken one with errors.Is(err, fs.ErrNotExist).
	// Every other error means the file is there but unusable.
	rawData, err := os.ReadFile(configPath)
	if errors.Is(err, fs.ErrNotExist) {
		return config, fmt.Errorf("config file not found: %w", err)
	}
	if err != nil {
		return config, fmt.Errorf("failed to read config file: %w", err)
	}

	rawMap := make(map[string]json.RawMessage)
	if err := json.Unmarshal(rawData, &rawMap); err != nil {
		return config, fmt.Errorf("failed to parse config file %s: %w", configPath, err)
	}

	diagnosticsProvidersData := make(map[string]DiagnosticsProvider)
	if rawProviders, exists := rawMap[ConfigItemDiagnosticsProviders]; exists {
		if err := json.Unmarshal(rawProviders, &diagnosticsProvidersData); err != nil {
			return config, fmt.Errorf("failed to parse diagnostics providers in %s: %w", configPath, err)
		}
	} else {
		return config, fmt.Errorf("no diagnostics providers configured in %s (missing key %s)", configPath, ConfigItemDiagnosticsProviders)
	}

	for id, provider := range diagnosticsProvidersData {
		provider.ProjectRoot = projectRoot
		// The shell looks a name without a slash up in PATH, but a local path
		// is always relative to the project root.
		if provider.IsLocal() && provider.Path != "" && !strings.Contains(provider.Path, "/") {
			provider.Path = "./" + provider.Path
		}
		diagnosticsProvidersData[id] = provider
	}

	config.RawData = rawData
	config.DiagnosticsProviders = diagnosticsProvidersData
	config.ProjectRoot = projectRoot
	config.initialized = true

	return config, nil
}
