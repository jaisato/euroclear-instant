# Local development (WSL2 + native Docker Engine)

## Prerequisites

| Tool | Version | Notes |
|---|---|---|
| WSL2 distro | Ubuntu 24.04+ | Keep the repository on the Linux filesystem (`~/projects`), never under `/mnt/c`. |
| Docker Engine | 29+ | Native engine inside WSL2 (no Docker Desktop). Enable systemd in `/etc/wsl.conf`. |
| Go | see `services/payments/go.mod` | |
| Node.js | 24 LTS | |
| Rust | optional | Without a local toolchain, `scripts/cargo.sh` runs cargo in the `rust` image. |

Recommended `%UserProfile%\.wslconfig`:

```ini
[wsl2]
memory=16GB
processors=8
```

`/etc/wsl.conf` inside the distro:

```ini
[boot]
systemd=true
```

## Everyday commands

```bash
make setup    # npm ci + pre-commit hooks
make lint     # all linters
make test     # all tests
make cover    # coverage gates (>=95% lines per component)
make build    # Go binaries, Rust release build, Next.js standalone bundle
```

The containerised environment (PostgreSQL, Redis, Redpanda, Temporal, observability stack) is
added by the `chore/local-dev-environment` pull request.
