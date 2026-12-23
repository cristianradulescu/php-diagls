# CLAUDE.md

This file provides guidance to Claude Code (claude.ai/code) when working with code in this repository.

## What this is
Go LSP server for PHP. It doesn't analyze PHP itself — it shells out to
`docker exec <container> sh -c "<cmd>"` to run tools (php-cs-fixer, phpstan,
phplint, mago) that are installed inside a user-specified Docker container, or
to `sh -c "<cmd>"` on the host for providers without a `container`. See
`README.md` for the user-facing config format (`.php-diagls.json`).

## Commands
- Build: `make build` (or `go build -o php-diagls ./main.go`)
- Test everything: `make test` (== `go test -v ./...`)
- Test one package/case: `go test ./internal/diagnostics/... -run TestPhpCsFixer_Analyze -v`
- No linter or CI config exists in this repo. Before committing, run
  `go build ./... && go vet ./... && go test ./...` — that's the full bar.
- The `php-diagls` binary in the repo root is a gitignored build artifact; don't commit it.

## Architecture (flow)
`main.go` → `internal/server` (LSP JSON-RPC handlers) → `internal/diagnostics`
(one file per provider: `phpcsfixer.go`, `phpstan.go`, `phplint.go`, `mago.go`, all
implementing the `DiagnosticsProvider` interface in `main.go`) →
`internal/container` (the only place that starts processes, via `docker exec`
or locally). Providers run their tool with `runTool` (`main.go`), which picks
between the two; they never call `internal/container` themselves.
`internal/config` loads `.php-diagls.json`. `internal/formatting` wraps
the enabled diagnostics providers that have `Format.Enabled` (phpcsfixer or
mago) behind a separate `FormattingProvider` interface. Only one formats:
`LoadFormattingProviders` orders them by a fixed preference (`phpcsfixer`
before `mago`, see `preferenceOrder` in `factory.go`), the server uses the
first, and warns once at load time if others were ignored.

Adding a new diagnostics provider: implement `Id/Name/Analyze` (`Analyze`
gets a `diagnostics.File` with the absolute host path and the path relative
to the project root; pass the relative one to the tool), register it
in the switch in `internal/diagnostics/main.go` (`NewDiagnosticsProvider`),
and if it needs formatting support, also implement `CanFormat`/`Format` and
add a case in `internal/formatting/factory.go`. Update
`schema/php-diagls.schema.json` and `.php-diagls.example.json` to match any
new config fields (schema uses `additionalProperties: false`, so new fields
must be added explicitly or config validation breaks for editors that use
the schema). If the tool's result for a file depends on other files, also
implement `BatchAnalyzer` (`AnalyzeBatch` must return for each file what
`Analyze` would return for it alone).

## Non-obvious behavior / gotchas
- **Config is loaded once, at LSP `initialize`**, from the workspace root
  (or `RootURI`/cwd fallback). Without a usable `.php-diagls.json` the server
  does not exit: it answers `initialize` with empty capabilities and goes
  inert (`Server.inert`, `handleInert`) until shutdown/exit. A missing file
  (`errors.Is(err, fs.ErrNotExist)` from `LoadConfig`) is silent; a file that
  exists but is unreadable/invalid gets one `window/showMessage` error, sent
  on `initialized`. Diagnostics/format providers are cached after first
  load — editing `.php-diagls.json` has no effect until the LSP session is
  restarted.
- **A provider without `container` is local** (`DiagnosticsProvider.IsLocal`)
  and only runs with the `--allow-local` flag (`Server.AllowLocal`), because
  `.php-diagls.json` comes with the project and picks the binary. The gate is
  `disableLocalProviders`: it clears `Enabled` right after the config is
  loaded, before any provider is created (the binary check already runs a
  command), so diagnostics and formatting are both covered. Anything new that
  runs a provider's tool must respect `Enabled`.
- **Local commands run in their own process group**, which is killed as a whole
  on cancel/timeout (`procgroup_unix.go`); killing only the shell would leave
  the tool and phpstan's workers running. On Windows it builds but does
  nothing. Local paths are relative to the project root, never looked up in
  `PATH`: `LoadConfig` turns `phpstan.phar` into `./phpstan.phar`.
