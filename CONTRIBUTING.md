# Contributing

## Workflow

1. One feature = one branch = one pull request, always created from an up-to-date `main`.
2. Branch names follow `<type>/<short-kebab-description>`, e.g. `feat/ledger-schema`, `ci/pipeline-skeleton`.
3. PR titles follow [Conventional Commits](https://www.conventionalcommits.org/) (`feat:`, `fix:`, `chore:`, `ci:`, `docs:`, `test:`, `build:`, `refactor:`, `perf:`). PRs are **squash-merged**, so the PR title becomes the commit on `main`.
4. A PR is mergeable only when the aggregated `ci-ok` check is green (enforced by a repository
   ruleset on `main`: PR required, linear history, squash only, no force pushes).

## Quality gates

| Component | Lint | Tests | Coverage gate |
|---|---|---|---|
| `services/payments` (Go) | `gofmt`, `golangci-lint` (`.golangci.yml`), `govulncheck` | `go test -race` (unit + integration) | ≥95 % lines (`.testcoverage.yml`) |
| `services/vop` (Rust) | `cargo fmt`, `cargo clippy -D warnings`, `cargo deny` | `cargo test` | ≥95 % lines (`cargo llvm-cov`) |
| `services/console` (TypeScript) | `eslint`, `tsc --noEmit`, `npm audit` | `vitest` | ≥95 % lines/statements/functions |
| Repository | `gitleaks` (full history), Trivy (vuln/secret/misconfig) | — | — |

## Continuous integration

`.github/workflows/ci.yml` detects which components changed (`dorny/paths-filter`) and runs only
the relevant jobs; skipped jobs count as passing for `ci-ok`. Each job writes its coverage table
to the run summary.

Pushes to `main` use the same path filters (plus the Compose smoke for any service change); a
manual run (`workflow_dispatch`) executes every job. Container images are not built on every
merge: `release.yml` dispatches `images.yml` on the tag of each release-please release with
`deploy: true`, and the last job of `images.yml` dispatches `deploy.yml` for that build, which
skips itself until the `production` environment secrets exist. A manual `images.yml` run deploys
only when started with `deploy: true`. The chaos and
load suites run on demand only (`gh workflow run chaos.yml`, `gh workflow run load.yml`).

Excluded from coverage: generated code and the thin `main` wiring entrypoints, which only call
testable `Run`/`serve` functions (see ADR-0007, planned).

Run everything locally with:

```bash
make lint test cover
```

## Local environment

See [docs/local-development.md](docs/local-development.md) (Docker Engine on WSL2).
