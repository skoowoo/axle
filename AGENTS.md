# AGENTS.md

Essential principles and rules for working in this repository.

## Architecture

- **Minimal core**: Keep the root library low-dependency, with no UI/CLI dependencies, no implicit home-directory reads, and no startup network calls.
- **Modular & layered**: Organize code into high-cohesion, low-coupling modules arranged in clear, unidirectional layers—one owner per concept, keeping the core agent loop free of OS/filesystem and sibling imports, permission separate from execution, and the shell sandbox free of permission-mode language.
- **Typed contracts**: Express cross-layer semantics through typed structs and narrow interfaces, never magic map keys or hardcoded name switches.
- **Developer experience first**: Design public surfaces—SDK entry points, CLI, TUI, and protocol interfaces—to be intuitive, ergonomic, and predictable out of the box.
- **Safe defaults**: Default to isolated temporary workspaces, zero-approval non-nesting sub-agents, and fail-closed permission checks.
- **Coherent evolution**: Evaluate every bug fix, feature, and change against the global design—never pile on local patches or special-case workarounds; fix root causes cleanly within the architecture or refactor the affected boundary so the codebase stays coherent over time.

## Coding

- **Readability & measured encapsulation**: Solve the real problem directly; encapsulate where it clarifies intent, avoid speculative layers or pass-through wrappers, and prefer deleting code over adding indirection.
- **Single source of truth**: Eliminate duplicate implementations and split configuration paths.
- **Prompt cache stability**: Keep static system prompt prefixes byte-stable; attach dynamic state at the tail.
- **Bounds & concurrency**: Slice strings on UTF-8 rune boundaries, validate external paths/IDs/symlinks against escape, and release locks before invoking callbacks or emitting events.

## Naming

- **One concept, one name**: Use the same name for the same concept across SDK, CLI, TUI, protocol, config, and docs. Do not introduce synonyms.
- **Specific over generic**: Name the concept itself. Qualify overloaded words so the name does not need a comment to disambiguate.
- **Role, not history**: Packages, types, interfaces, and fields name the responsibility or value they own. Avoid `Helper`/`Manager`/`Util` and a second public name for an existing type.
- **Canonical name first**: New APIs, flags, docs, and examples use the canonical name. Keep legacy aliases only for compatibility. Protocol-standard names stay unchanged.
- **Layer vocabulary**: Each layer uses its own concept names; do not leak another layer's terms.

## Documentation

- Keep documentation in sync whenever public APIs, defaults, CLI/protocol behavior, naming, or architectural boundaries change.
- Document contracts, usage, and design intent; avoid mirroring volatile internal code details.
- Maintain one canonical home per topic—link rather than duplicate across documents.
- Keep examples concise and verified against current APIs and flags.

## Testing

- Format with `gofmt`, and run `go vet`, `go build`, and `go test -race -count=1 ./...` across all Go modules in the workspace before finishing.
- Run ACP subprocess integration tests (ensuring they are not skipped) and headless CLI real-task verification when validating end-to-end runtime, protocol, or host changes.
- Add or update unit tests for every behavioral change or bug fix.

## Git

- Use a single-line, concise, imperative English commit message (no multi-line body).
- Do not push unless explicitly requested.
- Do not commit build artifacts or temporary files.

## Communication

- Keep final summaries short and easy to scan—avoid walls of text, exhaustive symbol lists, or low-level code walkthroughs.
- Explain accurately in plain language what changed and how it works so the solution is clear at a glance.
