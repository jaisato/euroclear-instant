# Contributing

## Workflow

1. One feature = one branch = one pull request, always created from an up-to-date `main`.
2. Branch names follow `<type>/<short-kebab-description>`, e.g. `feat/ledger-schema`, `ci/pipeline-skeleton`.
3. PR titles follow [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `chore:`, `ci:`, `docs:`, `test:`, `build:`, `refactor:`, `perf:`). PRs are **squash-merged**, so the PR title becomes the commit on `main`.
4. A PR is mergeable only when the aggregated `ci-ok` check is green.

## Quality gates

| Component | Lint | Tests | Coverage gate |
|---|---|---|---|
| `services/payments` (Go) | `golangci-lint` | `go test -race` (unit + integration) | ≥95 % lines (`.testcoverage.yml`) |
| `services/vop` (Rust) | `cargo fmt`, `cargo clippy -D warnings` | `cargo test` | ≥95 % lines (`cargo llvm-cov`) |
| `services/console` (TypeScript) | `eslint`, `tsc --noEmit` | `vitest` | ≥95 % lines/statements/functions |

Excluded from coverage: generated code and the thin `main` wiring entrypoints, which only call
testable `run`/`serve` functions. See ADR-007.

Run everything locally with:

```bash
make lint test cover
```

## Local environment

See [docs/local-development.md](docs/local-development.md) (Docker Engine on WSL2).
