# PHP Diagnostics LSP Server

A Language Server Protocol (LSP) implementation for PHP that provides dynamic diagnostics using configurable external tools like PHP CS Fixer, running in Docker containers or directly on your machine.

## Features

- **Docker Integration**: Run PHP CS Fixer and other tools inside Docker containers
- **Local Tools**: Or run them directly on your machine, without Docker (see [Running Tools Locally](#running-tools-locally))
- **Diagnostics**: Code analysis and issue detection, run when a file is opened or saved, and again when a change in another file may affect it (see [When Diagnostics Run](#when-diagnostics-run))
- **Document Formatting**: Automatic code formatting using php-cs-fixer or Mago
- **Configurable**: Use `.php-diagls.json` configuration files for project-specific settings

## Installation

1. Clone this repository
2. Build the LSP server:
   ```bash
   make build
   ```

## Configuration

Create a `.php-diagls.json` file in your project root directory to configure the diagnostics tools:

```json
{
  "diagnosticsProviders": {
    "phpcsfixer": {
      "enabled": true,
      "container": "my-php-container",
      "path": "/usr/local/bin/php-cs-fixer",
      "configFile": ".php-cs-fixer.dist.php",
      "format": {
        "enabled": true
      },
      "excludePaths": ["tests", "var", "public"]
    },
    "phpstan": {
      "enabled": false,
      "container": "my-php-container",
      "path": "/usr/local/bin/phpstan",
      "configFile": "phpstan.neon"
    },
    "phplint": {
      "enabled": true,
      "container": "my-php-container",
      "path": "/usr/local/bin/php"
    },
    "mago": {
      "enabled": false,
      "container": "my-php-container",
      "path": "/usr/local/bin/mago",
      "configFile": "mago.toml",
      "commands": ["lint", "analyze"]
    }
  }
}
```

### Configuration Options

- **`enabled`**: Quick status toggle for the diagnostic provider
- **`container`**: Name of the Docker container where the diagnostic provider tool is installed. Leave it out to run the tool on your machine (see [Running Tools Locally](#running-tools-locally))
- **`path`**: Path to the diagnostic provider executable, in the container or on your machine: absolute, or relative to the project root (e.g. `vendor/bin/phpstan`)
- **`configFile`**: (Optional) Path to the diagnostic provider configuration file, relative to the project root
- **`commands`**: (Optional, `mago` only) Which Mago commands to run for diagnostics: `"lint"`, `"analyze"`, or both (the default)
- **`format.enabled`**: (Optional) Enable document formatting using this provider (`phpcsfixer` or `mago`)
- **`format.timeoutSeconds`**: (Optional) Nb of seconds to allow the formatting process to run 
- **`excludePaths`**: (Optional) List of paths, relative to the project root, to exclude from this provider's diagnostics and formatting. Each entry can be a directory name (e.g. `"tests"`, matched against any path segment), an exact relative path (e.g. `"config/services.php"`), or a glob pattern (e.g. `"src/Legacy/*"`)

> **Note:** Tools like php-cs-fixer only apply their own `Finder`-based `exclude()`/`in()` rules when run **without** an explicit file argument. Since php-diagls always invokes the tool against a specific file, those excludes are never consulted — use the `excludePaths` option above to replicate them (e.g. mirror your `.php-cs-fixer.dist.php` Finder excludes here).

> **Note:** The config is read once, from the root of the workspace your editor opens. That directory is the project root: tools run with it as their working directory (a container's own working directory must be set to it) and are given file paths relative to it. PHP files outside it (another checkout, a stub, a file reached via go-to-definition) are skipped silently, and a `.php-diagls.json` in a subdirectory has no effect.

> **Note:** Without a `.php-diagls.json` in the project root the server stays running but does nothing, silently, so you can start it for every PHP project (with `--allow-local`, only for projects you trust). If the file exists but can't be read or is invalid (e.g. broken JSON or no `diagnosticsProviders` key), the editor shows an error naming the file and the problem, and the server stays inactive; fix the file and restart the language server. Changes to the config always need a restart to take effect.

### Running Tools Locally

A provider without a `container` (left out or empty) runs its tool directly on your machine. This is decided per provider, so one config can use both:

```json
{
  "diagnosticsProviders": {
    "phplint": {
      "enabled": true,
      "path": "/usr/bin/php"
    },
    "phpstan": {
      "enabled": true,
      "path": "vendor/bin/phpstan",
      "configFile": "phpstan.neon"
    }
  }
}
```

It is off until you start the server with `--allow-local` (see [Neovim](#neovim)). Without the flag, these providers neither analyze nor format, and the server says so once at startup.

> **Warning:** `.php-diagls.json` is part of the project and decides which program is run. With `--allow-local`, opening a PHP file in a project you cloned can run that project's code on your machine with your permissions. Only use it if you trust the projects you open.

- `path` is absolute or relative to the project root. `PATH` is not searched, so use `/usr/bin/php` rather than `php`.
- Scripts such as `vendor/bin/phpstan` start `php` themselves, so it must be on the `PATH` your editor runs with.
- The server never falls back from a container to your machine: if the container isn't running, the provider fails with an error.
- Local tools need a Unix-like system (Linux, macOS, WSL).

### Mago

The `mago` provider runs [Mago](https://github.com/carthage-software/mago). By default each file is checked with both `mago lint` and `mago analyze` (run concurrently); set `commands` to run only one of them. Diagnostics are reported with the source `mago lint` / `mago analyze` and the Mago issue code (e.g. `strict-types`, `invalid-argument`).

- `configFile` is passed as Mago's `--config`; without it, Mago uses `mago.toml` from the project root.
- `mago analyze` is given only the current file (or the open files, in a re-check), so it can only resolve classes and functions from other files when your `mago.toml` lists them under `[source] paths` (e.g. `paths = ["src", "tests"]`, plus `includes = ["vendor"]` for dependencies). Without that, expect false `non-existent-class` errors.
- With `format.enabled`, formatting pipes the buffer through `mago format --stdin-input`. The server formats with a single provider, and `phpcsfixer` takes precedence when both have formatting enabled (see [Choosing a Formatter](#choosing-a-formatter)).

The Docker image in `docker/Dockerfile` ships `/usr/local/bin/mago` (see [Docker Image](#docker-image)).

## When Diagnostics Run

- **Opening or saving a file** runs every enabled tool on it. The tools read the file from disk, so unsaved edits are not checked.
- **Saving a change** also re-checks the other open files about a second later, because `phpstan` and `mago analyze` look at more than one file: renaming a method in one file can break another. Each of these tools runs once for all open files together. `php-cs-fixer`, `php -l` and Mago with `commands: ["lint"]` judge each file on its own and are not re-run.
- **Files changed outside the editor** (a branch switch, a coding agent) are picked up when they are open and the editor reloads them, which Neovim does by itself (`autoread`; immediately since 0.13). This re-checks all open files, too.
- **The `php-diagls/refresh` command** re-checks all open files with `phpstan` and `mago analyze` right away. Use it after changes in files that aren't open, such as `composer install`.

Open files with unsaved edits are left out of a re-check until they are saved. If a re-check fails or times out, the previous diagnostics stay and the editor shows one warning.

## Docker Image

`docker/Dockerfile` builds a PHP image with every supported tool installed at `/usr/local/bin`: `php`, `composer`, `php-cs-fixer`, `phpstan` and `mago`. Build it with:

```bash
make docker-build
```

Every tool defaults to its latest release. To pin versions, pass any of these variables (they are forwarded as `--build-arg`s):

| Variable | Default | Example |
| --- | --- | --- |
| `PHP_VERSION` | `8.3` | `8.4` (any `php:<version>-cli` tag) |
| `COMPOSER_VERSION` | `latest` | `2.8` (any `composer` image tag) |
| `PHP_CS_FIXER_VERSION` | `latest` | `3.95.25` (the `v` prefix is optional) |
| `PHPSTAN_VERSION` | `latest` | `2.2.14` |
| `MAGO_VERSION` | `latest` | `1.49.0` (any `ghcr.io/carthage-software/mago` tag) |
| `UID` / `GID` | `1000` | user/group id of the in-container `appuser` |
| `DOCKER_IMAGE` | `php-diagls-tools` | name/tag of the built image |

```bash
make docker-build PHP_VERSION=8.4 MAGO_VERSION=1.49.0 PHPSTAN_VERSION=2.2.14 PHP_CS_FIXER_VERSION=3.95.25
# or, without make:
docker build --build-arg MAGO_VERSION=1.49.0 -t php-diagls-tools docker/
```

A version that doesn't exist fails the build. Versions aren't checked against each other: an older tool may refuse to run on a newer `PHP_VERSION` (e.g. php-cs-fixer 3.60 on PHP 8.4). With `latest`, Docker's layer cache keeps whatever was downloaded last time; add `--pull --no-cache` to `docker build` to pick up new releases.

## Document Formatting

The LSP server supports automatic document formatting using php-cs-fixer (described below) or Mago (see [Mago](#mago)). When enabled, you can format PHP files using your editor's format command.

If formatting fails (for example a syntax error the tool refuses to fix, a stopped container, or exceeding `format.timeoutSeconds`), the document is left unchanged and the server shows an error message naming the provider and the reason; a format request your editor cancels is not reported.

### How It Works

1. **Stdin Processing**: Content is sent to php-cs-fixer via stdin (no temporary files)
2. **Diff Analysis**: php-cs-fixer returns a unified diff of proposed changes
3. **Safe Application**: Changes are applied without modifying files on disk
4. **Same Place as Diagnostics**: Formatting runs in the provider's Docker container, or on your machine if it has none

### Enabling Formatting

Add the `format` configuration to your php-cs-fixer provider:

```json
{
  "diagnosticsProviders": {
    "phpcsfixer": {
      "enabled": true,
      "container": "my-php-container",
      "path": "/usr/local/bin/php-cs-fixer",
      "configFile": ".php-cs-fixer.dist.php",
      "format": {
        "enabled": true
      }
    }
  }
}
```

### Choosing a Formatter

Formatting always uses a single provider. If more than one enabled provider has `format.enabled: true`, the first in this fixed order is used and the rest are ignored:

1. `phpcsfixer`
2. `mago`

The order does not depend on how the providers are listed in `.php-diagls.json`. When it applies, the server shows a warning once, at startup, naming the formatter in use and the ones being ignored; set `format.enabled` on only one provider to avoid it. Providers with `"enabled": false` are never used for formatting, whatever their `format.enabled`.

## Usage

### Editor Integration

The server always communicates over stdin/stdout. A `--stdio` argument (which some clients, e.g. vscode-languageclient, add automatically) is accepted and ignored. `--allow-local` lets providers without a `container` run their tools on your machine; read the warning in [Running Tools Locally](#running-tools-locally) first.

#### Neovim

```lua
-- lua/lsp/php_diagls.lua
return {
  cmd = { '/path/to/php-diagls' }, -- add '--allow-local' to run tools without a container
  root_markers = { '.git', 'composer.json' },
  filetypes = { 'php'},
}
```

Then in the LSP configuration:

```lua
vim.lsp.enable({'php-diagls'})
```

To re-check the open files whenever Neovim gets the focus back, e.g. after switching branches or running Composer in another window:

```lua
vim.api.nvim_create_autocmd('FocusGained', {
  callback = function()
    for _, client in ipairs(vim.lsp.get_clients({ name = 'php-diagls' })) do
      if client:supports_method('workspace/executeCommand') then
        client:request('workspace/executeCommand', { command = 'php-diagls/refresh' })
      end
    end
  end,
})
```

#### Formatting Commands

Once configured, you can format documents using:

- **Neovim**: `:lua vim.lsp.buf.format()`