- **The project root is the directory the config was loaded from**
  (`config.Config.ProjectRoot`, absolute). Tools run with it as their working
  directory (set for local ones, assumed for a container's), so the server
  (`Server.projectFile`, via `utils.RelativeToRoot`) resolves each file
  against it once and hands providers a `diagnostics.File` with the relative
  path; providers never discover a root themselves. Files outside the root
  (other checkouts, stubs, sibling repos) are skipped with only a log line:
  diagnostics publish an empty list, formatting returns no edits. Nested
  `.php-diagls.json` files are ignored. `RelativeToRoot` compares paths
  lexically first and falls back to resolving symlinks on both sides (a
  missing file via its nearest existing ancestor).
- **Open files are re-checked when another file changes** (`recheck.go`),
  because `phpstan` and `mago analyze` results depend on other files. Triggers:
  a save that changed the content (re-checks the others), a reload with new
  content, i.e. didClose + didOpen within `reloadWindow`, which is what
  Neovim's `autoread` sends (re-checks all), and the `php-diagls/refresh`
  command. After `recheckDelay` each `BatchAnalyzer` runs once for all open
  files; files whose buffer differs from disk are left out. A running re-check
  is never cancelled (a tool in a container would keep running); the next
  one waits for it. On failure the old diagnostics stay.
- **Diagnostics are stored per provider for open documents** (`documents.go`),
  since a publish replaces everything the client shows for a file. Own runs and
  re-checks are numbered at their start (`analysisSeq`) and the later-started
  result wins per provider. Store + publish happen under `publishMu`.
- **phpstan reports trait errors only if a class using the trait is in the same
  run**, so batches drop them (unless that class is in the trait's own file);
  otherwise they would come and go with whichever other files are open.
- **`workspace/didChangeWatchedFiles` is handled but never registered for**, so
  only clients configured to send it do; Neovim on Linux never does. It runs
  the changed file itself and doesn't trigger a re-check.
- **Explicit file paths bypass php-cs-fixer's own `Finder`/`exclude()`
  config.** Because php-diagls always invokes `php-cs-fixer fix <path> ...`
  with an explicit file argument (never bare `fix` for discovery), the
  tool's own Finder-based excludes in `.php-cs-fixer.dist.php` are never
  consulted. Use each provider's `excludePaths` field in `.php-diagls.json`
  (checked via `utils.IsPathExcluded`, wired into every provider's
  `Analyze`) to replicate exclusions instead.
- **php-cs-fixer diagnostics run 2 commands per detected rule** (when
  more than one rule is violated): one `fix --dry-run` pass to find which
  rules are violated, then one `fix --dry-run --rules <rule>` per violated
  rule to isolate its diff. This is intentionally how per-rule diagnostic
  ranges/messages are produced — it's not accidental N+1, but be aware it's
  not cheap. The isolated pass is only approximate: php-cs-fixer rejects
  `--config` with `--rules` (so it auto-discovers `.php-cs-fixer(.dist).php`
  instead of using `configFile`), and `--rules` runs the rule with default
  options. So isolated ranges are kept only on lines the first pass also
  changes, and a rule left without ranges falls back to the first pass's
  unclaimed changed lines (`multiRuleDiagnostics`) rather than being dropped.
  The isolated pass uses `--using-cache=no` (dry runs still rewrite the cache)
  and `--allow-risky=yes`.
- **Formatting never writes files.** `Format()` pipes content via stdin
  (`fix - --diff`), gets a unified diff back, and applies it locally with
  `utils.ApplyUnifiedDiff` (in `internal/utils`). Exit code `8` from
  php-cs-fixer means "changes found", not a failure — only other non-zero
  codes are treated as errors. `ApplyUnifiedDiff` verifies every
  context/removed line and hunk count against the buffer and errors (format
  fails, buffer untouched) if the diff doesn't apply exactly.
- **mago is one provider running up to two tools.** `commands` (mago-only
  config field, default `["lint", "analyze"]`) picks which subcommands run;
  they run concurrently and identical diagnostics (e.g. parse errors, which
  both report) are deduped. mago reports byte offsets, so `mago.go` re-reads
  the file from disk to compute UTF-16 columns. `mago analyze <file>` only
  resolves symbols from other files if the project's `mago.toml` lists them
  under `[source] paths`; otherwise it reports false `non-existent-class`.
- Provider tests (`internal/diagnostics/*_test.go`, `internal/container/*_test.go`)
  deliberately use nonexistent container names/binaries so they pass without
  a real Docker daemon or container — they assert the failure path (empty
  diagnostics plus a returned error, which the server shows to the user as a
  window message), not real tool output. Don't assume Docker
  access is available or needed for `go test ./...`; the `docker` CLI binary
  just needs to exist on PATH (it does in this environment) for `exec.Command`
  to run and fail cleanly.
- Tests for local mode (`local_test.go`) use small shell scripts as the tools
  and a fake `docker` on `PATH` to prove it isn't called.
- The binary's flags are `--allow-local` (see above) and `--stdio`, a no-op
  accepted because LSP clients pass it by convention; unknown flags still
  fail. LSP communication is always over stdin/stdout and logs (and flag
  usage/errors) always go to stderr.

## Style notes
- Commit messages are short, imperative, no prefix (e.g. "Fix formatting
  race condition, improve performance", "Add phplint").
- Tests are table-driven Go tests using `t.TempDir()`/`t.Context()`; mirror
  existing patterns in `internal/*/*_test.go` rather than introducing new
  mocking frameworks.
